package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	timepkg "time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/xeipuuv/gojsonschema"
	"gorm.io/gorm"

	"finnri/internal/ai"
	"finnri/internal/billing"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/mailer"
	"finnri/internal/models"
	"finnri/internal/monitoring"
	"finnri/internal/payments"
)

type Server struct {
	cfg               *config.Config
	validator         *gojsonschema.Schema
	parser            ai.Parser
	mailer            mailer.Sender
	payments          *payments.Client
	providerCircuit   *providerCircuitBreaker
	providerCircuitMu sync.Mutex
}

// emailSender returns the configured mail driver. A Server built directly —
// which every unit test does — has no mailer field, so it falls back to one
// derived from cfg, and finally to the no-op sender that fails loudly. The one
// thing it must never do is return nil and panic inside a request.
func (s *Server) emailSender() mailer.Sender {
	if s.mailer != nil {
		return s.mailer
	}
	if s.cfg != nil {
		return mailer.FromConfig(s.cfg)
	}
	return mailer.NotConfigured{}
}

func NewServer(cfg *config.Config) *gin.Engine {
	r := gin.New()
	// Without this Gin trusts every proxy, so a client can pick its own
	// X-Forwarded-For and get a fresh rate-limit bucket on each request.
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Fatalf("invalid TRUSTED_PROXIES: %v", err)
	}
	r.Use(requestID())
	r.Use(gin.Recovery())
	// Sentry sits inside Recovery: it records and repanics, then the existing
	// recovery layer owns the safe 500 response. With no DSN it is not mounted.
	if monitoring.Configured() {
		r.Use(monitoring.GinMiddleware())
	}
	// Before anything that keys on the caller: the rate limiters, the guest
	// trial grant, and the admin audit log all read what this settles.
	r.Use(resolveClientIP(cfg))
	r.Use(cors(cfg))
	r.Use(logging(), reportUnhandledResponses())

	if cfg.AuthBearer != "" {
		r.Use(func(c *gin.Context) {
			if skipsStaticBearer(c.Request.URL.Path) {
				c.Next()
				return
			}
			if !staticBearerMatches(c.GetHeader("Authorization"), cfg.AuthBearer) {
				log.Printf("[ERROR] Auth Fail: %s (authorization header present: %t)", c.Request.URL.Path, c.GetHeader("Authorization") != "")
				c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
				return
			}
			c.Next()
		})
	}

	schemaPath, err := filepath.Abs(config.ResolveBackendPath(filepath.Join("schemas", "expense_entry.schema.json")))
	if err != nil {
		panic(err)
	}
	loader := gojsonschema.NewReferenceLoader((&url.URL{Scheme: "file", Path: schemaPath}).String())
	schema, err := gojsonschema.NewSchema(loader)
	if err != nil {
		panic(err)
	}

	openai := ai.NewOpenAIClient(cfg)

	emailSender := mailer.FromConfig(cfg)
	log.Printf("[startup] email provider: %s", emailSender.Name())

	razorpay := payments.NewClient(payments.RazorpayConfig{
		KeyID:         cfg.RazorpayKeyID,
		KeySecret:     cfg.RazorpayKeySecret,
		WebhookSecret: cfg.RazorpayWebhookSecret,
		BaseURL:       cfg.RazorpayBaseURL,
	})
	log.Printf("[startup] payment provider configured: %v", razorpay.Configured())

	s := &Server{cfg: cfg, validator: schema, parser: openai, mailer: emailSender, payments: razorpay}
	// Auth
	authLimited := r.Group("/v1/auth")
	authLimited.Use(jsonRequestLimits(cfg), rateLimit(cfg, "auth"))
	{
		authLimited.POST("/guest", s.authGuest)
		authLimited.POST("/identify", s.authIdentify)
		authLimited.POST("/otp/send", s.authOtpSend)
		authLimited.POST("/otp/verify", s.authOtpVerify)
		authLimited.POST("/google", s.authGoogle)
		authLimited.POST("/register", s.authRegister)
		authLimited.POST("/login", s.authLogin)
		authLimited.POST("/admin/login", s.adminLogin)
		authLimited.POST("/admin/logout", s.adminLogout)
		authLimited.POST("/pin/reset", s.authPinReset)
	}

	billingPublic := r.Group("/v1/billing")
	billingPublic.Use(jsonRequestLimits(cfg))
	{
		billingPublic.GET("/plans", rateLimit(cfg, "billing"), s.listBillingPlans)
		// Read by the hosted pay page, which opens in a browser tab with no
		// Finnri session. Returns nothing secret and nothing about the buyer.
		billingPublic.GET("/checkout/:order_id", rateLimit(cfg, "billing"), s.getBillingCheckoutOrder)
		billingPublic.POST("/webhook", webhookRateLimit(cfg), s.handleBillingWebhook)
	}

	r.POST("/v1/analytics/install-events", requestLimits(installEventMaxBytes, cfg.ReqTimeoutSec),
		rateLimitAt(installEventLimitRPS, installEventLimitBurst, "install-events"), s.recordInstallEvent)

	// A recipient must be able to understand an invite before creating or
	// signing into an account. This preview deliberately exposes only the group
	// name, inviter display name, member count and expiry.
	r.GET("/v1/split/invites/:token/preview", jsonRequestLimits(cfg), rateLimit(cfg, "split-invite-preview"), s.previewSplitGroupInvite)

	// A friend's private link to what they owe (B5). Read by finnri.app's
	// /settle page for someone without an account: it exposes one balance
	// between two people, the recent shared expenses behind it and the
	// owner's UPI ID for the Pay button, and stops working once settled.
	// Two limits: per link (one link can't be hammered), and a coarse one per
	// address that stops unknown tokens being sprayed at the database. It is
	// generous because the web page's visitors share the web server's address.
	splitShareLimit := splitShareTokenRateLimit()
	splitShareAddressLimit := rateLimitAt(splitShareAddressRPS, splitShareAddressBurst, "split-share")
	r.GET("/v1/split/share/:token", jsonRequestLimits(cfg), splitShareAddressLimit, splitShareLimit, s.getSplitSharePage)
	r.POST("/v1/split/share/:token/paid", jsonRequestLimits(cfg), splitShareAddressLimit, splitShareLimit, s.claimSplitSharePayment)

	// Release notes for the update card and "What's new". Public: the app
	// checks for updates before sign-in, and guests update too.
	appPublic := r.Group("/v1/app")
	appPublic.Use(jsonRequestLimits(cfg))
	{
		releasesLimit := rateLimit(cfg, "app-releases")
		appPublic.GET("/releases", releasesLimit, s.listAppReleases)
		appPublic.GET("/releases/:version_code", releasesLimit, s.getAppRelease)
	}

	admin := r.Group("/v1/admin")
	admin.Use(jsonRequestLimits(cfg), adminRateLimit(cfg), s.requireAdminSession(), s.adminAuditMiddleware())
	{
		admin.GET("/me", s.getAdminMe)
		admin.GET("/overview", s.getAdminOverview)
		admin.GET("/users", s.listAdminUsers)
		admin.GET("/users/:id", s.getAdminUser)
		admin.GET("/users/:id/ai-usage", s.listAdminUserAIUsage)
		admin.GET("/users/:id/credits", s.getAdminUserCredits)
		admin.GET("/users/:id/activity", s.getAdminUserActivity)
		admin.POST("/users/:id/credits/adjustments", requireAdminRole(models.AdminRoleSupport), s.createUserCreditAdjustment)
		admin.PATCH("/users/:id/test", requireAdminRole(models.AdminRoleSupport), s.updateAdminUserTest)
		admin.GET("/trials", s.listAdminTrials)
		admin.GET("/audience", s.getAdminAudience)
		admin.POST("/users/:id/passes", requireAdminRole(models.AdminRoleSupport), s.createAdminGiftPass)
		admin.POST("/gifts/bulk", requireAdminRole(models.AdminRoleSupport), s.createAdminBulkGift)
		admin.POST("/users/:id/passes/:pass_id/revoke", requireAdminRole(models.AdminRoleSupport), s.revokeAdminGiftPass)
		admin.GET("/ai/metrics", s.getAIMetrics)
		admin.GET("/ai/metrics/timeseries", s.getAIMetricsTimeseries)
		admin.GET("/ai/usage", s.listAdminAIUsage)
		admin.GET("/ai/limit-events", s.listAdminAILimitEvents)
		admin.GET("/ai/model-pricing", s.listAIModelPricing)
		admin.PUT("/ai/model-pricing", requireAdminRole(models.AdminRoleOwner), s.upsertAIModelPricing)
		admin.POST("/credits/adjustments", requireAdminRole(models.AdminRoleSupport), s.createCreditAdjustment)
		admin.GET("/credits/summary", s.getAdminCreditsSummary)
		admin.GET("/credits/ledger", s.listAdminCreditLedger)
		admin.GET("/subscriptions", s.listAdminSubscriptions)
		admin.GET("/revenue", s.getAdminRevenue)
		admin.GET("/plans", s.listAdminPlans)
		admin.PUT("/plans/:code", requireAdminRole(models.AdminRoleOwner), s.updateAdminPlan)
		admin.GET("/billing/lifetime-quotes", s.listLifetimeQuoteRequests)
		admin.PATCH("/billing/lifetime-quotes/:id", requireAdminRole(models.AdminRoleSupport), s.updateLifetimeQuoteRequest)
		admin.GET("/credit-requests", s.listAdminCreditRequests)
		admin.POST("/credit-requests/:id/approve", requireAdminRole(models.AdminRoleSupport), s.approveAdminCreditRequest)
		admin.POST("/credit-requests/:id/decline", requireAdminRole(models.AdminRoleSupport), s.declineAdminCreditRequest)
		admin.GET("/ai/abuse-blocks", s.listAIAbuseBlocks)
		admin.POST("/ai/abuse-blocks", requireAdminRole(models.AdminRoleSupport), s.createAIAbuseBlock)
		admin.PATCH("/ai/abuse-blocks/:id", requireAdminRole(models.AdminRoleSupport), s.updateAIAbuseBlock)
		admin.GET("/feedback", s.listAdminFeedback)
		admin.GET("/feedback/stats", s.getAdminFeedbackStats)
		admin.GET("/feedback/:id/attachments/:index", s.getAdminFeedbackAttachment)
		admin.PATCH("/feedback/:id", requireAdminRole(models.AdminRoleSupport), s.updateAdminFeedback)
		admin.GET("/analytics/signups", s.getAdminSignups)
		admin.GET("/analytics/activation", s.getAdminActivation)
		admin.GET("/analytics/retention", s.getAdminRetention)
		admin.GET("/analytics/engagement", s.getAdminEngagement)
		admin.GET("/analytics/feature-adoption", s.getAdminFeatureAdoption)
		admin.GET("/analytics/product-funnel", s.getAdminProductFunnel)
		admin.GET("/audit-log", s.listAdminAuditLog)
		admin.GET("/health", s.getAdminHealth)
		admin.GET("/export/:resource", s.exportAdminCSV)
		admin.GET("/admin-users", requireAdminRole(models.AdminRoleOwner), s.listAdminIdentities)
		admin.POST("/admin-users", requireAdminRole(models.AdminRoleOwner), s.createAdminIdentity)
		admin.PATCH("/admin-users/:id", requireAdminRole(models.AdminRoleOwner), s.updateAdminIdentity)
		admin.GET("/releases", s.listAdminAppReleases)
		admin.GET("/releases/:id", s.getAdminAppRelease)
		admin.POST("/releases", requireAdminRole(models.AdminRoleSupport), s.createAdminAppRelease)
		admin.PUT("/releases/:id", requireAdminRole(models.AdminRoleSupport), s.updateAdminAppRelease)
		admin.POST("/releases/:id/publish", requireAdminRole(models.AdminRoleSupport), s.publishAdminAppRelease)
		admin.POST("/releases/:id/unpublish", requireAdminRole(models.AdminRoleSupport), s.unpublishAdminAppRelease)
		admin.DELETE("/releases/:id", requireAdminRole(models.AdminRoleSupport), s.deleteAdminAppRelease)
		admin.GET("/card-products", s.listAdminCardProducts)
		admin.POST("/card-products", requireAdminRole(models.AdminRoleSupport), s.createAdminCardProduct)
		admin.PUT("/card-products/:id", requireAdminRole(models.AdminRoleSupport), s.updateAdminCardProduct)
	}

	// Protected Routes (User Token)
	authorized := r.Group("/v1")
	authorized.Use(AuthMiddlewareWithConfig(cfg), authenticatedBodyLimit(), userRateLimit(cfg.UserRateLimitRPS, cfg.UserRateLimitBurst, "user"))
	{
		authorized.POST("/parse", aiReadUploadLimits(cfg, parseReadBudget(cfg)), rateLimit(cfg, "ai"), s.handleParse)
		authorized.POST("/parse/receipt", aiReadUploadLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.handleParseReceipt)
		authorized.POST("/entries", s.saveEntry)
		authorized.GET("/entries", s.listEntries)
		authorized.GET("/entries/export", s.exportEntriesCSV)
		authorized.GET("/merchants/suggestions", s.listMerchantSuggestions)
		authorized.GET("/payment-suggestion", s.getPaymentSuggestion)
		authorized.GET("/payment-rules", s.listPaymentRules)
		authorized.POST("/payment-rules", s.savePaymentRule)
		authorized.DELETE("/payment-rules/:id", s.deletePaymentRule)
		authorized.GET("/categories", s.listCategories)
		authorized.GET("/categories/custom", s.listCustomCategories)
		authorized.POST("/categories/custom", s.addCustomCategory)
		authorized.DELETE("/categories/custom", s.removeCustomCategory)
		authorized.GET("/events", s.listEvents)
		authorized.POST("/events", s.createEvent)
		authorized.GET("/events/:id", s.getEvent)
		authorized.PUT("/events/:id", s.updateEvent)
		authorized.DELETE("/events/:id", s.deleteEvent)
		authorized.POST("/events/:id/entries", s.addEventEntries)
		authorized.DELETE("/events/:id/entries", s.removeEventEntries)
		authorized.GET("/transfers", s.listTransfers)
		authorized.POST("/transfers", s.createTransfer)
		authorized.GET("/transfers/:id", s.getTransfer)
		authorized.PUT("/transfers/:id", s.updateTransfer)
		authorized.DELETE("/transfers/:id", s.deleteTransfer)
		authorized.GET("/goals", s.listGoals)
		authorized.POST("/goals", s.createGoal)
		authorized.GET("/goals/:id", s.getGoal)
		authorized.PUT("/goals/:id", s.updateGoal)
		authorized.PATCH("/goals/:id", s.patchGoal)
		authorized.DELETE("/goals/:id", s.deleteGoal)
		authorized.POST("/goals/:id/pledges", s.createGoalPledge)
		authorized.DELETE("/goals/:id/pledges/:budgetId", s.deleteGoalPledge)
		authorized.GET("/reports/transactions/summary", s.getTransactionSummaryReport)
		authorized.GET("/entries/:id", s.getEntry)
		authorized.POST("/entry-keys/:key/cancel", s.cancelEntryKey)
		authorized.PUT("/entries/:id", s.updateEntry)
		authorized.DELETE("/entries/:id", s.deleteEntry)
		authorized.GET("/refundables", s.listRefundables)
		authorized.PATCH("/refundables/:id", s.updateRefundStatus)
		authorized.POST("/refundables/:id/receive", s.receiveRefund)
		authorized.GET("/quick-prompts", s.listQuickPrompts)
		authorized.POST("/quick-prompts", s.saveQuickPrompt)
		authorized.PUT("/quick-prompts/:id", s.updateQuickPrompt)
		authorized.DELETE("/quick-prompts/:id", s.deleteQuickPrompt)
		authorized.PUT("/user", s.updateProfile)
		authorized.PUT("/user/upi-id", s.updateUserUPIID)
		authorized.PUT("/user/first-week", s.updateFirstWeekSetting)
		authorized.GET("/first-week", s.getFirstWeek)
		authorized.DELETE("/user", s.deleteUser)
		authorized.POST("/auth/logout", s.authLogout)
		authorized.POST("/auth/sessions/revoke-all", s.authRevokeAllSessions)
		// Its own, tighter count: a file is written to disk before any record
		// points at it, so this is the one route that can fill the volume.
		authorized.POST("/upload", uploadRequestLimits(cfg), userRateLimit(cfg.UploadRateLimitRPS, cfg.UploadRateLimitBurst, "upload"), s.handleUpload)
		authorized.POST("/feedback", s.createFeedback)
		authorized.POST("/analytics/events", jsonRequestLimits(cfg), s.recordProductEvents)

		// Billing and AI credit visibility
		authorized.GET("/billing/status", s.getBillingStatus)
		authorized.GET("/billing/payments", s.listBillingPayments)
		authorized.POST("/billing/checkout", s.createBillingCheckout)
		authorized.POST("/billing/lifetime-quote/request", s.requestLifetimeQuote)
		authorized.GET("/billing/credit-requests", s.listCreditRequests)
		authorized.POST("/billing/credit-requests", s.createCreditRequest)
		authorized.POST("/billing/credit-requests/:id/cancel", s.cancelCreditRequest)
		authorized.GET("/ai/usage", s.listAIUsage)
		authorized.GET("/ai/credits", s.getAICredits)

		// Accounts
		authorized.POST("/accounts", s.saveAccount)
		authorized.GET("/accounts", s.listAccounts)
		authorized.GET("/account-providers", listAccountProviders)
		authorized.GET("/card-products", listCardProducts)
		authorized.PUT("/accounts/:id", s.updateAccount)
		authorized.POST("/accounts/:id/paid-off", s.markCardPaidOff)
		authorized.POST("/accounts/:id/balance", s.setAccountBalance)
		authorized.DELETE("/accounts/:id", s.deleteAccount)

		// Credit card statements
		authorized.GET("/accounts/:id/categories", s.listAccountCategories)
		authorized.GET("/accounts/:id/statements", s.listCardStatements)
		authorized.POST("/accounts/:id/statements", s.saveCardStatement)
		authorized.POST("/accounts/:id/statements/read", aiReadUploadLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.readCardStatement)
		authorized.POST("/accounts/:id/statements/alert", aiReadJSONLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.importCardStatementAlert)
		authorized.GET("/statements/upcoming", s.listUpcomingStatements)
		authorized.GET("/statements/:id", s.getCardStatement)
		authorized.PATCH("/statements/:id", jsonRequestLimits(cfg), s.updateCardStatement)
		authorized.DELETE("/statements/:id", s.deleteCardStatement)
		authorized.POST("/statements/:id/payments", s.recordCardStatementPayment)
		authorized.DELETE("/statements/:id/payments/:paymentId", s.deleteCardStatementPayment)
		authorized.POST("/statements/:id/diff", s.diffCardStatement)
		authorized.POST("/statements/:id/import", s.importCardStatementLines)
		// The same paid PDF read as statements/read, so the same AI limit.
		authorized.POST("/statements/:id/upload", aiReadUploadLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.uploadCardStatementPDF)
		authorized.POST("/statements/:id/screenshots", aiReadUploadLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.uploadCardStatementScreenshots)

		// Card EMI plans
		authorized.GET("/accounts/:id/emi-plans", s.listCardEMIPlans)
		authorized.POST("/accounts/:id/emi-plans", s.createCardEMIPlan)
		authorized.POST("/emi-letters/read", aiReadUploadLimits(cfg, aiReadBudget(cfg.ReqTimeoutSec)), rateLimit(cfg, "ai"), s.readEMILetter)
		authorized.GET("/emi-plans/with-payer", s.listEMIPlansWithPayer)
		authorized.POST("/emi-plans/:id/letter", s.addEMIPlanLetter)
		authorized.GET("/emi-plans/:id", s.getCardEMIPlan)
		authorized.POST("/emi-plans/:id/foreclose", s.forecloseCardEMIPlan)
		authorized.DELETE("/emi-plans/:id", s.deleteCardEMIPlan)
		// Friend's EMI, the owner's side: who pays this plan back.
		authorized.PUT("/emi-plans/:id/payer", s.putEMIPlanPayer)
		authorized.DELETE("/emi-plans/:id/payer", s.deleteEMIPlanPayer)
		// One month of it. "received" and "nudged" are the owner's; "paid" is
		// the friend's. Both payments are ordinary split settlements.
		authorized.POST("/emi-payer-dues/:id/received", s.markEMIPayerDueReceived)
		authorized.POST("/emi-payer-dues/:id/nudged", s.markEMIPayerDueNudged)
		authorized.POST("/emi-payer-dues/:id/paid", s.markEMIPayerDuePaid)
		// EMIs both ways: two friends with an EMI on each other's card set one
		// against the other each month. See emi_offset.go.
		authorized.GET("/emi-adjustments", s.listEMIAdjustments)
		authorized.POST("/emi-adjustments", jsonRequestLimits(cfg), s.askEMIAdjustment)
		authorized.POST("/emi-adjustments/:id/accept", s.acceptEMIAdjustment)
		authorized.POST("/emi-adjustments/:id/decline", s.declineEMIAdjustment)
		authorized.POST("/emi-adjustments/:id/end", s.endEMIAdjustment)
		authorized.POST("/emi-adjustment-months/:id/undo", s.undoEMIAdjustmentMonth)

		// Insights
		authorized.GET("/monthly-review", s.getMonthlyReview)
		authorized.POST("/monthly-review/send", s.sendMonthlyReviewNow)
		authorized.GET("/money-check", s.getMoneyCheck)
		authorized.POST("/money-check/decisions", s.saveMoneyCheckDecision)
		// "Can I afford it?" (B6): free, stateless arithmetic.
		authorized.POST("/plans/afford", s.checkAfford)
		authorized.GET("/dashboard", s.getDashboard)
		authorized.GET("/insights", s.getInsights)
		authorized.POST("/recurring-candidates/decision", s.saveRecurringCandidateDecision)
		authorized.POST("/recurring-candidates/track", s.trackRecurringCandidates)

		// Notifications
		authorized.GET("/notifications", s.listNotifications)
		authorized.GET("/notifications/unread-count", s.getUnreadNotificationCount)
		authorized.PATCH("/notifications/read-all", s.markAllNotificationsRead)
		authorized.PATCH("/notifications/:id/read", s.markNotificationRead)
		authorized.DELETE("/notifications/:id", s.deleteNotification)

		// Budgets
		budgets := authorized.Group("/budgets")
		{
			budgets.POST("", s.createBudget)
			budgets.GET("", s.listBudgets)
			budgets.PUT("/:id", s.updateBudget)
			budgets.DELETE("/:id", s.deleteBudget)
		}

		// Subscriptions
		authorized.POST("/subscriptions", s.createSubscription)
		authorized.GET("/subscriptions", s.listSubscriptions)
		authorized.GET("/recurring", s.listRecurring)
		authorized.POST("/subscriptions/reminders", s.createSubscriptionReminders)
		authorized.POST("/subscriptions/sync", s.syncSubscriptionAutomationNow)
		authorized.PUT("/subscriptions/:id", s.updateSubscription)
		authorized.DELETE("/subscriptions/:id", s.deleteSubscription)
		authorized.POST("/subscriptions/:id/mark-paid", s.markSubscriptionPaid)
		authorized.GET("/subscription-occurrences", s.listSubscriptionOccurrences)
		authorized.POST("/subscription-occurrences/:id/confirm", s.confirmSubscriptionOccurrence)
		authorized.POST("/subscription-occurrences/:id/revert", s.revertSubscriptionOccurrence)
		authorized.POST("/push-devices", s.registerPushDevice)
		authorized.DELETE("/push-devices", s.unregisterPushDevice)

		// Being invited is not using the feature. These three sit outside the
		// split entitlement on purpose: somebody has to be able to see who
		// invited them and say yes, whatever plan they are on, or an invitation
		// becomes a bill before it is even an answer. Keep them here even if the
		// split ledger is later put behind a paid plan.
		invites := authorized.Group("/split")
		{
			invites.GET("/pending-invites", s.listPendingSplitGroupInvites)
			invites.GET("/invites/:token", s.getSplitGroupInvite)
			invites.POST("/invites/:token/accept", s.acceptSplitGroupInvite)
			// Friend's EMI, the payer's side. Being asked to pay an EMI back
			// is an invitation like the ones above, so it sits outside the
			// split entitlement with them.
			invites.GET("/emi-requests", s.listEMIRequests)
			invites.GET("/emi-requests/:id", s.getEMIRequest)
			invites.POST("/emi-requests/:id/accept", s.acceptEMIRequest)
			invites.POST("/emi-requests/:id/decline", s.declineEMIRequest)
			invites.POST("/emi-requests/:id/mute", s.muteEMIRequest)
		}

		// Split ledger
		split := authorized.Group("/split", s.requireEntitlement(billing.FeatureSplitLedger))
		{
			split.POST("/friends", s.createSplitFriend)
			split.GET("/friends", s.listSplitFriends)
			split.PUT("/friends/:id", s.updateSplitFriend)
			split.POST("/friends/:id/merge-into/:target", s.mergeSplitFriend)
			split.DELETE("/friends/:id", s.archiveSplitFriend)
			split.POST("/friends/:id/share-link", s.createSplitShareLink)
			split.DELETE("/friends/:id/share-link", s.revokeSplitShareLink)
			split.GET("/friends/:id/reminders", s.getSplitFriendReminders)
			split.PUT("/friends/:id/reminders", s.updateSplitFriendReminders)
			split.POST("/friends/:id/reminded", s.markSplitFriendReminded)
			split.GET("/payment-claims", s.listSplitPaymentClaims)
			split.POST("/payment-claims/:id/record", s.recordSplitPaymentClaim)
			split.POST("/payment-claims/:id/dismiss", s.dismissSplitPaymentClaim)
			split.POST("/groups", s.createSplitGroup)
			split.GET("/groups", s.listSplitGroups)
			split.PUT("/groups/:id", s.updateSplitGroup)
			split.PUT("/groups/:id/default-split", s.updateSplitGroupDefaultSplit)
			split.DELETE("/groups/:id", s.archiveSplitGroup)
			split.POST("/groups/:id/invite-link", s.createSplitGroupInvite)
			split.GET("/groups/:id/invites", s.listSplitGroupDirectInvites)
			split.POST("/groups/:id/invites", s.createSplitGroupDirectInvite)
			split.DELETE("/groups/:id/invites/:invite_id", s.revokeSplitGroupDirectInvite)
			split.POST("/groups/:id/leave", s.leaveSplitGroup)
			split.POST("/bills", s.createSplitBill)
			split.GET("/bills", s.listSplitBills)
			split.GET("/bills/by-entry/:entry_id", s.getSplitBillByEntry)
			split.PUT("/bills/:id", s.updateSplitBill)
			split.DELETE("/bills/:id", s.deleteSplitBill)
			split.POST("/settlements", s.createSplitSettlement)
			split.GET("/settlements", s.listSplitSettlements)
			// Declared before the `:id` routes so "pending" is never read as an
			// id. Gin's router rejects that overlap outright rather than
			// picking a winner.
			split.GET("/settlements/pending", s.listPendingSplitSettlements)
			split.POST("/settlements/:id/confirm", s.confirmSplitSettlement)
			split.POST("/settlements/:id/deny", s.denySplitSettlement)
			split.POST("/settlements/:id/dispute", s.disputeSplitSettlement)
			split.DELETE("/settlements/:id", s.deleteSplitSettlement)
			split.GET("/activity", s.listSplitActivity)
			split.GET("/balances", s.listSplitBalances)
		}

		// Financial tools
		authorized.POST("/tools/emi/calculate", s.calculateEMI)

		// Stored attachment paths stay stable in entry records. Clients exchange
		// one for a short-lived, session-bound URL immediately before display.
		authorized.GET("/uploads/:name/url", s.createSignedUploadURL)
	}

	// The bytes route is public only in the routing sense: every request needs
	// an expiring signature tied to a live owner session. Keep these response
	// headers even though uploads are already restricted by content sniffing.
	r.GET("/"+uploadDir+"/:name", s.serveSignedUpload)
	// Railway gates deploys on this route, so it has to fail when Postgres is
	// gone. A static 200 reports the service healthy while every data route
	// returns 500, which hides an outage instead of surfacing it.
	r.GET("/health", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()

		err := errors.New("database not initialised")
		if database.DB != nil {
			var sqlDB *sql.DB
			if sqlDB, err = database.DB.DB(); err == nil {
				err = sqlDB.PingContext(ctx)
			}
		}
		if err != nil {
			log.Printf("[ERROR] health check database ping failed: %v", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"ok": false, "error": "database_unreachable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return r
}

func skipsStaticBearer(path string) bool {
	return path == "/health" ||
		strings.HasPrefix(path, "/v1/auth/") ||
		strings.HasPrefix(path, "/v1/entries") ||
		// "/v1/entry-keys": not covered by the line above.
		strings.HasPrefix(path, "/v1/entry-keys") ||
		strings.HasPrefix(path, "/v1/refundables") ||
		strings.HasPrefix(path, "/v1/quick-prompts") ||
		strings.HasPrefix(path, "/v1/user") ||
		strings.HasPrefix(path, "/v1/insights") ||
		strings.HasPrefix(path, "/v1/dashboard") ||
		// The first-week state Home reads (B3).
		strings.HasPrefix(path, "/v1/first-week") ||
		// The dashboard hands the app recurring candidates, so the endpoints
		// that answer for them belong to the same session-authenticated
		// surface. Without this the static bearer gates them and every
		// dismiss, snooze and track from the app answers 401 — which is what
		// happened to the decision endpoint from the day it shipped.
		strings.HasPrefix(path, "/v1/recurring-candidates") ||
		// The Recurring tab's overview. "/v1/recurring" is not covered by the
		// candidates line above, and gating it would answer 401 in every
		// deployed environment.
		strings.HasPrefix(path, "/v1/recurring") ||
		strings.HasPrefix(path, "/v1/merchants") ||
		// "/v1/payment-suggestion" and "/v1/payment-rules": which account pays
		// for a new expense, asked by the app's add sheet.
		strings.HasPrefix(path, "/v1/payment-suggestion") ||
		strings.HasPrefix(path, "/v1/payment-rules") ||
		strings.HasPrefix(path, "/v1/categories") ||
		strings.HasPrefix(path, "/v1/events") ||
		strings.HasPrefix(path, "/v1/goals") ||
		strings.HasPrefix(path, "/v1/transfers") ||
		strings.HasPrefix(path, "/v1/money-check") ||
		// "Can I afford it?" (B6). Billing's plans are "/v1/billing/plans".
		strings.HasPrefix(path, "/v1/plans/") ||
		strings.HasPrefix(path, "/v1/accounts") ||
		strings.HasPrefix(path, "/v1/account-providers") ||
		strings.HasPrefix(path, "/v1/card-products") ||
		// Statements nested under a card are covered by the line above, but
		// the top-level ones are not: "/v1/statements/:id" and
		// "/v1/statements/upcoming" do not have "/v1/accounts" as a prefix.
		strings.HasPrefix(path, "/v1/statements") ||
		// Same for EMI plans addressed by their own id.
		strings.HasPrefix(path, "/v1/emi-plans") ||
		// One month of a friend's EMI: "/v1/emi-payer-dues/:id/paid" and its
		// siblings are not under "/v1/emi-plans".
		strings.HasPrefix(path, "/v1/emi-payer-dues") ||
		// "/v1/emi-adjustments" and "/v1/emi-adjustment-months".
		strings.HasPrefix(path, "/v1/emi-adjustment") ||
		strings.HasPrefix(path, "/v1/emi-letters") ||
		strings.HasPrefix(path, "/v1/notifications") ||
		strings.HasPrefix(path, "/v1/feedback") ||
		// Usage events from the app's queue. "/v1/events" above is occasions.
		strings.HasPrefix(path, "/v1/analytics") ||
		strings.HasPrefix(path, "/v1/budgets") ||
		strings.HasPrefix(path, "/v1/subscriptions") ||
		// Not covered by the line above: "/v1/subscription-occurrences" does
		// not have "/v1/subscriptions" as a prefix. Home's autopay review card
		// — Confirm and Correct/revert — and the pending-occurrence fetch all
		// answered 401 wherever AUTH_BEARER is set, which is every deployed
		// environment and the local .env.
		strings.HasPrefix(path, "/v1/subscription-occurrences") ||
		// Push registration. With this gated, no device token was ever stored,
		// so every push the server has tried to send had nobody to send it to
		// — including the monthly review this list was widened for.
		strings.HasPrefix(path, "/v1/push-devices") ||
		// Covers both POST /v1/upload and GET /v1/uploads/:name/url.
		strings.HasPrefix(path, "/v1/upload") ||
		// The bytes route. It carries its own authentication — an HMAC over the
		// filename and expiry, keyed on a live session's token hash — and the
		// clients that fetch it cannot send a header at all: expo-image and an
		// <img> tag issue a plain GET. Gating it on the static bearer made every
		// receipt a broken image while the signature did the real work.
		strings.HasPrefix(path, "/"+uploadDir+"/") ||
		strings.HasPrefix(path, "/v1/reports") ||
		strings.HasPrefix(path, "/v1/monthly-review") ||
		strings.HasPrefix(path, "/v1/split") ||
		// Release notes. Public, and the app holds no static bearer to send.
		strings.HasPrefix(path, "/v1/app/") ||
		strings.HasPrefix(path, "/v1/tools") ||
		strings.HasPrefix(path, "/v1/billing") ||
		strings.HasPrefix(path, "/v1/ai") ||
		strings.HasPrefix(path, "/v1/parse")
}

// staticBearerGuardedPrefixes is the deliberate half of the list above.
//
// The prefix list has now drifted twice — M1 found the recurring-candidate
// endpoints had answered 401 since the day they shipped, and M4 found three
// more the same way. It drifts because it is written as "what to let through",
// so a new route is gated by *omission*: nobody adding an endpoint thinks to
// come here, and the failure is invisible until someone runs the app against a
// backend with AUTH_BEARER set.
//
// This inverts it. Everything under /v1 must skip the static bearer unless it
// is named here, and TestEverySessionRouteSkipsTheStaticBearer walks the
// registered routes and fails when something new is not. A route that genuinely
// should be gated is now a deliberate line in this list rather than an
// oversight in the other one.
//
// It contains only /v1/admin, which carries its own admin bearer — meaning the
// static bearer currently gates nothing that is not separately authenticated.
// That is worth a decision on its own and is deliberately not made here.
var staticBearerGuardedPrefixes = []string{"/v1/admin"}

func (s *Server) handleParse(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), timepkg.Duration(s.cfg.ReqTimeoutSec)*timepkg.Second)
	defer cancel()

	if s.rejectIfAIParseDisabled(c) || s.rejectIfProviderCircuitOpen(c) {
		return
	}

	subject, subjectOK := parseCreditSubject(c)
	if !subjectOK {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_credit_subject"})
		return
	}
	if s.rejectIfAIAbuseBlocked(c, subject) || s.rejectIfAIFailureCooldown(c, subject) {
		return
	}

	if err := c.Request.ParseMultipartForm(s.cfg.MaxUploadMB * 1024 * 1024); err != nil && requestBodyTooLarge(err) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request_body_too_large"})
		return
	}

	tz := c.PostForm("tz")
	if tz == "" {
		tz = s.cfg.TZDefault
	}
	// multi=1: this app can show several transactions from one prompt (P103).
	// Old apps never send it and get exactly the single draft they always did.
	multi := c.PostForm("multi") == "1"
	if multi && s.cfg.ReqTimeoutSecBatch > s.cfg.ReqTimeoutSec {
		// Ten drafts take the model longer to write than one (P103). The
		// route's ceiling (parseReadBudget) leaves room for this; a child
		// context cannot outlive its parent (API-8).
		var cancelBatch context.CancelFunc
		ctx, cancelBatch = context.WithTimeout(c.Request.Context(), timepkg.Duration(s.cfg.ReqTimeoutSecBatch)*timepkg.Second)
		defer cancelBatch()
	}
	maxTranscriptChars := s.cfg.MaxTranscriptChars
	if multi && s.cfg.MaxTranscriptCharsBatch > maxTranscriptChars {
		maxTranscriptChars = s.cfg.MaxTranscriptCharsBatch
	}

	// The user's events, groups and friends, so a spoken "Kanatal trip" or
	// "Bubu Dudu Daily" can be spelled, matched and filled in.
	var parseUserID uint
	if value, ok := c.Get("user"); ok {
		if user, ok := value.(*models.User); ok && user != nil {
			parseUserID = user.ID
		}
	}
	knownNames, knownEvents := loadKnownNames(database.DB, parseUserID)

	var transcript string
	var audioBytes []byte
	var audioSize int64
	actionCode := ai.ActionTransactionParseText
	var usageEvent *models.AIUsageEvent
	var creditService *billing.CreditService
	file, header, err := c.Request.FormFile("audio")
	if err == nil {
		defer file.Close()
		if header.Size > s.cfg.MaxUploadMB*1024*1024 {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "file_too_large"})
			return
		}
		buf := &bytes.Buffer{}
		if _, err := io.Copy(buf, file); err != nil {
			if requestBodyTooLarge(err) {
				c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request_body_too_large"})
				return
			}
			c.JSON(400, gin.H{"error": "failed to read file"})
			return
		}
		audioBytes = buf.Bytes()
		audioSize = int64(len(audioBytes))
		if audioSize == 0 {
			c.JSON(400, gin.H{"error": "empty_audio"})
			return
		}
		var tooLong bool
		actionCode, tooLong = classifyVoiceParseAction(audioBytes)
		problem := checkVoiceUpload(audioBytes)
		if tooLong {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "audio_too_long_for_ai"})
			return
		}
		// Before anything is reserved or sent.
		if problem != "" && s.cfg.AIVoiceRequireVerified {
			c.JSON(http.StatusUnsupportedMediaType, gin.H{
				"error":   "unsupported_audio",
				"message": "Finnri couldn't read that recording. Please record it again in the app.",
			})
			return
		}
		creditService = billing.NewCreditService(database.DB)
		if s.rejectIfUnpaidVoiceTooLong(c, creditService, subject, actionCode, audioSize) {
			return
		}
		event, allowance, reserveErr := creditService.ReserveCredits(subject, actionCode, parseIdempotencyHeader(c))
		if reserveErr != nil {
			writeCreditReservationError(c, allowance, reserveErr)
			return
		}
		usageEvent = &event

		t, err := s.parser.Transcribe(ctx, header.Filename, audioBytes, knownNames.TranscriptionHint())
		if s.releaseReadIfClientCancelled(c, creditService, event.ID) {
			return
		}
		if err == nil {
			transcript = t
		} else {
			s.recordAIProviderFailure()
			log.Printf("stt error: %v", err)
			_, _ = creditService.FinalizeUsage(event.ID, billing.ProviderUsage{
				Status:            billing.UsageStatusFailedAfterProvider,
				ErrorCode:         "transcription_failed",
				AudioBytes:        &audioSize,
				SecondaryModel:    s.cfg.OpenAIWhisper,
				SecondaryProvider: "openai",
			})
			c.JSON(http.StatusBadGateway, gin.H{"error": "transcription_failed"})
			return
		}
	}

	if transcript == "" {
		transcript = c.PostForm("hint_text")
	}
	if strings.TrimSpace(transcript) == "" {
		if usageEvent != nil {
			// A recording with nothing in it. Stopping the mic sends straight
			// away, so a pocket tap or a silent room gets here easily, and
			// there was nothing to read: like a failed bill scan, it is free.
			// It still counts as a failure, so the repeated-failure cooldown
			// sees it.
			noCharge := 0
			_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
				Status:       billing.UsageStatusFailedAfterProvider,
				ErrorCode:    "empty_transcript",
				FinalCredits: &noCharge,
			})
			c.JSON(400, gin.H{
				"error":           "empty_transcript",
				"message":         "Finnri couldn't hear anything in that recording, so no credits were used. Tap the mic and say what you spent.",
				"credits_charged": 0,
			})
			return
		}
		c.JSON(400, gin.H{"error": "no audio or hint_text provided"})
		return
	}
	if maxTranscriptChars > 0 && utf8.RuneCountInString(transcript) > maxTranscriptChars {
		if usageEvent != nil {
			_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
				Status:    billing.UsageStatusFailedAfterProvider,
				ErrorCode: "transcript_too_long",
			})
		}
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error":          "transcript_too_long",
			"max_characters": maxTranscriptChars,
		})
		return
	}
	if usageEvent == nil {
		creditService = billing.NewCreditService(database.DB)
		event, allowance, reserveErr := creditService.ReserveCredits(subject, actionCode, parseIdempotencyHeader(c))
		if reserveErr != nil {
			writeCreditReservationError(c, allowance, reserveErr)
			return
		}
		usageEvent = &event
	}

	contextQuestion := c.PostForm("context_question")
	previousQuestion, hasPreviousQuestion := decodeQuestionContext(contextQuestion)
	// A follow-up question is never a list, so it keeps the single prompt.
	batchParser, canBatch := s.parser.(ai.BatchParser)
	readAsBatch := multi && canBatch && !hasPreviousQuestion
	var parsed []byte
	var parseUsage ai.Usage
	if readAsBatch {
		parsed, parseUsage, err = batchParser.ParseTextBatch(ctx, transcript, tz, knownNames)
	} else {
		parsed, parseUsage, err = s.parser.ParseText(ctx, followUpPrompt(transcript, contextQuestion), tz, knownNames)
	}
	if s.releaseReadIfClientCancelled(c, creditService, usageEvent.ID) {
		return
	}
	// Every finalisation below this line follows a call the provider actually
	// answered, so each one carries what that answer cost. The `could_not_parse`
	// branch is the exception: the call itself failed and reported nothing.
	promptTokens, completionTokens, totalTokens := tokenPointers(parseUsage)
	if err != nil {
		s.recordAIProviderFailure()
		inputChars := utf8.RuneCountInString(transcript)
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status:     billing.UsageStatusFailedAfterProvider,
			ErrorCode:  "could_not_parse",
			InputChars: &inputChars,
			AudioBytes: optionalInt64(audioSize),
		})
		c.JSON(422, gin.H{"error": "could_not_parse", "transcript": transcript})
		return
	}

	var parsedObj map[string]any
	if err := json.Unmarshal(parsed, &parsedObj); err != nil {
		inputChars := utf8.RuneCountInString(transcript)
		responseBytes := len(parsed)
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status:           billing.UsageStatusFailedAfterProvider,
			ErrorCode:        "invalid_parse_response",
			Provider:         "openai",
			Model:            s.cfg.OpenAILlmModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      totalTokens,
			InputChars:       &inputChars,
			ResponseBytes:    &responseBytes,
			AudioBytes:       optionalInt64(audioSize),
		})
		fail(c, 500, gin.H{"error": "invalid_parse_response"}, "invalid_parse_response", err)
		return
	}

	if readAsBatch {
		if items, isBatch := parsedBatchItems(parsedObj); isBatch {
			// "Rent 32,500, split it in the flat group" is one payment, not two.
			items = foldInstructionItems(items, transcript, knownNames)
			if len(items) >= 2 {
				overCap, _ := parsedObj["over_cap_text"].(string)
				s.respondParsedBatch(c, batchParseRequest{
					transcript:    transcript,
					tz:            tz,
					items:         items,
					overCapText:   overCap,
					knownNames:    knownNames,
					knownEvents:   knownEvents,
					creditService: creditService,
					usageEvent:    usageEvent,
					subject:       subject,
					actionCode:    actionCode,
					audioSize:     audioSize,
					responseBytes: len(parsed),
					reported:      parseUsage,
				})
				return
			}
			// A "batch" of one is a single draft: today's sheet (P103).
			if len(items) == 1 {
				parsedObj = items[0]
				takeBatchExtras(parsedObj)
			} else {
				parsedObj = map[string]any{}
			}
		}
	}

	// The two directions split here, before any draft normalisation runs. A
	// question is not a transaction with empty fields — normalising it as one
	// would file it under Misc, flag five fields for confirmation and hand the
	// app a draft it must not save.
	//
	// `parsedQuestionQuery` is the model's answer plus a deterministic backstop
	// for the fragments it routes to capture — "today spend" and its kind. See
	// parse_intent.go.
	rawQuery, isQuestion := parsedQuestionQuery(parsedObj, transcript)
	// A follow-up Finnri offered is a question whatever the model made of
	// it: "And the day before?" names no metric for the backstop to find.
	if !isQuestion && hasPreviousQuestion && chipFollowUp(transcript) != "" {
		rawQuery, isQuestion = nil, true
	}
	if isQuestion {
		var previous *ledgerQuestion
		if hasPreviousQuestion {
			previous = &previousQuestion
		}
		s.answerParsedQuestion(c, answeredQuestionRequest{
			previous:      previous,
			userID:        c.MustGet("userID").(uint),
			transcript:    transcript,
			tz:            tz,
			rawQuery:      rawQuery,
			creditService: creditService,
			usageEventID:  usageEvent.ID,
			subject:       subject,
			actionCode:    actionCode,
			inputChars:    utf8.RuneCountInString(transcript),
			responseBytes: len(parsed),
			audioSize:     audioSize,
			reported:      parseUsage,
		})
		return
	}

	markSpokenSplit(parsedObj, transcript, knownNames)
	normalizeParsedDraft(parsedObj, transcript)
	dropUnstatedSubscription(parsedObj, transcript, knownNames)
	resolveParsedEvent(parsedObj, knownEvents)
	if !parsedDraftHasTransactionSignal(parsedObj) {
		inputChars := utf8.RuneCountInString(transcript)
		responseBytes := len(parsed)
		// An app that reads spoken days was promised that nothing understood
		// costs nothing (P106). Older apps keep today's charge.
		var finalCredits *int
		if multi {
			noCharge := 0
			finalCredits = &noCharge
		}
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status:           billing.UsageStatusFailedAfterProvider,
			FinalCredits:     finalCredits,
			ErrorCode:        "non_transactional_prompt",
			Provider:         "openai",
			Model:            s.cfg.OpenAILlmModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      totalTokens,
			InputChars:       &inputChars,
			ResponseBytes:    &responseBytes,
			AudioBytes:       optionalInt64(audioSize),
		})
		body := gin.H{
			"error":      "non_transactional_prompt",
			"message":    "Please describe an expense, income, bill, subscription, split, or payment to add.",
			"transcript": transcript,
		}
		if multi {
			body["credits_charged"] = 0
		}
		c.JSON(422, body)
		return
	}
	parsed, err = json.Marshal(parsedObj)
	if err != nil {
		inputChars := utf8.RuneCountInString(transcript)
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status:           billing.UsageStatusFailedAfterProvider,
			ErrorCode:        "serialization_failed",
			Provider:         "openai",
			Model:            s.cfg.OpenAILlmModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      totalTokens,
			InputChars:       &inputChars,
			AudioBytes:       optionalInt64(audioSize),
		})
		fail(c, 500, gin.H{"error": "serialization_failed"}, "serialization_failed", err)
		return
	}

	res, err := s.validator.Validate(gojsonschema.NewBytesLoader(parsed))
	if err != nil {
		inputChars := utf8.RuneCountInString(transcript)
		responseBytes := len(parsed)
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status:           billing.UsageStatusFailedAfterProvider,
			ErrorCode:        "validation_failed",
			Provider:         "openai",
			Model:            s.cfg.OpenAILlmModel,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			TotalTokens:      totalTokens,
			InputChars:       &inputChars,
			ResponseBytes:    &responseBytes,
			AudioBytes:       optionalInt64(audioSize),
		})
		fail(c, 500, gin.H{"error": "validation_failed"}, "validation_failed", err)
		return
	}
	if !res.Valid() {
		d := []string{}
		for _, e := range res.Errors() {
			d = append(d, e.String())
		}
		// The credit is already spent, so a draft that trips the schema is
		// worth one more attempt before it becomes nothing. Almost every
		// failure that survives the normalizer is in an optional block — a
		// split hint, a subscription hint — attached to a transaction that is
		// itself perfectly readable. Dropping the block costs the hint and
		// keeps the capture; refusing the draft costs both.
		repaired, dropped, recovered := s.repairInvalidParsedDraft(parsedObj)
		if !recovered {
			log.Printf("parse schema_invalid: %v", d)
			inputChars := utf8.RuneCountInString(transcript)
			responseBytes := len(parsed)
			_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
				Status:           billing.UsageStatusFailedAfterProvider,
				ErrorCode:        "schema_invalid",
				Provider:         "openai",
				Model:            s.cfg.OpenAILlmModel,
				PromptTokens:     promptTokens,
				CompletionTokens: completionTokens,
				TotalTokens:      totalTokens,
				InputChars:       &inputChars,
				ResponseBytes:    &responseBytes,
				AudioBytes:       optionalInt64(audioSize),
			})
			c.JSON(422, gin.H{
				"error":      "schema_invalid",
				"message":    "I heard the words but could not turn them into a transaction.",
				"details":    d,
				"transcript": transcript,
			})
			return
		}
		log.Printf("parse schema_invalid recovered by dropping %v: %v", dropped, d)
		parsed = repaired
	}

	credits, err := s.finalizeParseSuccess(
		creditService,
		usageEvent.ID,
		subject,
		actionCode,
		utf8.RuneCountInString(transcript),
		len(parsed),
		audioSize,
		parseUsage,
	)
	if err != nil {
		fail(c, 500, gin.H{"error": "credit_finalization_failed"}, "credit_finalization_failed", err)
		return
	}
	for key, value := range credits {
		parsedObj[key] = value
	}
	// Sent back with the saved entry, so AI usage can open what this read made.
	parsedObj["ai_request_id"] = usageEvent.RequestID
	c.JSON(200, parsedObj)
}

// parseDraftRepairs lists the optional blocks to try removing, narrowest first,
// when a normalised draft still fails the schema.
var parseDraftRepairs = [][]string{
	{"split_candidate_details"},
	{"subscription_candidate"},
	{"split_candidate_details", "subscription_candidate"},
}

// repairInvalidParsedDraft retries validation without the optional candidate
// blocks and, on the first combination that passes, commits it onto the draft.
//
// It reports which blocks it dropped so the caller can log what was lost. The
// user is told through `clarifications` — the same channel the review sheet
// already uses to ask about anything the parse was unsure of — rather than
// through silence.
func (s *Server) repairInvalidParsedDraft(entry map[string]any) ([]byte, []string, bool) {
	for _, fields := range parseDraftRepairs {
		attempt := make(map[string]any, len(entry))
		for key, value := range entry {
			attempt[key] = value
		}
		dropped := []string{}
		for _, field := range fields {
			if attempt[field] == nil {
				continue
			}
			attempt[field] = nil
			dropped = append(dropped, field)
			switch field {
			case "split_candidate_details":
				attempt["split_candidate"] = nil
				attempt["clarifications"] = appendUniqueAnyString(
					attempt["clarifications"],
					"I could not read the split details. Turn on Split and pick the group or friends.",
				)
			case "subscription_candidate":
				attempt["recurring_candidate"] = nil
				attempt["clarifications"] = appendUniqueAnyString(
					attempt["clarifications"],
					"I could not read the recurring details. Set them up here if this repeats.",
				)
			}
		}
		if len(dropped) == 0 {
			continue
		}
		repaired, err := json.Marshal(attempt)
		if err != nil {
			continue
		}
		result, err := s.validator.Validate(gojsonschema.NewBytesLoader(repaired))
		if err != nil || !result.Valid() {
			continue
		}
		for key, value := range attempt {
			entry[key] = value
		}
		return repaired, dropped, true
	}
	return nil, nil, false
}

// aiErrorClientAbandoned marks a cancelled read the client walked away from
// after the provider answered.
const aiErrorClientAbandoned = "client_abandoned"

// releaseReadIfClientCancelled gives a read's reserved credits back when the
// app cancelled it before the answer arrived. The app's draft sheet has a
// Cancel while it waits: "I said the wrong thing, let me say it again". A read
// the person never sees is not one they should pay for, so the reservation is
// cancelled (not finalised as failed, which would keep the charge) and nothing
// is written back to a connection that is already gone. It is marked
// aiErrorClientAbandoned so the failure cooldown still sees it (SEC-12).
//
// Only the request's own context counts. The handler's timeout context ends
// with DeadlineExceeded, which is a slow provider, not the person — that path
// keeps its existing failure handling.
func (s *Server) releaseReadIfClientCancelled(c *gin.Context, creditService *billing.CreditService, eventID uint) bool {
	if creditService == nil || !errors.Is(c.Request.Context().Err(), context.Canceled) {
		return false
	}
	event, err := creditService.CancelReservation(eventID)
	if err != nil {
		log.Printf("parse cancelled by client: release reservation %d: %v", eventID, err)
	} else if event.Status == billing.UsageStatusCancelled && event.ErrorCode == "" {
		// The provider has already answered, and may have billed the owner.
		// The person still pays nothing, but the failure cooldown counts it
		// (activeAIFailureCooldown), so cancelling every read is not a way to
		// run reads for free.
		if err := database.DB.Model(&models.AIUsageEvent{}).
			Where("id = ? AND status = ? AND error_code = ''", event.ID, billing.UsageStatusCancelled).
			Update("error_code", aiErrorClientAbandoned).Error; err != nil {
			log.Printf("parse cancelled by client: mark reservation %d: %v", eventID, err)
		}
	}
	// 499 is nginx's "client closed request"; nobody reads it, but the access
	// log then says what happened instead of a 200 with no body.
	c.AbortWithStatus(499)
	return true
}

// finalizeParseSuccess settles the credit reservation for a completed provider
// call and returns the credit fields every parse response carries.
//
// Both directions charge the same action. The reservation is made before the
// text is read, so at that point nobody — not the app, not this handler, not
// the model — knows yet whether the user is recording an expense or asking
// about one. Billing a question differently would mean reserving twice, or
// reserving after the provider call and letting an over-limit user through.
func (s *Server) finalizeParseSuccess(
	creditService *billing.CreditService,
	usageEventID uint,
	subject billing.CreditSubject,
	actionCode ai.ActionCode,
	inputChars int,
	responseBytes int,
	audioSize int64,
	reported ai.Usage,
) (map[string]any, error) {
	return s.finalizeParseSuccessAs("", creditService, usageEventID, subject, actionCode, inputChars, responseBytes, audioSize, reported)
}

// finalizeParseSuccessAs is finalizeParseSuccess for a call whose intent is
// known only after the provider answered — a typed question. The intent is
// recorded on the usage event; the credits are exactly what was reserved.
func (s *Server) finalizeParseSuccessAs(
	intent string,
	creditService *billing.CreditService,
	usageEventID uint,
	subject billing.CreditSubject,
	actionCode ai.ActionCode,
	inputChars int,
	responseBytes int,
	audioSize int64,
	reported ai.Usage,
) (map[string]any, error) {
	prompt, completion, total := tokenPointers(reported)
	providerUsage := billing.ProviderUsage{
		Status:           billing.UsageStatusSucceeded,
		Intent:           intent,
		Provider:         "openai",
		Model:            s.cfg.OpenAILlmModel,
		InputChars:       &inputChars,
		ResponseBytes:    &responseBytes,
		AudioBytes:       optionalInt64(audioSize),
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}
	if reported.Model != "" {
		providerUsage.Model = reported.Model
	}
	if audioSize > 0 {
		providerUsage.SecondaryProvider = "openai"
		providerUsage.SecondaryModel = s.cfg.OpenAIWhisper
	}
	finalized, err := creditService.FinalizeUsage(usageEventID, providerUsage)
	if err != nil {
		return nil, err
	}
	s.recordAIProviderSuccess()
	s.logCostControlAlerts()
	status, _ := creditService.CheckAllowance(subject, actionCode)
	return map[string]any{
		"credits_charged":         finalized.FinalCredits,
		"credits_remaining_today": status.DailyRemaining,
		"credits_remaining_total": status.AvailableCredits,
		"plan_code":               status.PlanCode,
	}, nil
}

func parseCreditSubject(c *gin.Context) (billing.CreditSubject, bool) {
	value, exists := c.Get("user")
	if !exists {
		return billing.CreditSubject{}, false
	}
	user, ok := value.(*models.User)
	if !ok || user == nil || user.ID == 0 {
		return billing.CreditSubject{}, false
	}
	if user.IsGuest {
		if user.DeviceID == nil || !validGuestDeviceFingerprint(*user.DeviceID) {
			return billing.CreditSubject{}, false
		}
		return billing.SubjectForGuestDeviceID(*user.DeviceID), true
	}
	return billing.SubjectForUser(user.ID), true
}

func parseIdempotencyHeader(c *gin.Context) string {
	return strings.TrimSpace(c.GetHeader("Idempotency-Key"))
}

func writeCreditReservationError(c *gin.Context, allowance billing.AllowanceResult, err error) {
	if errors.Is(err, billing.ErrInvalidCreditSubject) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_credit_subject"})
		return
	}
	if errors.Is(err, billing.ErrRequestReplayed) {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "ai_request_already_used",
			"message": "That request was already used. Please try again.",
		})
		return
	}
	if !errors.Is(err, billing.ErrAllowanceDenied) {
		fail(c, 500, gin.H{"error": "credit_reservation_failed"}, "credit_reservation_failed", nil)
		return
	}

	switch allowance.Reason {
	case billing.AllowanceDailyLimitReached:
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":            billing.AllowanceDailyLimitReached,
			"daily_limit":      allowance.DailyLimit,
			"used_today":       allowance.UsedToday,
			"required_credits": allowance.RequiredCredits,
			"reset_at":         nextCreditResetAt(time.Now().UTC()),
		})
	case billing.AllowanceInsufficientCredits, billing.AllowanceFeatureLocked, billing.AllowanceGuestNotAllowed:
		c.JSON(http.StatusPaymentRequired, gin.H{
			"error":                 allowance.Reason,
			"required_credits":      allowance.RequiredCredits,
			"available_credits":     allowance.AvailableCredits,
			"daily_limit_remaining": allowance.DailyRemaining,
			"upgrade_required":      allowance.Reason != billing.AllowanceDailyLimitReached,
		})
	default:
		c.JSON(http.StatusPaymentRequired, gin.H{
			"error":                 allowance.Reason,
			"required_credits":      allowance.RequiredCredits,
			"available_credits":     allowance.AvailableCredits,
			"daily_limit_remaining": allowance.DailyRemaining,
			"upgrade_required":      true,
		})
	}
}

func nextCreditResetAt(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
}

func optionalInt64(value int64) *int64 {
	if value <= 0 {
		return nil
	}
	return &value
}

// tokenPointers turns what a provider reported about a call into the optional
// fields the usage event stores.
//
// They are pointers because on this event nil means "the provider did not tell
// us" and zero means "it told us, and the answer was none". Writing zeros for
// an unreported call would price it at nothing and quietly understate real
// spend, so a Usage that reports nothing yields three nils and the columns
// stay null.
func tokenPointers(reported ai.Usage) (prompt, completion, total *int) {
	if !reported.Reported() {
		return nil, nil, nil
	}
	p, c, t := reported.PromptTokens, reported.CompletionTokens, reported.TotalTokens
	return &p, &c, &t
}

func (s *Server) saveEntry(c *gin.Context) {
	val, exists := c.Get("userID")
	if !exists {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	userID := val.(uint)

	var input entryInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": "invalid_json"})
		return
	}
	if input.Split != nil && !s.ensureEntitlement(c, billing.FeatureSplitLedger) {
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
		return
	}
	if input.AccountID != nil {
		var account models.Account
		if err := database.DB.Where("user_id = ? AND id = ?", userID, *input.AccountID).First(&account).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"account_id": "must belong to the current user"}})
			} else {
				fail(c, 500, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
			}
			return
		}
		resolvedMode, ok := resolveEntryMode(input.Mode, account.Type)
		if !ok {
			message := modeMessage()
			if strings.TrimSpace(input.Mode) == "" {
				message = "is required when account type is other"
			}
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"mode": message}})
			return
		}
		input.Mode = resolvedMode
	}
	if fields, err := validateEntrySplitReferences(userID, input.Split); err != nil {
		fail(c, 500, gin.H{"error": "split_lookup_failed"}, "split_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
		return
	}
	// A transaction split into a plan's group would be an ordinary bill
	// there, and that group holds one EMI and nothing else.
	if input.Split != nil && refuseBillInEMIGroup(c, input.Split.GroupID) {
		return
	}
	// Only the EMI billing step writes for_friend; a client cannot.
	input.PurposeType = serverOwnedPurposeType("", input.PurposeType)
	if input.EventID != nil {
		if message, err := entryEventProblem(userID, *input.EventID, input.Type, input.PurposeType); err != nil {
			fail(c, 500, gin.H{"error": "event_lookup_failed"}, "event_lookup_failed", err)
			return
		} else if message != "" {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"event_id": message}})
			return
		}
	}
	if input.GoalID != nil {
		if message, err := entryGoalProblem(userID, *input.GoalID, input.Type, input.PurposeType, input.Tag); err != nil {
			fail(c, 500, gin.H{"error": "goal_lookup_failed"}, "goal_lookup_failed", err)
			return
		} else if message != "" {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"goal_id": message}})
			return
		}
	}
	if input.Split != nil && isSavingsPurpose(input.PurposeType) {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"split": savingsSplitMessage}})
		return
	}

	idempotencyKey, idempotencyFields := parseIdempotencyKey(c.GetHeader("Idempotency-Key"))
	if len(idempotencyFields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": idempotencyFields})
		return
	}
	if idempotencyKey != "" {
		var existing models.Entry
		if err := database.DB.Preload("Account").
			Where("user_id = ? AND idempotency_key = ?", userID, idempotencyKey).
			First(&existing).Error; err == nil {
			c.Header("Idempotency-Replayed", "true")
			c.JSON(200, existing)
			return
		} else if err != gorm.ErrRecordNotFound {
			fail(c, 500, gin.H{"error": "idempotency_lookup_failed"}, "idempotency_lookup_failed", nil)
			return
		}
	}

	if !ensureAttachable(c, userID, "invalid_entry", "attachment", input.Attachment) {
		return
	}

	entry := input.toModel(userID)
	if idempotencyKey != "" {
		entry.IdempotencyKey = &idempotencyKey
	}
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if idempotencyKey != "" {
			claim, existed, err := claimEntryKey(tx, userID, idempotencyKey)
			if err != nil {
				return err
			}
			if claim.Cancelled {
				return errEntryKeyCancelled
			}
			if existed {
				// Another create of this key finished first (the lookup
				// below answers with it), or its entry was deleted since.
				var saved int64
				if err := tx.Model(&models.Entry{}).
					Where("user_id = ? AND idempotency_key = ?", userID, idempotencyKey).
					Count(&saved).Error; err != nil {
					return err
				}
				if saved == 0 {
					return errEntryKeyDeleted
				}
				return errEntryKeyReplayed
			}
		}
		if err := tx.Create(&entry).Error; err != nil {
			return err
		}
		return createEntrySplitBill(tx, userID, entry, input.Split)
	}); err != nil {
		if errors.Is(err, errEntryKeyCancelled) {
			c.JSON(409, gin.H{"error": "entry_key_cancelled", "message": "This save was cancelled."})
			return
		}
		if errors.Is(err, errEntryKeyDeleted) {
			c.JSON(409, gin.H{"error": "entry_deleted", "message": "This transaction was saved and then deleted, so it wasn't saved again."})
			return
		}
		if idempotencyKey != "" {
			var existing models.Entry
			if lookupErr := database.DB.Preload("Account").
				Where("user_id = ? AND idempotency_key = ?", userID, idempotencyKey).
				First(&existing).Error; lookupErr == nil {
				c.Header("Idempotency-Replayed", "true")
				c.JSON(200, existing)
				return
			}
		}
		fail(c, 500, gin.H{"error": "failed_create_entry"}, "failed_create_entry", err)
		return
	}
	_ = database.DB.Preload("Account").First(&entry, entry.ID).Error
	linkAIUsageToEntry(c, input.AIRequestID, entry.ID)
	// No notification here: the client already confirms its own save inline. Only
	// events the user could not otherwise know about belong in the inbox.
	_ = maybeCreateBudgetAlertsForEntry(entry)

	c.JSON(201, entry)
}

func (s *Server) listEntries(c *gin.Context) {
	val, exists := c.Get("userID")
	if !exists {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	userID := val.(uint)

	page, pageSize, fields := parseEntryPagination(c.Query("page"), c.Query("page_size"))
	if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_filters", "fields": fields})
		return
	}

	query, filterFields := filteredEntriesQuery(userID, c)
	if len(filterFields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_filters", "fields": filterFields})
		return
	}

	sortOrder, sortFields := parseEntrySort(c.Query("sort"))
	if len(sortFields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_filters", "fields": sortFields})
		return
	}

	var entries []models.Entry
	listQuery := query.Session(&gorm.Session{})
	var total int64
	if err := query.Count(&total).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_count_entries"}, "failed_count_entries", err)
		return
	}

	if err := listQuery.Preload("Account").
		Order(sortOrder).
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		Find(&entries).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_list_entries"}, "failed_list_entries", err)
		return
	}

	categoryCounts, err := entryCategoryCounts(userID, c)
	if err != nil {
		fail(c, 500, gin.H{"error": "failed_count_entries"}, "failed_count_entries", err)
		return
	}

	totalPages := int((total + int64(pageSize) - 1) / int64(pageSize))
	c.JSON(200, gin.H{
		"entries": entries, "page": page, "page_size": pageSize,
		"total": total, "total_pages": totalPages,
		"category_counts": categoryCounts,
	})
}

// entryCategoryCounts answers "how many would I get if I picked this category",
// so it counts against every active filter except the category one.
//
// Canonical names are the keys. Legacy rows are folded onto their canonical
// name here rather than reported separately, because the filter chips are the
// canonical list and a "Food: 12" the UI cannot render is a count nobody sees.
func entryCategoryCounts(userID uint, c *gin.Context) (map[string]int64, error) {
	query, fields := filteredEntriesQueryOmitting(userID, c, true)
	if len(fields) > 0 {
		return map[string]int64{}, nil
	}

	var rows []struct {
		Category string
		Total    int64
	}
	if err := query.
		Select("entries.category as category, count(*) as total").
		Group("entries.category").
		Scan(&rows).Error; err != nil {
		return nil, err
	}

	counts := make(map[string]int64, len(rows))
	for _, row := range rows {
		name := row.Category
		if resolved, ok := canonicalCategory(name); ok {
			name = resolved
		}
		if strings.TrimSpace(name) == "" {
			name = defaultCategory
		}
		counts[name] += row.Total
	}
	return counts, nil
}

func (s *Server) getEntry(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}

	var entry models.Entry
	if err := ownedEntries(database.DB, userID).Preload("Account").Where("id = ?", id).First(&entry).Error; err != nil {
		c.JSON(404, gin.H{"error": "entry not found"})
		return
	}

	c.JSON(200, entry)
}

func (s *Server) updateEntry(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}

	var entry models.Entry
	if err := ownedEntries(database.DB, userID).Where("id = ?", id).First(&entry).Error; err != nil {
		c.JSON(404, gin.H{"error": "entry not found"})
		return
	}

	var input updateEntryInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": "invalid_json"})
		return
	}

	amount, title, entryType := entry.Amount, entry.Title, entry.Type
	currency, source, mode, category, date := entry.Currency, entry.Source, entry.Mode, entry.Category, entry.Date
	entryTag := entry.Tag
	refundableAmount, refundExpectedOn := entry.RefundableAmount, entry.RefundExpectedOn
	refundReminderAt, refundStatus := entry.RefundReminderAt, entry.RefundStatus
	if input.Amount != nil {
		amount = *input.Amount
	}
	if input.Type != nil {
		entryType = *input.Type
	}
	if input.Title != nil {
		title = *input.Title
	}
	if input.Currency != nil {
		currency = *input.Currency
	}
	if input.Source != nil {
		source = *input.Source
	}
	if input.Mode != nil {
		mode = *input.Mode
	}
	if input.Category != nil {
		category = *input.Category
	}
	if input.Date != nil {
		date = *input.Date
	}
	if input.Tag != nil {
		entryTag = *input.Tag
	}
	if input.RefundableAmount != nil {
		refundableAmount = input.RefundableAmount
	}
	if input.RefundExpectedOn != nil {
		refundExpectedOn = input.RefundExpectedOn
	}
	if input.RefundReminderAt != nil {
		refundReminderAt = input.RefundReminderAt
	}
	if input.RefundStatus != nil {
		refundStatus = input.RefundStatus
	}
	if input.Tag != nil && !strings.EqualFold(strings.TrimSpace(*input.Tag), "Refundable") {
		refundableAmount = nil
		refundExpectedOn = nil
		refundReminderAt = nil
		refundStatus = nil
	}
	if refundableAmount != nil && refundStatus == nil {
		pending := refundStatusPending
		refundStatus = &pending
	}
	if input.AccountID.Set && input.AccountID.Value != nil && *input.AccountID.Value == 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"account_id": "must be a positive integer"}})
		return
	}
	if input.AccountID.Set && input.AccountID.Value != nil {
		var account models.Account
		if err := database.DB.Where("user_id = ? AND id = ?", userID, *input.AccountID.Value).First(&account).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"account_id": "must belong to the current user"}})
			} else {
				fail(c, 500, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
			}
			return
		}
		if input.Mode != nil {
			resolvedMode, ok := resolveEntryMode(*input.Mode, account.Type)
			if !ok {
				c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"mode": modeMessage()}})
				return
			}
			mode = resolvedMode
		} else if resolvedMode, ok := paymentModeForAccountType(account.Type); ok {
			// Re-derive even when the account is unchanged. This repairs a legacy
			// bank/debit entry's false Credit Card mode on its next explicit edit.
			mode = resolvedMode
		} else if entry.AccountID == nil || *entry.AccountID != account.ID {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"mode": "is required when account type is other"}})
			return
		}
	}
	// The source is checked only when the client sends one. An entry the
	// server wrote (autopay's "recurring", a card statement's "statement")
	// keeps its own source, which no client may send; checking the stored
	// value refused every edit of such an entry, even a note (9 Dec).
	sourceToCheck := ""
	if input.Source != nil {
		sourceToCheck = source
	}
	if fields := validateEntryValues(amount, title, entryType, currency, sourceToCheck, mode, category, date); len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
		return
	}
	if fields := validateRefundableFields(
		entryType, entryTag, amount, refundableAmount, refundExpectedOn, refundReminderAt, refundStatus,
	); len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
		return
	}
	if entry.RefundEntryID != nil && (refundableAmount == nil || refundStatus == nil || *refundStatus != refundStatusReceived) {
		// The money that came back is recorded as its own entry, and may have
		// cut the split. Undo the refund first, or the two would disagree.
		c.JSON(http.StatusConflict, gin.H{"error": "refund_recorded"})
		return
	}
	// A refund shared with the split took its amount off the bill.
	splitLimit := amount
	if entry.RefundSplit != nil {
		if amount <= entry.RefundSplit.Amount {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{
				"amount": "must stay above the refund shared with the split; undo the refund first",
			}})
			return
		}
		splitLimit = amount - entry.RefundSplit.Amount
	}
	if entry.RefundOfEntryID != nil && input.Amount != nil && *input.Amount != entry.Amount {
		var refunded models.Entry
		if err := ownedEntries(database.DB, userID).Where("id = ? AND refund_entry_id = ?", *entry.RefundOfEntryID, entry.ID).
			Limit(1).Find(&refunded).Error; err != nil {
			fail(c, 500, gin.H{"error": "failed_update_entry"}, "failed_update_entry", err)
			return
		}
		if refunded.RefundSplit != nil {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{
				"amount": "this refund was shared with the split; undo it and record it again to change the amount",
			}})
			return
		}
	}
	if input.Split.Set {
		if input.Split.Value != nil && !s.ensureEntitlement(c, billing.FeatureSplitLedger) {
			return
		}
		splitFields := map[string]string{}
		for field, message := range input.Split.Value.validate() {
			splitFields[field] = message
		}
		if input.Split.Value != nil {
			if !strings.EqualFold(entryType, "expense") {
				splitFields["split"] = "can be added only to expenses"
			}
			totalShares := models.Money(0)
			for _, participant := range input.Split.Value.Participants {
				totalShares += participant.ShareAmount
			}
			// Split with the group: the server works out the shares.
			if !input.Split.Value.SplitWithGroup && totalShares > splitLimit {
				if splitLimit < amount {
					splitFields["split.participants"] = "shares must not exceed the bill after the refund"
				} else {
					splitFields["split.participants"] = "shares must not exceed transaction amount"
				}
			}
		}
		if len(splitFields) > 0 {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": splitFields})
			return
		}
		if fields, err := validateEntrySplitReferences(userID, input.Split.Value); err != nil {
			fail(c, 500, gin.H{"error": "split_lookup_failed"}, "split_lookup_failed", err)
			return
		} else if len(fields) > 0 {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": fields})
			return
		}
		if input.Split.Value != nil && refuseBillInEMIGroup(c, input.Split.Value.GroupID) {
			return
		}
	}
	// for_friend is the server's own mark on a friend's EMI instalment: an
	// edit can neither take it off such an entry nor put it on another one.
	if input.PurposeType != nil {
		kept := serverOwnedPurposeType(entry.PurposeType, *input.PurposeType)
		input.PurposeType = &kept
	}
	purposeType := entry.PurposeType
	if input.PurposeType != nil {
		purposeType = *input.PurposeType
	}
	eventID := entry.EventID
	if input.EventID.Set {
		eventID = input.EventID.Value
		if eventID != nil {
			if message, err := entryEventProblem(userID, *eventID, entryType, purposeType); err != nil {
				fail(c, 500, gin.H{"error": "event_lookup_failed"}, "event_lookup_failed", err)
				return
			} else if message != "" {
				c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"event_id": message}})
				return
			}
		}
	} else if eventID != nil && !entryFitsEvent(entryType, purposeType) {
		// An expense edited into income leaves its event: events hold
		// expenses only, and nobody would think to unlink it first.
		eventID = nil
	}
	entry.EventID = eventID
	if input.Split.Set && input.Split.Value != nil && isSavingsPurpose(purposeType) {
		c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"split": savingsSplitMessage}})
		return
	}
	// An expense with a split bill edited into a set-aside must drop the split
	// in the same request (the app sends split: null). Otherwise friends would
	// still owe their share of money that was "set aside".
	if !input.Split.Set && isSavingsPurpose(purposeType) && !isSavingsPurpose(entry.PurposeType) {
		var bills int64
		if err := database.DB.Model(&models.SplitBill{}).
			Where("user_id = ? AND entry_id = ?", userID, entry.ID).Count(&bills).Error; err != nil {
			fail(c, 500, gin.H{"error": "split_lookup_failed"}, "split_lookup_failed", err)
			return
		}
		if bills > 0 {
			c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"split": savingsSplitMessage}})
			return
		}
	}
	goalID := entry.GoalID
	if input.GoalID.Set {
		goalID = input.GoalID.Value
		if goalID != nil {
			if message, err := entryGoalProblem(userID, *goalID, entryType, purposeType, entryTag); err != nil {
				fail(c, 500, gin.H{"error": "goal_lookup_failed"}, "goal_lookup_failed", err)
				return
			} else if message != "" {
				c.JSON(422, gin.H{"error": "invalid_entry", "fields": gin.H{"goal_id": message}})
				return
			}
		}
	} else if goalID != nil && !entryFitsGoal(entryType, purposeType, entryTag) {
		// A set-aside edited into an ordinary expense stops counting towards
		// its goal, the way an expense edited into income leaves its event.
		goalID = nil
	}
	entry.GoalID = goalID
	if input.Title != nil {
		entry.Title = *input.Title
	}
	if input.Amount != nil {
		entry.Amount = *input.Amount
	}
	if input.Type != nil {
		entry.Type = strings.ToLower(*input.Type)
	}
	if input.Currency != nil {
		entry.Currency = strings.ToUpper(strings.TrimSpace(*input.Currency))
	}
	if input.Source != nil {
		entry.Source = strings.ToLower(strings.TrimSpace(*input.Source))
	}
	entry.Mode = mode
	if input.CardNetwork != nil {
		entry.CardNetwork = *input.CardNetwork
	}
	if input.Category != nil {
		entry.Category = *input.Category
		if resolved, ok := categoryForSave(entry.Category, entry.Type); ok {
			entry.Category = resolved
		}
	}
	if input.Notes != nil {
		entry.Notes = *input.Notes
	}
	if input.Merchant != nil {
		entry.Merchant = *input.Merchant
	}
	if input.PurposeType != nil {
		entry.PurposeType = *input.PurposeType
	}
	if input.Date != nil {
		entry.Date = *input.Date
	}
	if input.Time != nil {
		entry.Time = *input.Time
	}
	if input.Tag != nil {
		entry.Tag = *input.Tag
	}
	entry.RefundableAmount = refundableAmount
	entry.RefundExpectedOn = refundExpectedOn
	entry.RefundReminderAt = refundReminderAt
	refundStatusChanged := !sameOptionalString(entry.RefundStatus, refundStatus)
	entry.RefundStatus = refundStatus
	if input.Tags != nil {
		entry.Tags = *input.Tags
	}
	if input.SourceText != nil {
		entry.SourceText = *input.SourceText
	}
	if !ensureAttachable(c, userID, "invalid_entry", "attachment", optionalValue(input.Attachment)) {
		return
	}
	if input.Attachment != nil {
		entry.Attachment = *input.Attachment
	}
	if input.AccountID.Set {
		entry.AccountID = input.AccountID.Value
	}

	// Read before saving: the edit can replace the receipt, and rewrites or
	// removes the entry's split bills along with theirs. An edit that sends
	// neither a receipt nor a split removes no file: syncing the split bill can
	// still overwrite a receipt it alone carried, which nobody asked to delete.
	var previousFiles []string
	if input.Attachment != nil || input.Split.Set {
		previousFiles = entryFiles(database.DB, userID, entry.ID)
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		// The refund link is written only by receive and undo; an edit read
		// before them must not put an old link back.
		if err := tx.Omit("refund_entry_id", "refund_of_entry_id", "refund_split", "refund_resolved_at").
			Save(&entry).Error; err != nil {
			return err
		}
		if refundStatusChanged {
			var resolvedAt any
			if refundStatus != nil && *refundStatus != refundStatusPending {
				resolvedAt = time.Now()
			}
			if err := tx.Model(&models.Entry{}).Where("id = ?", entry.ID).
				Update("refund_resolved_at", resolvedAt).Error; err != nil {
				return err
			}
		}
		if input.Split.Set {
			return replaceEntrySplitBill(tx, userID, entry, input.Split.Value)
		}
		return tx.Model(&models.SplitBill{}).Where("user_id = ? AND entry_id = ?", userID, entry.ID).
			Updates(map[string]any{"mode": entry.Mode, "category": entry.Category,
				"merchant": entry.Merchant, "tag": entry.Tag, "time": entry.Time, "attachment": entry.Attachment}).Error
	}); err != nil {
		fail(c, 500, gin.H{"error": "failed_update_entry"}, "failed_update_entry", err)
		return
	}
	deleteDroppedFiles(previousFiles, entry.Attachment)
	_ = database.DB.Preload("Account").First(&entry, entry.ID).Error
	// See createEntry: the user performed this edit and saw it succeed.
	_ = maybeCreateBudgetAlertsForEntry(entry)

	c.JSON(200, entry)
}

func userOwnsAccount(userID, accountID uint) (bool, error) {
	var count int64
	err := database.DB.Model(&models.Account{}).
		Where("id = ? AND user_id = ?", accountID, userID).
		Count(&count).Error
	return count == 1, err
}

// serverOwnedPurposeType settles what purpose an entry is saved with when a
// client sends one.
//
// for_friend marks a card instalment a friend is paying back, and it is what
// keeps that instalment out of every spending total. It is written by the EMI
// billing step and by nothing else: an entry that carries it keeps it whatever
// an edit sends (the app's form posts a purpose with every save), and an entry
// that does not carry it cannot be given it.
func serverOwnedPurposeType(stored, requested string) string {
	if strings.EqualFold(strings.TrimSpace(stored), friendEMIPurposeType) {
		return friendEMIPurposeType
	}
	if strings.EqualFold(strings.TrimSpace(requested), friendEMIPurposeType) {
		return stored
	}
	// The rollups match 'savings' exactly; " Savings" would otherwise pass
	// the goal check and then count as spending.
	if strings.EqualFold(strings.TrimSpace(requested), savingsPurposeType) {
		return savingsPurposeType
	}
	return requested
}

func ownedEntries(db *gorm.DB, userID uint) *gorm.DB {
	return db.Where("user_id = ?", userID)
}

// deleteEntryDependents clears what exists only because of an entry, ahead of
// deleting it.
func deleteEntryDependents(tx *gorm.DB, userID, entryID uint) error {
	// A refund's entry going means the money is not back yet: reopen the
	// expense it refunded and give the split its shares back.
	var entry models.Entry
	if err := ownedEntries(tx, userID).Where("id = ? AND refund_of_entry_id IS NOT NULL", entryID).
		Limit(1).Find(&entry).Error; err != nil {
		return err
	}
	if entry.ID != 0 {
		if err := reopenRefundOf(tx, userID, entry); err != nil {
			return err
		}
	}
	if err := deleteEntrySplitBills(tx, userID, entryID); err != nil {
		return err
	}
	// A recurring payment's entry is filed against its due date; dropping
	// that filing also frees the date to be logged again.
	return deleteSubscriptionOccurrences(tx, userID, "entry_id", entryID)
}

func (s *Server) deleteEntry(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}

	var entry models.Entry
	if err := ownedEntries(database.DB, userID).Where("id = ?", id).First(&entry).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(404, gin.H{"error": "entry not found"})
			return
		}
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}

	files := entryFiles(database.DB, userID, entry.ID)

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := deleteEntryDependents(tx, userID, uint(id)); err != nil {
			return err
		}
		result := ownedEntries(tx, userID).Where("id = ?", id).Delete(&models.Entry{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	}); err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(404, gin.H{"error": "entry not found"})
			return
		}
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}
	// Removed only if no other record still names them.
	deleteLocalUploadFiles(files)
	// See createEntry: the user performed this delete and saw it succeed.

	c.JSON(200, gin.H{"message": "entry deleted"})
}

func (s *Server) listQuickPrompts(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var prompts []models.QuickPrompt
	if err := database.DB.Where("user_id = ?", userID).Find(&prompts).Error; err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}

	// Seed default prompts if none exist
	if len(prompts) == 0 {
		defaults := []models.QuickPrompt{
			{UserID: userID, Title: "Morning Coffee", Type: "expense", Amount: 150, Mode: "Cash", Category: "Food & Drinks", Icon: "coffee-outline"},
			{UserID: userID, Title: "Metro Recharge", Type: "expense", Amount: 500, Mode: "UPI", Category: "Travel", Icon: "train"},
			{UserID: userID, Title: "Car Fuel", Type: "expense", Amount: 3000, Mode: "Credit Card", Category: "Transport", Icon: "gas-station-outline"},
		}
		for _, p := range defaults {
			database.DB.Create(&p)
		}
		// Fetch again to get IDs and updated list
		database.DB.Where("user_id = ?", userID).Find(&prompts)
	}

	c.JSON(200, prompts)
}

func (s *Server) saveQuickPrompt(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var prompt models.QuickPrompt
	if err := c.BindJSON(&prompt); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	prompt.ID = 0
	prompt.UserID = userID
	if fields, err := normalizeQuickPrompt(&prompt, userID); err != nil {
		fail(c, 500, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_quick_prompt", "fields": fields})
		return
	}
	if err := database.DB.Create(&prompt).Error; err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}

	c.JSON(201, prompt)
}

func (s *Server) updateQuickPrompt(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}

	var prompt models.QuickPrompt
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&prompt).Error; err != nil {
		c.JSON(404, gin.H{"error": "prompt not found"})
		return
	}

	if err := c.BindJSON(&prompt); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	prompt.ID = uint(id)
	prompt.UserID = userID
	if fields, err := normalizeQuickPrompt(&prompt, userID); err != nil {
		fail(c, 500, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_quick_prompt", "fields": fields})
		return
	}
	if err := database.DB.Save(&prompt).Error; err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}

	c.JSON(200, prompt)
}

// normalizeQuickPrompt tidies what was typed and checks what the prompt points
// at, returning field errors in the shape the entry endpoints use.
//
// An update binds onto the stored row, so a field the client leaves out keeps
// its value — which is what lets an app build that predates these fields edit
// a prompt without wiping the account, merchant, tag or notes set elsewhere.
func normalizeQuickPrompt(prompt *models.QuickPrompt, userID uint) (gin.H, error) {
	prompt.Title = strings.TrimSpace(prompt.Title)
	prompt.Merchant = strings.TrimSpace(prompt.Merchant)
	prompt.Tag = strings.TrimSpace(prompt.Tag)
	prompt.Notes = strings.TrimSpace(prompt.Notes)
	prompt.Type = strings.ToLower(strings.TrimSpace(prompt.Type))
	if prompt.Type == "" {
		prompt.Type = "expense"
	}

	fields := gin.H{}
	if prompt.Type != "expense" && prompt.Type != "income" {
		fields["type"] = "must be expense or income"
	}
	if prompt.AccountID != nil && *prompt.AccountID == 0 {
		prompt.AccountID = nil
	}
	if prompt.AccountID != nil {
		var count int64
		if err := database.DB.Model(&models.Account{}).
			Where("user_id = ? AND id = ?", userID, *prompt.AccountID).
			Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			fields["account_id"] = "must belong to the current user"
		}
	}
	return fields, nil
}

func (s *Server) deleteQuickPrompt(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}

	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).Delete(&models.QuickPrompt{}).Error; err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}

	c.JSON(200, gin.H{"message": "prompt deleted"})
}

func (s *Server) updateProfile(c *gin.Context) {
	val, exists := c.Get("userID")
	if !exists {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	userID := val.(uint)

	var payload struct {
		Username   string `json:"username"`
		Email      string `json:"email"`
		Phone      string `json:"phone"`
		ClaimToken string `json:"claim_token"`
	}

	if err := c.BindJSON(&payload); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}

	if strings.TrimSpace(payload.Username) == "" {
		c.JSON(400, gin.H{"error": "Username cannot be empty"})
		return
	}

	var user models.User
	if err := database.DB.First(&user, userID).Error; err != nil {
		c.JSON(404, gin.H{"error": "User not found"})
		return
	}

	// The app and the web send back the name they were shown. For somebody
	// whose unique username carries a counter (`Rahul 7`, shown as "Rahul"),
	// that is their typed name, which another account may hold: it is not a
	// rename, so it is neither checked nor stored (BUG-2).
	keepName := user.DisplayName != "" && payload.Username == user.DisplayName

	// 1. Check Username Uniqueness
	if !keepName {
		var existingUser models.User
		if err := database.DB.Where("username = ? AND id != ?", payload.Username, userID).First(&existingUser).Error; err == nil {
			c.JSON(409, gin.H{"error": "Username is already taken"})
			return
		}
	}

	emailChanged := payload.Email != "" && (user.Email == nil || *user.Email != payload.Email)
	phoneChanged := payload.Phone != "" && (user.Phone == nil || *user.Phone != payload.Phone)
	if emailChanged && phoneChanged {
		c.JSON(403, gin.H{"error": "Only one verified contact field can be updated at a time."})
		return
	}

	if emailChanged || phoneChanged {
		claim, err := consumeClaimToken(payload.ClaimToken)
		if err != nil {
			c.JSON(403, gin.H{"error": "Contact verification required. Please verify OTP."})
			return
		}
		if emailChanged {
			_, normalizedEmail, err := normalizeIdentifier(payload.Email)
			if err != nil || claim.IdentifierType != "email" || claim.Identifier != normalizedEmail {
				c.JSON(403, gin.H{"error": "Email verification required. Please verify OTP."})
				return
			}
			user.Email = &normalizedEmail
		}
		if phoneChanged {
			_, normalizedPhone, err := normalizeIdentifier(payload.Phone)
			if err != nil || claim.IdentifierType != "phone" || claim.Identifier != normalizedPhone {
				c.JSON(403, gin.H{"error": "Phone verification required. Please verify OTP."})
				return
			}
			user.Phone = &normalizedPhone
		}
	} else if payload.Email == "" {
		// Optional: Allow clearing email? Or just ignore if empty?
		// For now assuming empty string in payload means 'no change' or 'clear' managed by FE logic.
		// If explicit clear is needed, logic might differ. Assuming update sends current value if unchanged.
	}

	if !keepName {
		// A name they chose here is the username itself.
		user.Username = payload.Username
		user.DisplayName = ""
	}

	if err := database.DB.Save(&user).Error; err != nil {
		fail(c, 500, gin.H{"error": "Failed to update profile."}, "Failed to update profile.", err)
		return
	}
	if err := reconcileSplitIdentities(database.DB, user.ID); err != nil {
		fail(c, 500, gin.H{"error": "Failed to reconcile split identities."}, "Failed to reconcile split identities.", err)
		return
	}

	// Re-serialize user to ensure clean JSON response
	c.JSON(200, gin.H{"user": user})
}

func (s *Server) deleteUser(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	user := models.User{ID: userID}
	if value, exists := c.Get("user"); exists {
		if currentUser, ok := value.(*models.User); ok && currentUser != nil {
			user = *currentUser
		}
	}
	if user.ID == 0 {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if user.Email == nil && user.Phone == nil {
		if err := database.DB.First(&user, userID).Error; err != nil {
			c.JSON(404, gin.H{"error": "user_not_found"})
			return
		}
	}

	attachments, err := deleteUserData(database.DB, user)
	if err != nil {
		fail(c, 500, gin.H{"error": "failed_delete_user"}, "failed_delete_user", err)
		return
	}
	deleteLocalUploadFiles(attachments)
	c.JSON(200, gin.H{"message": "account deleted"})
}

func deleteUserData(db *gorm.DB, user models.User) ([]string, error) {
	if user.ID == 0 {
		return nil, errors.New("user_id_required")
	}

	var attachments []string
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.Entry{}).
			Where("user_id = ? AND attachment <> ?", user.ID, "").
			Pluck("attachment", &attachments).Error; err != nil {
			return err
		}

		var splitAttachments []string
		if err := tx.Model(&models.SplitBill{}).Where("user_id = ? AND attachment <> ?", user.ID, "").Pluck("attachment", &splitAttachments).Error; err != nil {
			return err
		}
		attachments = append(attachments, splitAttachments...)

		var groupPhotos []string
		if err := tx.Model(&models.SplitGroup{}).Where("user_id = ? AND photo_url <> ?", user.ID, "").Pluck("photo_url", &groupPhotos).Error; err != nil {
			return err
		}
		attachments = append(attachments, groupPhotos...)

		var feedbackAttachments []models.StringArray
		if err := tx.Model(&models.Feedback{}).Where("user_id = ?", user.ID).Pluck("attachments", &feedbackAttachments).Error; err != nil {
			return err
		}
		for _, files := range feedbackAttachments {
			attachments = append(attachments, files...)
		}

		var emiLetters []models.StringArray
		if err := tx.Model(&models.CardEMIPlan{}).Where("user_id = ?", user.ID).Pluck("letter_files", &emiLetters).Error; err != nil {
			return err
		}
		for _, files := range emiLetters {
			attachments = append(attachments, files...)
		}

		// Payments are kept as the financial record (GST, Razorpay
		// reconciliation); only the link to the person goes. Clearing
		// subscription_id too lets the user_subscriptions delete below run.
		if err := tx.Model(&models.Payment{}).Where("user_id = ?", user.ID).
			Updates(map[string]any{"user_id": nil, "subscription_id": nil}).Error; err != nil {
			return fmt.Errorf("detach payments: %w", err)
		}

		// Everything the person uploaded goes with them, including files they
		// never attached: deleteLocalUploadFiles removes each one no record names
		// once this commits. A file somebody else's record still names (a shared
		// split receipt) stays, and keeps its row without the person.
		var uploaded []string
		if err := tx.Model(&models.Upload{}).Where("user_id = ?", user.ID).
			Pluck("name", &uploaded).Error; err != nil {
			return fmt.Errorf("list uploads: %w", err)
		}
		for _, name := range uploaded {
			attachments = append(attachments, uploadDir+"/"+name)
		}
		if err := tx.Model(&models.Upload{}).Where("user_id = ?", user.ID).
			Update("user_id", nil).Error; err != nil {
			return fmt.Errorf("detach uploads: %w", err)
		}

		guestDeviceHash := ""
		if user.DeviceID != nil {
			guestDeviceHash = billing.HashUsageKey(*user.DeviceID)
		}
		// The guest's usage key stays, unlinked from the grant about to be
		// deleted: a device hash and when its trial was given, which is how a
		// device gets one guest trial and a network its daily share (SECA-2).
		// Deleting it would let a guest delete and start again for a fresh
		// trial. Its network hashes go now unless the trial is inside the
		// cap's one-day window, and then within a day
		// (billing.ForgetGuestTrialNetworks). The anonymous-guest retention
		// job removes the key 90 days after its last guest sign-in.
		if guestDeviceHash != "" {
			if err := tx.Model(&models.GuestUsageKey{}).Where("guest_device_id_hash = ?", guestDeviceHash).
				Updates(map[string]any{"trial_grant_id": nil, "abuse_score": 0}).Error; err != nil {
				return fmt.Errorf("unlink guest usage key: %w", err)
			}
			if _, err := billing.ForgetGuestTrialNetworks(
				tx.Where("guest_device_id_hash = ?", guestDeviceHash), time.Now().UTC(),
			); err != nil {
				return fmt.Errorf("forget guest usage key networks: %w", err)
			}
			// A key that never had a trial (its network was full) holds no
			// place and no trial, so nothing is kept.
			if err := tx.Where("guest_device_id_hash = ? AND trial_granted_at IS NULL", guestDeviceHash).
				Delete(&models.GuestUsageKey{}).Error; err != nil {
				return fmt.Errorf("delete guest usage key: %w", err)
			}
		}

		billingDeletes := []struct {
			model          any
			name           string
			hasGuestDevice bool
		}{
			{model: &models.CreditLedger{}, name: "credit ledger", hasGuestDevice: true},
			{model: &models.AIUsageEvent{}, name: "ai usage events", hasGuestDevice: true},
			{model: &models.AIUsageLimitEvent{}, name: "ai usage limit events", hasGuestDevice: true},
			{model: &models.DailyCreditUsage{}, name: "daily credit usage", hasGuestDevice: true},
			{model: &models.AIAbuseBlock{}, name: "ai abuse blocks", hasGuestDevice: true},
			{model: &models.LifetimeQuoteRequest{}, name: "lifetime quote requests"},
			{model: &models.CreditRequest{}, name: "credit requests"},
			{model: &models.CreditGrant{}, name: "credit grants", hasGuestDevice: true},
			{model: &models.UserSubscription{}, name: "user subscriptions"},
		}
		for _, item := range billingDeletes {
			query := tx.Where("user_id = ?", user.ID)
			if guestDeviceHash != "" && item.hasGuestDevice {
				query = query.Or("guest_device_id_hash = ?", guestDeviceHash)
			}
			if err := query.Delete(item.model).Error; err != nil {
				return fmt.Errorf("delete %s: %w", item.name, err)
			}
		}

		// Friend's EMI rows hang off the plans, instalments, groups, friend
		// rows and notifications deleted below, so they go first.
		if err := deleteEMIPayerDataForUser(tx, user.ID); err != nil {
			return fmt.Errorf("delete emi payers: %w", err)
		}

		deletes := []struct {
			model any
			name  string
		}{
			{&models.FirstWeekStep{}, "first week steps"},
			{&models.SplitPaymentClaim{}, "split payment claims"},
			{&models.SplitShareLink{}, "split share links"},
			{&models.SplitSettlement{}, "split settlements"},
			{&models.SplitParticipant{}, "split participants"},
			{&models.SplitBill{}, "split bills"},
			{&models.SplitGroupUserMember{}, "split group user members"},
			{&models.SplitGroupMember{}, "split group members"},
			{&models.SplitGroupDirectInvite{}, "split group direct invites"},
			{&models.SplitGroupInvite{}, "split group invites"},
			{&models.SplitGroup{}, "split groups"},
			{&models.SplitFriend{}, "split friends"},
			{&models.BudgetAlert{}, "budget alerts"},
			{&models.Budget{}, "budgets"},
			{&models.CardStatementReminder{}, "card statement reminders"},
			{&models.CardStatementPayment{}, "card statement payments"},
			{&models.CardEMIInstallment{}, "card EMI installments"},
			{&models.CardEMIPlan{}, "card EMI plans"},
			{&models.CardStatement{}, "card statements"},
			{&models.MonthlyReview{}, "monthly reviews"},
			{&models.Feedback{}, "feedback"},
			{&models.ProductEvent{}, "product events"},
			{&models.SubscriptionReminder{}, "subscription reminders"},
			{&models.SubscriptionOccurrence{}, "subscription occurrences"},
			{&models.Subscription{}, "subscriptions"},
			{&models.RecurringCandidateDecision{}, "recurring candidate decisions"},
			{&models.PushDevice{}, "push devices"},
			{&models.UserClient{}, "user clients"},
			{&models.Notification{}, "notifications"},
			{&models.QuickPrompt{}, "quick prompts"},
			{&models.UserCategory{}, "user categories"},
			{&models.AccountRule{}, "account rules"},
			{&models.Entry{}, "entries"},
			{&models.EntryKeyClaim{}, "entry key claims"},
			{&models.MoneyWriteClaim{}, "money write claims"},
			{&models.Event{}, "events"},
			{&models.Goal{}, "goals"},
			{&models.Transfer{}, "transfers"},
			{&models.MoneyCheckDecision{}, "money check decisions"},
			{&models.Account{}, "accounts"},
			{&models.AuthSession{}, "auth sessions"},
		}
		for _, item := range deletes {
			// Unscoped: an account delete removes rows for good, including
			// settlements their author had already taken back (soft-deleted).
			if err := tx.Unscoped().Where("user_id = ?", user.ID).Delete(item.model).Error; err != nil {
				return fmt.Errorf("delete %s: %w", item.name, err)
			}
		}

		for _, identifier := range verificationIdentifiersForUser(user) {
			if err := tx.Where("identifier_type = ? AND identifier = ?", identifier.identifierType, identifier.identifier).
				Delete(&models.AuthVerification{}).Error; err != nil {
				return fmt.Errorf("delete auth verifications: %w", err)
			}
		}

		if err := tx.Where("id = ?", user.ID).Delete(&models.User{}).Error; err != nil {
			return fmt.Errorf("delete user: %w", err)
		}
		return nil
	})
	return attachments, err
}

type verificationIdentifier struct {
	identifierType string
	identifier     string
}

func verificationIdentifiersForUser(user models.User) []verificationIdentifier {
	identifiers := make([]verificationIdentifier, 0, 2)
	if user.Email != nil {
		email := strings.TrimSpace(*user.Email)
		if email != "" {
			identifiers = append(identifiers, verificationIdentifier{identifierType: "email", identifier: strings.ToLower(email)})
		}
	}
	if user.Phone != nil {
		phone := strings.TrimSpace(*user.Phone)
		if phone != "" {
			identifiers = append(identifiers, verificationIdentifier{identifierType: "phone", identifier: phone})
		}
	}
	return identifiers
}

func localUploadPathFromAttachment(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", false
	}
	if parsed, err := url.Parse(value); err == nil && parsed.Path != "" {
		value = parsed.Path
	}

	cleaned := filepath.Clean(strings.TrimPrefix(value, "/"))
	relative, err := filepath.Rel("uploads", cleaned)
	if err != nil || relative == "." || strings.HasPrefix(relative, "..") || filepath.IsAbs(relative) {
		return "", false
	}
	return filepath.Join("uploads", relative), true
}

// deleteLocalUploadFiles removes the files no record names any more. Call it
// after the change that dropped the references has committed.
//
// It acts only on uploads/<name>. A value that points deeper is left alone: the
// lookups below go by the last part of the path, so a deeper path ending in a
// real file's name once had that file's record dropped while the file stayed.
func deleteLocalUploadFiles(attachments []string) {
	seen := make(map[string]struct{}, len(attachments))
	for _, attachment := range attachments {
		path, ok := localUploadPathFromAttachment(attachment)
		if !ok {
			continue
		}
		if _, exists := seen[path]; exists {
			continue
		}
		seen[path] = struct{}{}
		base := filepath.Base(path)
		if path != filepath.Join(uploadDir, base) || strings.HasPrefix(base, ".") {
			continue
		}
		if isRespelledUpload(base) {
			continue
		}
		// When that cannot be checked the file stays: an orphan can be swept
		// later, a removed receipt cannot be brought back.
		owners, err := uploadReferenceOwners(base)
		if err != nil {
			log.Printf("failed_delete_upload file=%s stage=references err=%v", base, err)
			continue
		}
		if len(owners) > 0 {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("failed_delete_upload file=%s err=%v", base, err)
			continue
		}
		// A sweep may have set the file aside already; that copy goes too.
		if name, ok := safeUploadName(base); ok {
			if err := os.Remove(filepath.Join(uploadTrashDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("failed_delete_upload file=%s stage=trash err=%v", base, err)
				continue
			}
		}
		forgetUpload(base)
	}
}

func cors(cfg *config.Config) gin.HandlerFunc {
	allowedOrigins := parseAllowedOrigins(cfg.AllowOrigins)
	return func(c *gin.Context) {
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin != "" {
			if _, ok := allowedOrigins[origin]; ok {
				c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
				c.Writer.Header().Set("Vary", "Origin")
				c.Writer.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Finnri-Batch")
				c.Writer.Header().Set("Access-Control-Expose-Headers", requestIDHeader)
				c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			} else if c.Request.Method == http.MethodOptions {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cors_origin_not_allowed"})
				return
			}
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	}
}

func parseAllowedOrigins(raw string) map[string]struct{} {
	allowed := make(map[string]struct{})
	for _, origin := range strings.Split(raw, ",") {
		origin = strings.TrimSpace(origin)
		if origin == "" || origin == "*" {
			continue
		}
		allowed[origin] = struct{}{}
	}
	return allowed
}

func logging() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := timepkg.Now()
		c.Next()
		log.Printf("%s %s %d %s request_id=%s user_id=%d", c.Request.Method, loggedPath(c),
			c.Writer.Status(), timepkg.Since(start), c.Writer.Header().Get(requestIDHeader), c.GetUint("userID"))
	}
}

// loggedPath is the request path as the access log may keep it. A share or
// invite link's token is the only key to what it opens (names, amounts, a UPI
// ID), so those routes are logged as their pattern, `/v1/split/share/:token`.
func loggedPath(c *gin.Context) string {
	if route := c.FullPath(); strings.Contains(route, ":token") {
		return route
	}
	return c.Request.URL.Path
}

func loadLocationOrIndia(requested, fallback string) *timepkg.Location {
	if strings.TrimSpace(requested) == "" {
		requested = fallback
	}
	if strings.TrimSpace(requested) == "" {
		requested = "Asia/Kolkata"
	}
	loc, err := timepkg.LoadLocation(requested)
	if err == nil {
		return loc
	}
	loc, err = timepkg.LoadLocation("Asia/Kolkata")
	if err == nil {
		return loc
	}
	return timepkg.FixedZone("IST", 5*3600+1800)
}

// publicOrigin resolves the scheme and host the client reached us on. A
// TLS-terminating proxy leaves Request.TLS nil, so relying on it alone would
// hand back http:// URLs that Android blocks as cleartext — and those URLs are
// persisted on the entry, so a wrong one stays wrong.
func publicOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if forwarded := firstForwardedValue(r.Header.Get("X-Forwarded-Proto")); forwarded != "" {
		scheme = forwarded
	}

	host := r.Host
	if forwarded := firstForwardedValue(r.Header.Get("X-Forwarded-Host")); forwarded != "" {
		host = forwarded
	}

	return scheme + "://" + host
}

// firstForwardedValue takes the left-most entry of a comma-separated forwarding
// header, which is the value the original client was served.
func firstForwardedValue(header string) string {
	value, _, _ := strings.Cut(header, ",")
	return strings.TrimSpace(value)
}
func (s *Server) saveAccount(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input accountInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	account := models.Account{UserID: userID}
	input.apply(&account)
	if fields, err := applyAccountCardProduct(input, &account); err != nil {
		fail(c, 500, gin.H{"error": "failed_load_card_product"}, "failed_load_card_product", err)
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	if fields, err := resolveAccountLink(userID, &account, input); err != nil {
		c.JSON(500, gin.H{"error": "failed_load_linked_account"})
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	if input.CurrentBalance != nil {
		// A new account has no entries, so today's balance is its opening.
		account.Balance = *input.CurrentBalance
		account.BalanceTracked = true
	}
	var accountCount int64
	if err := database.DB.Model(&models.Account{}).Where("user_id = ?", userID).Count(&accountCount).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_count_accounts"}, "failed_count_accounts", err)
		return
	}
	if accountCount == 0 {
		account.IsDefault = true
	}
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if account.IsDefault {
			// One default per payment method, not one per user: a new default
			// bank account leaves the default card alone.
			if err := clearOtherDefaults(tx, userID, 0, account.Type); err != nil {
				return err
			}
		}
		// A new account has no entries, so linking it moves no balance.
		return saveAccountWithLink(tx, userID, &account, accountLinkCarry{}, true)
	}); err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}
	hydrateAccountProvider(&account)
	if account.AutoCreated {
		_ = createNotification(
			userID,
			"account.needs_setup",
			"Finish setting up "+account.Name,
			"Add the missing account details so balances, bills, and matching stay accurate.",
			fmt.Sprintf("/accounts/%d", account.ID),
		)
	}
	c.JSON(201, account)
}

func (s *Server) listAccounts(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var accounts []models.Account
	if err := database.DB.Where("user_id = ?", userID).Find(&accounts).Error; err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}
	hydrateAccountProviders(accounts)

	// Each account arrives with what its transactions prove, not just what the
	// user typed into it once. See account_summary.go for the rules.
	location := loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)
	monthStart, monthEnd := monthToDateWindow(timepkg.Now().In(location))
	totals, err := loadAccountLedgerTotals(userID, monthStart, monthEnd)
	if err != nil {
		fail(c, 500, gin.H{"error": "failed_load_account_activity"}, "failed_load_account_activity", err)
		return
	}
	// Credit cards prefer their latest bill over the ledger's own arithmetic.
	statements, err := loadCardStatementContexts(userID, creditCardIDs(accounts))
	if err != nil {
		fail(c, 500, gin.H{"error": "failed_load_card_statements"}, "failed_load_card_statements", err)
		return
	}
	now := timepkg.Now().In(location)
	summarised := summariseAccounts(accounts, totals, statements, truncateDate(now).Format(apiDateLayout))
	if err := attachAnnualFeeStatus(summarised, now); err != nil {
		fail(c, 500, gin.H{"error": "failed_load_annual_fee"}, "failed_load_annual_fee", err)
		return
	}
	c.JSON(200, summarised)
}

func (s *Server) updateAccount(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}
	var account models.Account
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&account).Error; err != nil {
		c.JSON(404, gin.H{"error": "account not found"})
		return
	}
	carry, err := captureAccountLinkCarry(userID, account)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed_load_account_activity"})
		return
	}
	var input accountInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	input.apply(&account)
	if fields, err := applyAccountCardProduct(input, &account); err != nil {
		fail(c, 500, gin.H{"error": "failed_load_card_product"}, "failed_load_card_product", err)
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	if fields, err := resolveAccountLink(userID, &account, input); err != nil {
		c.JSON(500, gin.H{"error": "failed_load_linked_account"})
		return
	} else if len(fields) > 0 {
		c.JSON(422, gin.H{"error": "invalid_account", "fields": fields})
		return
	}
	if input.CurrentBalance != nil {
		if account.LinkedAccountID != nil {
			c.JSON(422, gin.H{"error": "invalid_account", "fields": gin.H{"current_balance": linkedBalanceFieldMessage}})
			return
		}
		opening, err := openingForCurrentBalance(userID, account.ID, *input.CurrentBalance)
		if err != nil {
			fail(c, 500, gin.H{"error": "failed_load_account_activity"}, "failed_load_account_activity", err)
			return
		}
		account.Balance = opening
		account.BalanceTracked = true
	}
	// Reaching the edit handler means the user intentionally reviewed the
	// account, even when they kept some optional fields empty.
	account.AutoCreated = false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if account.IsDefault {
			// One default per payment method. Turning the flag off is honoured:
			// a method with no default simply offers its accounts in order.
			if err := clearOtherDefaults(tx, userID, account.ID, account.Type); err != nil {
				return err
			}
		}
		return saveAccountWithLink(tx, userID, &account, carry, false)
	}); err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}
	hydrateAccountProvider(&account)
	// The "finish setting up" prompt asked for the bank and how to tell the
	// account apart; once both are there it is done (P49).
	if strings.TrimSpace(account.Provider) != "" && accountHasIdentifier(account) {
		resolveNotifications(database.DB.
			Where("user_id = ? AND type = ? AND action_url = ?", userID, "account.needs_setup", fmt.Sprintf("/accounts/%d", account.ID)))
	}
	c.JSON(200, account)
}

// markCardPaidOff resets only the ledger fallback used before a card has a
// priced statement. Once a statement exists, payment rows remain authoritative.
func (s *Server) markCardPaidOff(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}
	var account models.Account
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&account).Error; err != nil {
		c.JSON(404, gin.H{"error": "account_not_found"})
		return
	}
	if normalizeAccountType(account.Type) != "credit_card" {
		c.JSON(422, gin.H{"error": "not_credit_card"})
		return
	}
	var pricedStatements int64
	if err := database.DB.Model(&models.CardStatement{}).
		Where("user_id = ? AND account_id = ? AND status <> ?", userID, account.ID, statementStatusDraft).
		Count(&pricedStatements).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_check_card_statements"}, "failed_check_card_statements", err)
		return
	}
	if pricedStatements > 0 {
		c.JSON(409, gin.H{
			"error":   "statement_managed_card",
			"message": "Record the payment on the card statement instead.",
		})
		return
	}

	// Optional, as on a statement: where the money came from. Named, it is
	// shown leaving that account as a card payment — not spending, since the
	// card's spends are already logged — so that account's balance stays
	// right. Left out (an older app, or a bill somebody else paid), the card
	// is only cleared.
	var input cardStatementPaymentInput
	if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(400, gin.H{"error": "invalid_json"})
		return
	}
	var paymentEntry *models.Entry
	if input.FromAccountID != nil {
		if fields := input.validate(); len(fields) > 0 {
			c.JSON(422, gin.H{"error": "invalid_payment", "fields": fields})
			return
		}
		if *input.FromAccountID == account.ID {
			c.JSON(422, gin.H{"error": "invalid_payment", "fields": gin.H{"from_account_id": "cannot be the card being paid"}})
			return
		}
		// One read: it proves the account is the user's and gives its type, which
		// decides the payment entry's mode.
		var source models.Account
		if err := database.DB.Select("type").
			Where("id = ? AND user_id = ?", *input.FromAccountID, userID).
			First(&source).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				c.JSON(422, gin.H{"error": "invalid_payment", "fields": gin.H{"from_account_id": "account not found"}})
				return
			}
			fail(c, 500, gin.H{"error": "failed_mark_card_paid_off"}, "failed_mark_card_paid_off", err)
			return
		}
		paidOn := strings.TrimSpace(input.PaidOn)
		if paidOn == "" {
			paidOn = indiaToday(timepkg.Now())
		}
		entry := newCardPaymentEntry(userID, input.FromAccountID, accountTypeMode(source.Type), input.Amount, "INR", paidOn, input.Note)
		paymentEntry = &entry
	}

	now := timepkg.Now().UTC()
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		var lastEntryID uint
		if err := tx.Model(&models.Entry{}).
			Where("user_id = ? AND account_id = ?", userID, account.ID).
			Select("COALESCE(MAX(id), 0)").Scan(&lastEntryID).Error; err != nil {
			return err
		}
		if paymentEntry != nil {
			if err := tx.Create(paymentEntry).Error; err != nil {
				return err
			}
		}
		account.CardLedgerResetEntryID = &lastEntryID
		return tx.Model(&account).Updates(map[string]any{
			"card_ledger_reset_at": now, "card_ledger_reset_entry_id": lastEntryID,
		}).Error
	}); err != nil {
		fail(c, 500, gin.H{"error": "failed_mark_card_paid_off"}, "failed_mark_card_paid_off", err)
		return
	}
	account.CardLedgerResetAt = &now
	c.JSON(200, account)
}

func (s *Server) deleteAccount(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid id"})
		return
	}
	var account models.Account
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&account).Error; err != nil {
		c.JSON(404, gin.H{"error": "account not found"})
		return
	}
	var entryCount int64
	if err := database.DB.Model(&models.Entry{}).Where("account_id = ? AND user_id = ?", id, userID).Count(&entryCount).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_check_account_usage"}, "failed_check_account_usage", err)
		return
	}
	if entryCount > 0 {
		c.JSON(409, gin.H{"error": "account_in_use", "message": "Move or delete linked transactions before deleting this account."})
		return
	}
	transferCount, err := accountTransferCount(database.DB, userID, account.ID)
	if err != nil {
		c.JSON(500, gin.H{"error": "failed_check_account_usage"})
		return
	}
	if transferCount > 0 {
		c.JSON(409, gin.H{"error": "account_in_use", "message": "Delete the transfers to or from this account before deleting it."})
		return
	}
	var accountCount int64
	if err := database.DB.Model(&models.Account{}).Where("user_id = ?", userID).Count(&accountCount).Error; err != nil {
		fail(c, 500, gin.H{"error": "failed_count_accounts"}, "failed_count_accounts", err)
		return
	}
	if accountCount <= 1 {
		c.JSON(409, gin.H{"error": "last_account", "message": "Create another account before deleting your only account."})
		return
	}
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		// The foreign key cascades in Postgres; deleting here as well keeps a
		// database without it from offering a rule for an account that is gone.
		if err := tx.Where("account_id = ? AND user_id = ?", account.ID, userID).Delete(&models.AccountRule{}).Error; err != nil {
			return err
		}
		// A debit card or UPI account that paid from this one stands alone
		// again. Its entries are its own, so nothing else moves.
		if err := unlinkAccountsFrom(tx, userID, account.ID); err != nil {
			return err
		}
		if err := tx.Delete(&account).Error; err != nil {
			return err
		}
		if account.IsDefault {
			// The default passes to the oldest account paid the same way. A
			// method left with no account has no default to give.
			var replacement models.Account
			err := tx.Where("user_id = ? AND type IN ?", userID, models.AccountDefaultGroup(normalizeAccountType(account.Type))).
				Order("created_at asc, id asc").First(&replacement).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return tx.Model(&replacement).Update("is_default", true).Error
		}
		return nil
	}); err != nil {
		fail(c, 500, gin.H{"error": err.Error()}, "server_response", err)
		return
	}
	c.JSON(200, gin.H{"message": "account deleted"})
}

func sameOptionalString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
