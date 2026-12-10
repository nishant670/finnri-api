package http

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/billing"
	"finnri/internal/database"
	"finnri/internal/models"
)

// Credit requests: a signed-in person out of AI credits can ask the team for
// some, saying how many and why, and waits. An admin gifts them (the amount
// asked, or another) or declines with one fixed reply. Guests get the free
// trial and nothing more: asking needs an account. In the app the way in sits
// below the passes, on purpose: buying a pass comes first, this is a favour.

const (
	minCreditRequest       = 10
	maxCreditRequest       = 500
	minCreditRequestReason = 20
	maxCreditRequestReason = 500
	// creditRequestCooldown is how long after a decision before the next ask.
	creditRequestCooldown = 7 * 24 * time.Hour
	// maxCreditRequestGrant is the most an admin can give for one request.
	maxCreditRequestGrant = 10000

	creditRequestDeclinedReply = "Sorry, we can't accept your request this time."

	creditRequestApprovedNotification = "billing.credits.gifted"
	creditRequestDeclinedNotification = "billing.credits.request_declined"
	// The app opens its request screen for this. Builds older than the
	// feature have no route for it (a list tap opens nothing, a push opens
	// the list), but only newer builds can make a request.
	creditRequestActionURL  = "/billing/credit-request"
	creditRequestReasonCode = "credit_request"
)

var errCreditRequestNotPending = errors.New("credit request is not pending")

type creditRequestsResponse struct {
	Requests   []models.CreditRequest `json:"requests"`
	CanRequest bool                   `json:"can_request"`
	// RequiresAccount: guests get the free trial and nothing more; asking
	// for free credits needs an account.
	RequiresAccount bool       `json:"requires_account"`
	NextRequestAt   *time.Time `json:"next_request_at,omitempty"`
	MinCredits      int        `json:"min_credits"`
	MaxCredits      int        `json:"max_credits"`
	MinReason       int        `json:"min_reason"`
	MaxReason       int        `json:"max_reason"`
}

// creditRequestState is what a person may do now: ask, or wait until
// nextAt (a pending request has no date; it waits on the team). The wait is
// read from the latest decision itself, not from the recent list, so
// withdrawn requests can't push a decision out of view.
func creditRequestState(userID uint, now time.Time) (requests []models.CreditRequest, canRequest bool, nextAt *time.Time, err error) {
	if err = database.DB.Where("user_id = ?", userID).Order("created_at DESC, id DESC").Limit(10).Find(&requests).Error; err != nil {
		return nil, false, nil, err
	}
	var pending int64
	if err = database.DB.Model(&models.CreditRequest{}).
		Where("user_id = ? AND status = ?", userID, models.CreditRequestPending).Count(&pending).Error; err != nil {
		return nil, false, nil, err
	}
	if pending > 0 {
		return requests, false, nil, nil
	}
	var decided []models.CreditRequest
	if err = database.DB.Where("user_id = ? AND status IN ? AND decided_at IS NOT NULL", userID,
		[]string{models.CreditRequestApproved, models.CreditRequestDeclined}).
		Order("decided_at DESC").Limit(1).Find(&decided).Error; err != nil {
		return nil, false, nil, err
	}
	if len(decided) == 1 {
		until := decided[0].DecidedAt.Add(creditRequestCooldown).UTC()
		if until.After(now) {
			return requests, false, &until, nil
		}
	}
	return requests, true, nil, nil
}

func creditRequestsPayload(requests []models.CreditRequest, canRequest bool, nextAt *time.Time) creditRequestsResponse {
	if requests == nil {
		requests = []models.CreditRequest{}
	}
	return creditRequestsResponse{
		Requests: requests, CanRequest: canRequest, NextRequestAt: nextAt,
		MinCredits: minCreditRequest, MaxCredits: maxCreditRequest,
		MinReason: minCreditRequestReason, MaxReason: maxCreditRequestReason,
	}
}

// GET /v1/billing/credit-requests — the person's own requests and whether
// they can ask now.
func (s *Server) listCreditRequests(c *gin.Context) {
	user := currentUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if user.IsGuest {
		payload := creditRequestsPayload(nil, false, nil)
		payload.RequiresAccount = true
		c.JSON(http.StatusOK, payload)
		return
	}
	requests, canRequest, nextAt, err := creditRequestState(user.ID, time.Now().UTC())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_credit_requests"}, "failed_list_credit_requests", err)
		return
	}
	c.JSON(http.StatusOK, creditRequestsPayload(requests, canRequest, nextAt))
}

// POST /v1/billing/credit-requests — ask for credits.
func (s *Server) createCreditRequest(c *gin.Context) {
	user := currentUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if user.IsGuest {
		c.JSON(http.StatusForbidden, gin.H{"error": "login_required_for_credit_request"})
		return
	}
	var input struct {
		Credits int    `json:"credits"`
		Reason  string `json:"reason"`
	}
	if c.ShouldBindJSON(&input) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	reason := strings.TrimSpace(input.Reason)
	fields := gin.H{}
	if input.Credits < minCreditRequest || input.Credits > maxCreditRequest {
		fields["credits"] = fmt.Sprintf("must be between %d and %d", minCreditRequest, maxCreditRequest)
	}
	if length := utf8.RuneCountInString(reason); length < minCreditRequestReason {
		fields["reason"] = fmt.Sprintf("tell us a little more (at least %d characters)", minCreditRequestReason)
	} else if length > maxCreditRequestReason {
		fields["reason"] = fmt.Sprintf("must be %d characters or fewer", maxCreditRequestReason)
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_credit_request", "fields": fields})
		return
	}

	now := time.Now().UTC()
	_, canRequest, nextAt, err := creditRequestState(user.ID, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_credit_request"}, "failed_create_credit_request", err)
		return
	}
	if !canRequest {
		if nextAt != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "credit_request_too_soon", "next_request_at": nextAt})
		} else {
			c.JSON(http.StatusConflict, gin.H{"error": "credit_request_pending"})
		}
		return
	}

	request := models.CreditRequest{UserID: user.ID, Credits: input.Credits, Reason: reason, Status: models.CreditRequestPending}
	if err := database.DB.Create(&request).Error; err != nil {
		// The partial unique index catches a double tap that raced the check.
		var pending int64
		database.DB.Model(&models.CreditRequest{}).Where("user_id = ? AND status = ?", user.ID, models.CreditRequestPending).Count(&pending)
		if pending > 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "credit_request_pending"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_credit_request"}, "failed_create_credit_request", err)
		return
	}
	c.JSON(http.StatusCreated, request)
}

// POST /v1/billing/credit-requests/:id/cancel — withdraw a pending request.
func (s *Server) cancelCreditRequest(c *gin.Context) {
	user := currentUser(c)
	if user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "credit_request_not_found"})
		return
	}
	var request models.CreditRequest
	if err := database.DB.Where("id = ? AND user_id = ?", id, user.ID).First(&request).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "credit_request_not_found"})
		return
	}
	result := database.DB.Model(&models.CreditRequest{}).
		Where("id = ? AND status = ?", request.ID, models.CreditRequestPending).
		Updates(map[string]any{"status": models.CreditRequestCancelled, "updated_at": time.Now().UTC()})
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_cancel_credit_request"}, "failed_cancel_credit_request", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "credit_request_not_pending", "status": request.Status})
		return
	}
	_ = database.DB.First(&request, request.ID).Error
	c.JSON(http.StatusOK, request)
}

// --- Admin ---

type adminCreditRequestUser struct {
	ID       uint   `json:"id"`
	Username string `json:"username"`
	Email    string `json:"email,omitempty"`
	IsGuest  bool   `json:"is_guest"`
	IsTest   bool   `json:"is_test"`
}

type adminCreditRequestItem struct {
	Request models.CreditRequest   `json:"request"`
	User    adminCreditRequestUser `json:"user"`
	// CreditsRemaining is their balance now, to judge the ask against.
	CreditsRemaining *int `json:"credits_remaining,omitempty"`
	// Past is what this person asked for before: how often each way it went.
	PastApproved      int `json:"past_approved"`
	PastDeclined      int `json:"past_declined"`
	PastCreditsGifted int `json:"past_credits_gifted"`
}

// GET /v1/admin/credit-requests?status=pending&page=&page_size=
func (s *Server) listAdminCreditRequests(c *gin.Context) {
	page, pageSize := parseBillingPagination(c.Query("page"), c.Query("page_size"))
	query := database.DB.Model(&models.CreditRequest{})
	if status := strings.TrimSpace(c.Query("status")); status != "" && status != "all" {
		query = query.Where("status = ?", status)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_credit_requests"}, "failed_list_credit_requests", err)
		return
	}
	var rows []models.CreditRequest
	// Pending oldest first, so the longest wait is on top; decided newest first.
	order := "created_at DESC, id DESC"
	if c.Query("status") == models.CreditRequestPending {
		order = "created_at ASC, id ASC"
	}
	if err := query.Preload("User").Order(order).Limit(pageSize).Offset((page - 1) * pageSize).Find(&rows).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_credit_requests"}, "failed_list_credit_requests", err)
		return
	}

	userIDs := make([]uint, 0, len(rows))
	for _, row := range rows {
		userIDs = append(userIDs, row.UserID)
	}
	// Earlier decisions per person, to say how their asks went before this one.
	var decided []models.CreditRequest
	if len(userIDs) > 0 {
		if err := database.DB.Select("id, user_id, status, credits_granted, created_at").
			Where("user_id IN ? AND status IN ?", uniqueIDs(userIDs), []string{models.CreditRequestApproved, models.CreditRequestDeclined}).
			Find(&decided).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_credit_requests"}, "failed_list_credit_requests", err)
			return
		}
	}

	items := make([]adminCreditRequestItem, 0, len(rows))
	for _, row := range rows {
		item := adminCreditRequestItem{
			Request: row,
			User: adminCreditRequestUser{
				ID: row.User.ID, Username: row.User.Username,
				Email: maskEmail(ptrString(row.User.Email)), IsGuest: row.User.IsGuest, IsTest: row.User.IsTest,
			},
		}
		for _, past := range decided {
			if past.UserID != row.UserID || !past.CreatedAt.Before(row.CreatedAt) {
				continue
			}
			if past.Status == models.CreditRequestApproved {
				item.PastApproved++
				item.PastCreditsGifted += past.CreditsGranted
			} else {
				item.PastDeclined++
			}
		}
		if subject, ok := creditSubjectForUser(row.User); ok {
			if summary, err := buildCreditSummary(subject, false); err == nil {
				remaining := summary.TotalCreditsRemaining
				item.CreditsRemaining = &remaining
			}
		}
		items = append(items, item)
	}

	var pending int64
	_ = database.DB.Model(&models.CreditRequest{}).Where("status = ?", models.CreditRequestPending).Count(&pending).Error
	c.JSON(http.StatusOK, gin.H{
		"requests": items, "page": page, "page_size": pageSize, "total": total,
		"pending_count": pending, "decline_reply": creditRequestDeclinedReply,
	})
}

func loadCreditRequestForAdmin(c *gin.Context) (models.CreditRequest, bool) {
	id, ok := parseAdminID(c)
	if !ok {
		return models.CreditRequest{}, false
	}
	var request models.CreditRequest
	if err := database.DB.Preload("User").First(&request, id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "credit_request_not_found"})
		return request, false
	} else if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_credit_request"}, "failed_load_credit_request", err)
		return request, false
	}
	return request, true
}

func adminIDPointer(c *gin.Context) *uint {
	if admin := currentAdmin(c); admin != nil && admin.ID > 0 {
		id := admin.ID
		return &id
	}
	return nil
}

// POST /v1/admin/credit-requests/:id/approve {credits?, expires_at?} (support)
// gifts the credits and closes the request in one transaction, so a request
// is never approved without its credits nor gifted twice.
func (s *Server) approveAdminCreditRequest(c *gin.Context) {
	request, ok := loadCreditRequestForAdmin(c)
	if !ok {
		return
	}
	var input struct {
		Credits   *int   `json:"credits"`
		ExpiresAt string `json:"expires_at"`
	}
	if c.Request.ContentLength != 0 && c.ShouldBindJSON(&input) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	credits := request.Credits
	if input.Credits != nil {
		credits = *input.Credits
	}
	fields := gin.H{}
	if credits < 1 || credits > maxCreditRequestGrant {
		fields["credits"] = fmt.Sprintf("must be between 1 and %d", maxCreditRequestGrant)
	}
	var expiresAt *time.Time
	if raw := strings.TrimSpace(input.ExpiresAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil || !parsed.After(time.Now()) {
			fields["expires_at"] = "must be a future time"
		} else {
			utc := parsed.UTC()
			expiresAt = &utc
		}
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_credit_request_approval", "fields": fields})
		return
	}
	if request.Status != models.CreditRequestPending {
		c.JSON(http.StatusConflict, gin.H{"error": "credit_request_not_pending", "status": request.Status})
		return
	}
	subject, ok := creditSubjectForUser(request.User)
	if !ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "guest_without_device"})
		return
	}

	now := time.Now().UTC()
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.CreditRequest{}).
			Where("id = ? AND status = ?", request.ID, models.CreditRequestPending).
			Updates(map[string]any{
				"status": models.CreditRequestApproved, "credits_granted": credits, "grant_expires_at": expiresAt,
				"decided_by_admin_id": adminIDPointer(c), "decided_at": now, "updated_at": now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errCreditRequestNotPending
		}
		_, _, err := billing.NewCreditService(tx).GrantManualAdjustment(subject, credits, creditRequestReasonCode,
			fmt.Sprintf("credit-request:%d", request.ID), expiresAt)
		return err
	})
	if errors.Is(err, errCreditRequestNotPending) {
		c.JSON(http.StatusConflict, gin.H{"error": "credit_request_not_pending"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_approve_credit_request"}, "failed_approve_credit_request", err)
		return
	}

	title, body := creditRequestApprovedCopy(credits, expiresAt)
	if err := createNotification(request.UserID, creditRequestApprovedNotification, title, body, giftPassActionURL); err != nil {
		log.Printf("[WARN] credit request approval notification failed user=%d: %v", request.UserID, err)
	}
	c.Set(adminAuditDetailKey, gin.H{"credit_request_id": request.ID, "user_id": request.UserID, "asked": request.Credits, "credits": credits})
	_ = database.DB.First(&request, request.ID).Error
	c.JSON(http.StatusOK, request)
}

// POST /v1/admin/credit-requests/:id/decline (support) — the reply is fixed.
func (s *Server) declineAdminCreditRequest(c *gin.Context) {
	request, ok := loadCreditRequestForAdmin(c)
	if !ok {
		return
	}
	now := time.Now().UTC()
	result := database.DB.Model(&models.CreditRequest{}).
		Where("id = ? AND status = ?", request.ID, models.CreditRequestPending).
		Updates(map[string]any{
			"status": models.CreditRequestDeclined, "reply": creditRequestDeclinedReply,
			"decided_by_admin_id": adminIDPointer(c), "decided_at": now, "updated_at": now,
		})
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_decline_credit_request"}, "failed_decline_credit_request", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "credit_request_not_pending", "status": request.Status})
		return
	}
	body := fmt.Sprintf("%s You can ask again from %s.", creditRequestDeclinedReply,
		now.Add(creditRequestCooldown).In(indiaLocation()).Format("2 Jan"))
	if err := createNotification(request.UserID, creditRequestDeclinedNotification, "About your credit request", body, creditRequestActionURL); err != nil {
		log.Printf("[WARN] credit request decline notification failed user=%d: %v", request.UserID, err)
	}
	c.Set(adminAuditDetailKey, gin.H{"credit_request_id": request.ID, "user_id": request.UserID, "asked": request.Credits})
	_ = database.DB.First(&request, request.ID).Error
	c.JSON(http.StatusOK, request)
}

func creditRequestApprovedCopy(credits int, expiresAt *time.Time) (string, string) {
	amount := strings.TrimPrefix(rupeesForCopy(models.Money(int64(credits)*100)), "₹")
	title := "Your credit request was approved"
	if expiresAt == nil {
		return title, fmt.Sprintf("%s AI credits are yours to scan bills, speak expenses and more.", amount)
	}
	return title, fmt.Sprintf("%s AI credits are yours until %s to scan bills, speak expenses and more.",
		amount, expiresAt.In(indiaLocation()).Format("2 Jan"))
}
