package http

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

const (
	subscriptionReminderDueKind     = "due"
	subscriptionReminderOverdueKind = "overdue"
	subscriptionReminderCancelKind  = "cancel"
)

type subscriptionResponse struct {
	models.Subscription
	DaysUntilDue int    `json:"days_until_due"`
	DueState     string `json:"due_state"`
	// Schedule is the item's figures worked out for display; see recurring.go.
	Schedule recurringSchedule `json:"schedule"`
	// Set by mark-paid when it wrote the payment to the transactions.
	LoggedEntryID *uint `json:"logged_entry_id,omitempty"`
}

func (s *Server) createSubscription(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input subscriptionInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": fields})
		return
	}
	if input.AccountID != nil {
		if ok, err := userOwnsAccount(userID, *input.AccountID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"account_id": "must belong to the current user"}})
			return
		}
	}

	// A create sent again because its answer was lost carries the same key,
	// and gets the recurring item the first one made (see saveNewTransaction
	// in the app, which gives each step a deadline).
	idempotencyKey, keyFields := parseIdempotencyKey(c.GetHeader("Idempotency-Key"))
	if len(keyFields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": keyFields})
		return
	}
	if idempotencyKey != "" && respondWithReplayedSubscription(c, userID, idempotencyKey) {
		return
	}

	now := time.Now()
	var loggedOn *time.Time
	if raw := strings.TrimSpace(input.LogPaymentOn); raw != "" {
		parsed, _ := parseStrictAPIDate(raw) // validate() has checked the format
		// A day of slack past India's today: the app sends the phone's date,
		// and a phone set to a zone ahead of India (travelling east) is
		// already on tomorrow.
		if parsed.After(indiaDay(now).AddDate(0, 0, 1)) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"log_payment_on": "must not be in the future"}})
			return
		}
		loggedOn = &parsed
	}

	subscription := models.Subscription{UserID: userID}
	input.apply(&subscription)
	if respondSubscriptionGoalProblem(c, userID, subscription) {
		return
	}
	if idempotencyKey != "" {
		subscription.IdempotencyKey = &idempotencyKey
	}
	var loggedEntry *models.Entry
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&subscription).Error; err != nil {
			return err
		}
		if loggedOn == nil {
			return nil
		}
		entry, err := logSubscriptionPayment(tx, &subscription, *loggedOn, now)
		loggedEntry = entry
		return err
	}); err != nil {
		// Two sends of one key at once: the unique index lets one in.
		if idempotencyKey != "" && respondWithReplayedSubscription(c, userID, idempotencyKey) {
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_subscription"}, "failed_create_subscription", err)
		return
	}
	if loggedEntry != nil {
		_ = maybeCreateBudgetAlertsForEntry(*loggedEntry)
		if subscription.Status == subscriptionStatusCancelled {
			notifyRecurringCompleted(subscription)
		}
	}
	_ = database.DB.Preload("Account").First(&subscription, subscription.ID).Error
	c.JSON(http.StatusCreated, buildSubscriptionResponse(subscription, now))
}

// respondWithReplayedSubscription answers with the recurring item an earlier
// create with this key made, if there is one.
func respondWithReplayedSubscription(c *gin.Context, userID uint, idempotencyKey string) bool {
	var existing models.Subscription
	err := database.DB.Preload("Account").
		Where("user_id = ? AND idempotency_key = ?", userID, idempotencyKey).
		First(&existing).Error
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			fail(c, http.StatusInternalServerError, gin.H{"error": "idempotency_lookup_failed"}, "idempotency_lookup_failed", err)
			return true
		}
		return false
	}
	c.Header("Idempotency-Replayed", "true")
	c.JSON(http.StatusOK, buildSubscriptionResponse(existing, time.Now()))
	return true
}

func (s *Server) listSubscriptions(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	query := database.DB.Preload("Account").Where("user_id = ?", userID)
	switch strings.ToLower(strings.TrimSpace(c.DefaultQuery("status", "all"))) {
	case "", "all":
	case subscriptionStatusActive, subscriptionStatusPaused, subscriptionStatusCancelled:
		query = query.Where("status = ?", strings.ToLower(strings.TrimSpace(c.Query("status"))))
	default:
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "invalid_filters",
			"fields": gin.H{"status": "must be all, active, paused, or cancelled"},
		})
		return
	}

	var subscriptions []models.Subscription
	if err := query.Order("next_due_date asc, name asc").Find(&subscriptions).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_subscriptions"}, "failed_list_subscriptions", err)
		return
	}
	c.JSON(http.StatusOK, buildSubscriptionResponses(subscriptions, time.Now()))
}

func (s *Server) updateSubscription(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var subscription models.Subscription
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&subscription).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "subscription not found"})
		return
	}

	var input subscriptionInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": fields})
		return
	}
	if input.AccountID != nil {
		if ok, err := userOwnsAccount(userID, *input.AccountID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"account_id": "must belong to the current user"}})
			return
		}
	}

	applyInput := func(subscription *models.Subscription) {
		input.apply(subscription)
		if !input.GoalID.Set && subscription.GoalID != nil && subscription.Kind != recurringKindInvestment {
			// No longer an investment: it stops counting towards the goal.
			subscription.GoalID = nil
		}
	}
	// The whole row is saved, so it is read again under a lock first: what the
	// input leaves out (the instalments paid, say) must not go back to what it
	// was before an autopay run that overlapped this edit. The goal check reads
	// that locked copy too, since the kind or link the input leaves out may
	// have changed since the first read.
	var stale bool
	goalProblem := ""
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		current, err := lockSubscription(tx, userID, subscription.ID)
		if err != nil {
			return err
		}
		if input.staleAgainst(current) {
			// Autopay or Mark paid moved it after the form was opened.
			stale, subscription = true, current
			return nil
		}
		applyInput(&current)
		if goalProblem, err = subscriptionGoalProblem(tx, userID, current); err != nil || goalProblem != "" {
			return err
		}
		subscription = current
		return tx.Omit("Account").Save(&subscription).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "subscription not found"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_subscription"}, "failed_update_subscription", err)
		return
	}
	if goalProblem != "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"goal_id": goalProblem}})
		return
	}
	if stale {
		// Nothing saved. The item as it now stands, so the app can show it.
		c.JSON(http.StatusConflict, gin.H{
			"error":        "subscription_changed",
			"subscription": buildSubscriptionResponse(subscription, time.Now()),
		})
		return
	}
	_ = database.DB.Preload("Account").First(&subscription, subscription.ID).Error
	c.JSON(http.StatusOK, buildSubscriptionResponse(subscription, time.Now()))
}

func (s *Server) deleteSubscription(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	err = database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ? AND subscription_id = ?", userID, id).Delete(&models.SubscriptionReminder{}).Error; err != nil {
			return err
		}
		// The payments it logged stay in the ledger; only their filings go.
		if err := deleteSubscriptionOccurrences(tx, userID, "subscription_id", uint(id)); err != nil {
			return err
		}
		result := tx.Where("id = ? AND user_id = ?", id, userID).Delete(&models.Subscription{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "subscription not found"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_subscription"}, "failed_delete_subscription", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "subscription deleted"})
}

func (s *Server) markSubscriptionPaid(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var input markSubscriptionPaidInput
	if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	paidDate := indiaDay(time.Now())
	if strings.TrimSpace(input.PaidDate) != "" {
		parsed, err := parseStrictAPIDate(input.PaidDate)
		if err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"paid_date": "must use YYYY-MM-DD"}})
			return
		}
		paidDate = parsed
	}

	if mode := strings.TrimSpace(input.PaymentMode); mode != "" && normalizeSubscriptionPaymentMode(mode) == "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"payment_mode": "must be Cash, Bank Account, UPI, Credit Card, or Wallets"}})
		return
	}
	if input.AccountID != nil {
		if ok, err := userOwnsAccount(userID, *input.AccountID); err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
			return
		} else if !ok {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"account_id": "must belong to the current user"}})
			return
		}
	}

	var subscription models.Subscription
	if err := database.DB.Preload("Account").Where("id = ? AND user_id = ?", id, userID).First(&subscription).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "subscription not found"})
		return
	}
	// The payment being marked, as of this request.
	requestedDue := subscription.NextDueDate
	if _, err := parseAPIDate(requestedDue); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"next_due_date": "must use YYYY-MM-DD"}})
		return
	}
	finished := false
	alreadyMoved := false
	// Marking it paid used to move the date on and nothing else, so the
	// payment never reached the transactions. Asked to, it is written there
	// too — from the account the user names for this payment, else the item's
	// own — and filed against the due date it settled, so autopay cannot add
	// that date again.
	var loggedEntry *models.Entry
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// Read again under a lock: the whole row is saved below.
		current, err := lockSubscription(tx, userID, subscription.ID)
		if err != nil {
			return err
		}
		subscription = current
		if subscription.NextDueDate != requestedDue {
			// Autopay, or the same tap sent twice, settled it since the read
			// above. Going on would mark the next payment paid instead.
			alreadyMoved = true
			return nil
		}
		nextDue, err := advanceSubscriptionDueDate(subscription.NextDueDate, subscription.BillingInterval, paidDate)
		if err != nil {
			return err
		}
		// The due date this payment settles, before the schedule moves past it.
		settledDue := subscription.NextDueDate
		if parsed, err := parseAPIDate(settledDue); err == nil {
			settledDue = parsed.Format("2006-01-02")
		}

		subscription.LastChargedDate = paidDate.Format("2006-01-02")
		subscription.NextDueDate = nextDue
		subscription.Status = subscriptionStatusActive
		// A loan paid by hand counts its EMI exactly as autopay does; without this
		// a loan not on autopay sat at "0 of 36 paid" however often it was paid.
		if subscription.TotalInstalments > 0 {
			subscription.InstalmentsPaid++
			if subscription.InstalmentsPaid >= subscription.TotalInstalments {
				subscription.InstalmentsPaid = subscription.TotalInstalments
				subscription.Status = subscriptionStatusCancelled
				finished = true
			}
		}
		// An investment paid without writing a transaction is still money put in.
		if !input.LogTransaction && subscription.Kind == recurringKindInvestment {
			subscription.UnloggedPaid += subscription.Amount
			subscription.UnloggedPayments++
		}
		if input.LogTransaction {
			payer := subscription
			if input.AccountID != nil {
				payer.AccountID = input.AccountID
				payer.Account = nil
			}
			if mode := normalizeSubscriptionPaymentMode(input.PaymentMode); mode != "" {
				payer.PaymentMode = mode
			}
			entry, err := recordSubscriptionPayment(tx, payer, paidDate.Format("2006-01-02"), settledDue, time.Now())
			if err != nil {
				return err
			}
			loggedEntry = entry
		}
		return tx.Omit("Account").Save(&subscription).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "subscription not found"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_mark_subscription_paid"}, "failed_mark_subscription_paid", err)
		return
	}
	if alreadyMoved {
		c.JSON(http.StatusOK, buildSubscriptionResponse(subscription, paidDate))
		return
	}
	if loggedEntry != nil {
		_ = maybeCreateBudgetAlertsForEntry(*loggedEntry)
	}
	// Paid: its due and overdue reminders are done (P49). A cancel-by
	// reminder is about something else and stays.
	resolveNotifications(database.DB.
		Where("user_id = ? AND type IN ?", userID, []string{"subscription.due", "subscription.overdue"}).
		Where("id IN (?)", database.DB.Model(&models.SubscriptionReminder{}).
			Select("notification_id").
			Where("user_id = ? AND subscription_id = ? AND notification_id IS NOT NULL", userID, subscription.ID)))
	if finished {
		notifyRecurringCompleted(subscription)
	}
	_ = database.DB.Preload("Account").First(&subscription, subscription.ID).Error
	response := buildSubscriptionResponse(subscription, paidDate)
	if loggedEntry != nil {
		response.LoggedEntryID = &loggedEntry.ID
	}
	c.JSON(http.StatusOK, response)
}

func (s *Server) createSubscriptionReminders(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	created, err := syncSubscriptionReminders(userID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_subscription_reminders"}, "failed_create_subscription_reminders", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"created": created})
}

func syncSubscriptionReminders(userID uint, today time.Time) (int, error) {
	var subscriptions []models.Subscription
	if err := database.DB.
		Where("user_id = ? AND status = ?", userID, subscriptionStatusActive).
		Order("next_due_date asc").
		Find(&subscriptions).Error; err != nil {
		return 0, err
	}

	created := 0
	for _, subscription := range subscriptions {
		if subscription.CancelBeforeDue && strings.TrimSpace(subscription.CancelOnDate) != "" {
			cancelDate, err := parseAPIDate(subscription.CancelOnDate)
			if err == nil && !truncateDate(cancelDate).After(indiaDay(today)) {
				didCreate, createErr := createSubscriptionReminderIfNeeded(database.DB, subscription, subscription.CancelOnDate, subscriptionReminderCancelKind)
				if createErr != nil {
					return created, createErr
				}
				if didCreate {
					created++
				}
			}
		}
		if subscription.AutoPay && (subscription.BillingInterval == subscriptionIntervalDaily || subscription.BillingInterval == subscriptionIntervalBusinessDaily) {
			continue
		}
		dueDate, err := parseAPIDate(subscription.NextDueDate)
		if err != nil {
			continue
		}
		kind := subscriptionReminderKind(subscription, dueDate, today)
		if kind == "" {
			continue
		}
		didCreate, err := createSubscriptionReminderIfNeeded(database.DB, subscription, dueDate.Format("2006-01-02"), kind)
		if err != nil {
			return created, err
		}
		if didCreate {
			created++
		}
	}
	return created, nil
}

func subscriptionReminderKind(subscription models.Subscription, dueDate, today time.Time) string {
	today = indiaDay(today)
	dueDate = truncateDate(dueDate)
	if dueDate.Before(today) {
		return subscriptionReminderOverdueKind
	}
	daysUntil := int(dueDate.Sub(today).Hours() / 24)
	if daysUntil <= subscription.ReminderDays {
		return subscriptionReminderDueKind
	}
	return ""
}

func createSubscriptionReminderIfNeeded(db *gorm.DB, subscription models.Subscription, dueDate, kind string) (bool, error) {
	created := false
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing int64
		if err := tx.Model(&models.SubscriptionReminder{}).
			Where("user_id = ? AND subscription_id = ? AND due_date = ? AND kind = ?",
				subscription.UserID, subscription.ID, dueDate, kind).
			Count(&existing).Error; err != nil {
			return err
		}
		if existing > 0 {
			return nil
		}
		title, body := subscriptionReminderCopy(subscription, dueDate, kind)
		notification := models.Notification{
			UserID: subscription.UserID, Type: "subscription." + kind,
			// Its own subscription, so the app can stack this payment's
			// reminders and offer Mark paid in place (P46, P47). Apps since
			// 1.0 read /recurring/:id as Recurring.
			Title: title, Body: body, ActionURL: fmt.Sprintf("/recurring/%d", subscription.ID),
			Amount: moneyPointer(subscription.Amount), DueDate: datePointer(dueDate),
		}
		if err := tx.Create(&notification).Error; err != nil {
			return err
		}
		reminder := models.SubscriptionReminder{
			UserID: subscription.UserID, SubscriptionID: subscription.ID,
			DueDate: dueDate, Kind: kind, NotificationID: &notification.ID,
		}
		if err := tx.Create(&reminder).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	if err == nil && created {
		title, body := subscriptionReminderCopy(subscription, dueDate, kind)
		startUserPush(database.DB, subscription.UserID, title, body, map[string]any{"action_url": fmt.Sprintf("/recurring/%d", subscription.ID), "type": "subscription." + kind, "subscription_id": subscription.ID})
	}
	return created, err
}

func subscriptionReminderCopy(subscription models.Subscription, dueDate, kind string) (string, string) {
	name := strings.TrimSpace(subscription.Name)
	if name == "" {
		name = strings.TrimSpace(subscription.Merchant)
	}
	if name == "" {
		name = "Subscription"
	}
	noun := recurringNoun(subscription.Kind)
	amount := rupeesForCopy(subscription.Amount)
	now := time.Now()
	if subscription.Kind == recurringKindIncome {
		// Money coming in is expected, not due: the reminder asks whether it
		// arrived rather than warning about a payment to make.
		if kind == subscriptionReminderOverdueKind {
			return name + " not marked received", fmt.Sprintf("%s of %s was expected on %s. Mark it received once it is in.", name, amount, dateForCopy(dueDate, now))
		}
		if kind == subscriptionReminderCancelKind {
			return "Reminder", fmt.Sprintf("You asked to review %s today. It is next expected on %s for %s.", name, dateForCopy(subscription.NextDueDate, now), amount)
		}
		return name + " expected", fmt.Sprintf("%s of %s is expected on %s. Mark it received when it arrives.", name, amount, dateForCopy(dueDate, now))
	}
	if kind == subscriptionReminderOverdueKind {
		return noun + " overdue", fmt.Sprintf("%s was due on %s for %s.", name, dateForCopy(dueDate, now), amount)
	}
	if kind == subscriptionReminderCancelKind {
		return "Cancellation reminder", fmt.Sprintf("You asked to review cancelling %s today. Its next payment is %s for %s.", name, dateForCopy(subscription.NextDueDate, now), amount)
	}
	return noun + " due soon", fmt.Sprintf("%s is due on %s for %s.", name, dateForCopy(dueDate, now), amount)
}

func advanceSubscriptionDueDate(currentDueDate, interval string, paidDate time.Time) (string, error) {
	next, err := parseAPIDate(currentDueDate)
	if err != nil {
		return "", err
	}
	next = addSubscriptionInterval(next, interval)
	paid := truncateDate(paidDate)
	for !next.After(paid) {
		next = addSubscriptionInterval(next, interval)
	}
	return next.Format("2006-01-02"), nil
}

func addSubscriptionInterval(date time.Time, interval string) time.Time {
	switch interval {
	case subscriptionIntervalDaily:
		return date.AddDate(0, 0, 1)
	case subscriptionIntervalBusinessDaily:
		return nextNSEMutualFundDay(date)
	case subscriptionIntervalWeekly:
		return date.AddDate(0, 0, 7)
	case subscriptionIntervalBiweekly:
		return date.AddDate(0, 0, 14)
	case subscriptionIntervalQuarterly:
		return date.AddDate(0, 3, 0)
	case subscriptionIntervalYearly:
		return date.AddDate(1, 0, 0)
	default:
		return date.AddDate(0, 1, 0)
	}
}

// The NSE MF Invest calendar is the closest schedule to platform-based mutual-fund
// orders. Weekends are always excluded; exchange holidays are maintained by year.
func nextNSEMutualFundDay(date time.Time) time.Time {
	next := date.AddDate(0, 0, 1)
	for next.Weekday() == time.Saturday || next.Weekday() == time.Sunday || nseMutualFundHolidays[next.Format("2006-01-02")] {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

var nseMutualFundHolidays = map[string]bool{
	// NSE/NMFTM/71897, including the 2026 NSE MF Invest trading holidays.
	"2026-01-26": true,
	"2026-03-03": true,
	"2026-03-26": true,
	"2026-03-31": true,
	"2026-04-03": true,
	"2026-04-14": true,
	"2026-05-01": true,
	"2026-05-28": true,
	"2026-06-26": true,
	"2026-09-14": true,
	"2026-10-02": true,
	"2026-10-20": true,
	"2026-11-10": true,
	"2026-11-24": true,
	"2026-12-25": true,
}

func buildSubscriptionResponses(subscriptions []models.Subscription, now time.Time) []subscriptionResponse {
	// Investments and loans read their confirmed payments; one query for all.
	// A failure leaves the figures they cannot back off, not the list.
	if err := loadConfirmedPayments(database.DB, subscriptions); err != nil {
		log.Printf("load confirmed recurring payments: %v", err)
	}
	responses := make([]subscriptionResponse, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		responses = append(responses, buildSubscriptionResponse(subscription, now))
	}
	return responses
}

func buildSubscriptionResponse(subscription models.Subscription, now time.Time) subscriptionResponse {
	if subscription.ConfirmedPayments == nil {
		one := []models.Subscription{subscription}
		if err := loadConfirmedPayments(database.DB, one); err != nil {
			log.Printf("load confirmed recurring payments: %v", err)
		}
		subscription = one[0]
	}
	daysUntilDue := 0
	dueState := "unknown"
	if dueDate, err := parseAPIDate(subscription.NextDueDate); err == nil {
		daysUntilDue = int(truncateDate(dueDate).Sub(indiaDay(now)).Hours() / 24)
		switch {
		case subscription.Status != subscriptionStatusActive:
			dueState = subscription.Status
		case daysUntilDue < 0:
			dueState = "overdue"
		case daysUntilDue <= subscription.ReminderDays:
			dueState = "due_soon"
		default:
			dueState = "scheduled"
		}
	}
	return subscriptionResponse{
		Subscription: subscription, DaysUntilDue: daysUntilDue, DueState: dueState,
		Schedule: computeRecurringSchedule(subscription, now),
	}
}

func truncateDate(value time.Time) time.Time {
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, value.Location())
}

// respondSubscriptionGoalProblem answers 422 when a recurring item links to a
// goal it cannot; see subscriptionGoalProblem.
func respondSubscriptionGoalProblem(c *gin.Context, userID uint, subscription models.Subscription) bool {
	message, err := subscriptionGoalProblem(database.DB, userID, subscription)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "goal_lookup_failed"}, "goal_lookup_failed", err)
		return true
	}
	if message == "" {
		return false
	}
	c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_subscription", "fields": gin.H{"goal_id": message}})
	return true
}

// subscriptionGoalProblem is the field error for goal_id, or "": only an
// investment counts towards a goal, and only the user's own goal.
func subscriptionGoalProblem(db *gorm.DB, userID uint, subscription models.Subscription) (string, error) {
	if subscription.GoalID == nil {
		return "", nil
	}
	if subscription.Kind != recurringKindInvestment {
		return "can be set only on an investment", nil
	}
	return goalOwnershipProblem(db, userID, *subscription.GoalID)
}
