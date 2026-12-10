package http

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/billing"
	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/payments"
)

// maxWebhookBodyBytes caps what will be read from an unauthenticated endpoint.
// Razorpay events run to a few kilobytes; anything approaching this is not one.
const maxWebhookBodyBytes = 512 * 1024

// handleBillingWebhook is the only thing in this codebase permitted to move a
// subscription to active or write a credit grant. The checkout endpoint
// creates an order and nothing more, and the browser is never believed — it
// can be driven by anyone.
//
// Three properties have to hold together:
//
//   - Signed. The HMAC is computed over the exact bytes received. Re-encoding
//     parsed JSON reorders keys and changes the digest, so the raw body is read
//     once and passed around as bytes.
//   - Idempotent. The event id is inserted under a unique index before the
//     event is acted on, so a redelivery — which providers do routinely, and
//     which an attacker can force by replaying a body whose signature still
//     verifies — loses the insert and grants nothing.
//   - Retryable. A failure to process is recorded and answered with a 5xx so
//     the provider retries, and the recorded failure is allowed to be
//     reprocessed rather than mistaken for a duplicate.
func (s *Server) handleBillingWebhook(c *gin.Context) {
	config := s.razorpayConfig()
	if !config.Configured() {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "payment_webhook_not_configured"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxWebhookBodyBytes))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unreadable_body"})
		return
	}

	signature := c.GetHeader("X-Razorpay-Signature")
	eventID := strings.TrimSpace(c.GetHeader("X-Razorpay-Event-Id"))
	payloadHash := sha256.Sum256(body)
	hashHex := hex.EncodeToString(payloadHash[:])

	if !payments.VerifyWebhookSignature(config.WebhookSecret, body, signature) {
		// Recorded, not silently dropped: a run of these is the only visible
		// sign of either a rotated secret or somebody probing the endpoint.
		recordRejectedWebhook(hashHex, requestClientIP(c))
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_signature"})
		return
	}

	envelope, err := payments.ParseWebhook(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_payload"})
		return
	}
	if eventID == "" {
		// Razorpay always sends the header, but a body hash is a sound
		// fallback identity: an identical replay dedupes, and a genuinely
		// different event hashes differently.
		eventID = "sha256:" + hashHex
	}

	status := "duplicate"
	err = database.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		event, proceed, err := claimWebhookEvent(tx, eventID, envelope.Event, hashHex)
		if err != nil {
			return fmt.Errorf("%w: %w", errWebhookDedupe, err)
		}
		if !proceed {
			return nil
		}

		var detail string
		status, detail, err = s.applyWebhookEvent(tx, envelope)
		if err != nil {
			return err
		}
		return finishWebhookEvent(tx, event, status, detail)
	})
	if err != nil {
		if errors.Is(err, errWebhookDedupe) {
			log.Printf("[ERROR] webhook dedupe failed event=%s: %v", eventID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "webhook_dedupe_failed"})
			return
		}
		// The transaction rolled back all money writes. Keep a retryable
		// failure row if no concurrent delivery has already recorded it.
		_ = database.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.PaymentWebhookEvent{
			Provider: payments.ProviderRazorpay, EventID: eventID, EventType: envelope.Event,
			PayloadHash: hashHex, Status: models.WebhookStatusFailed, Detail: "processing failed",
		}).Error
		log.Printf("[ERROR] webhook processing failed event=%s type=%s: %v", eventID, envelope.Event, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "webhook_processing_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": status, "event": envelope.Event})
}

var errWebhookDedupe = errors.New("claim webhook event")

const legacyWebhookClaimAge = 5 * time.Minute

// The event row stays locked until all effects and the final status commit.
func claimWebhookEvent(tx *gorm.DB, eventID, eventType, payloadHash string) (models.PaymentWebhookEvent, bool, error) {
	event := models.PaymentWebhookEvent{
		Provider:    payments.ProviderRazorpay,
		EventID:     eventID,
		EventType:   eventType,
		PayloadHash: payloadHash,
		Status:      "received",
	}
	insert := tx.Clauses(clause.OnConflict{Columns: []clause.Column{
		{Name: "provider"}, {Name: "event_id"},
	}, DoNothing: true}).Create(&event)
	if insert.Error != nil || insert.RowsAffected == 1 {
		return event, insert.RowsAffected == 1, insert.Error
	}

	var existing models.PaymentWebhookEvent
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("provider = ? AND event_id = ?", payments.ProviderRazorpay, eventID).
		First(&existing).Error; err != nil {
		return existing, false, err
	}
	existing.EventType = eventType
	existing.PayloadHash = payloadHash
	switch existing.Status {
	case models.WebhookStatusFailed:
		return existing, true, nil
	case "received":
		if time.Since(existing.UpdatedAt) < legacyWebhookClaimAge {
			return existing, false, errors.New("legacy webhook claim is still fresh")
		}
		return existing, true, nil
	default:
		// Older builds used the received header as the id for a rejection.
		// A verified event must still be allowed to claim such a row.
		return existing, existing.Status == models.WebhookStatusRejected &&
			existing.Detail == "signature verification failed", nil
	}
}

func finishWebhookEvent(tx *gorm.DB, event models.PaymentWebhookEvent, status, detail string) error {
	if len(detail) > 255 {
		detail = detail[:255]
	}
	return tx.Model(&models.PaymentWebhookEvent{}).
		Where("id = ?", event.ID).
		Updates(map[string]any{
			"status": status, "detail": detail, "processed_at": time.Now().UTC(),
			"event_type": event.EventType, "payload_hash": event.PayloadHash,
		}).Error
}

func recordRejectedWebhook(payloadHash, clientIP string) {
	eventID := "unsigned:" + payloadHash
	event := models.PaymentWebhookEvent{
		Provider:    payments.ProviderRazorpay,
		EventID:     eventID,
		PayloadHash: payloadHash,
		Status:      models.WebhookStatusRejected,
		Detail:      "signature verification failed",
	}
	// A repeated replay collides on the unique index; that is fine, the first
	// rejection is already on record.
	_ = database.DB.Create(&event).Error
	log.Printf("[WARN] rejected billing webhook with bad signature from %s", clientIP)
}

// applyWebhookEvent turns a verified event into ledger changes. It returns the
// status to record, a short human detail, and an error only when the event
// should be retried.
func (s *Server) applyWebhookEvent(tx *gorm.DB, envelope payments.WebhookEnvelope) (string, string, error) {
	switch envelope.Event {
	case "payment.captured", "order.paid":
		return s.applyPaymentCaptured(tx, envelope.Payload.Payment.Entity)
	case "payment.failed":
		return applyPaymentFailed(tx, envelope.Payload.Payment.Entity)
	case "refund.created", "refund.processed":
		return applyRefund(tx, envelope.Payload.Refund.Entity)
	default:
		// Razorpay lets an account subscribe to more events than this handles.
		// An unknown event is not an error — acknowledging it stops a pointless
		// retry loop — but it must not be mistaken for something acted on.
		return models.WebhookStatusIgnored, "unhandled event " + envelope.Event, nil
	}
}

// applyPaymentCaptured is the money-in path: it marks the payment captured,
// grants the subscription period, and issues the credits that come with it.
func (s *Server) applyPaymentCaptured(tx *gorm.DB, entity payments.WebhookPayment) (string, string, error) {
	if entity.OrderID == "" {
		return models.WebhookStatusIgnored, "capture event carried no order id", nil
	}

	var payment models.Payment
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider = ? AND provider_order_id = ?", payments.ProviderRazorpay, entity.OrderID).
		First(&payment).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// An order this deployment never created. Retrying will not conjure
		// one, so acknowledge and record it rather than looping forever.
		return models.WebhookStatusIgnored, "no local payment for order " + entity.OrderID, nil
	}
	if err != nil {
		return "", "", err
	}
	if payment.Status == models.PaymentStatusRefunded {
		return models.WebhookStatusIgnored, "payment already refunded", nil
	}
	if payment.Status == models.PaymentStatusCaptured {
		if err := repairCapturedPaymentCredits(tx, payment); err != nil {
			return "", "", err
		}
		return models.WebhookStatusIgnored, "payment already captured", nil
	}

	// Defence in depth. Razorpay enforces the order amount at its end, but a
	// capture for less than the plan's price must never buy the plan.
	if entity.AmountMinor > 0 && entity.AmountMinor < payment.AmountMinor {
		log.Printf("[WARN] capture underpays order=%s paid=%d expected=%d", entity.OrderID, entity.AmountMinor, payment.AmountMinor)
		return models.WebhookStatusRejected, fmt.Sprintf("amount mismatch: paid %d, expected %d", entity.AmountMinor, payment.AmountMinor), nil
	}

	// The person deleted their account after opening this order. The money
	// is taken, so the capture is still recorded, but there is no one to grant
	// a period to; the log is what lets support refund it.
	if payment.UserID == nil {
		now := time.Now().UTC()
		if err := tx.Model(&models.Payment{}).Where("id = ?", payment.ID).Updates(map[string]any{
			"status":              models.PaymentStatusCaptured,
			"provider_payment_id": entity.ID,
			"method":              entity.Method,
			"captured_at":         now,
			"updated_at":          now,
		}).Error; err != nil {
			return "", "", err
		}
		log.Printf("[WARN] payment captured for a deleted account order=%s payment=%s, refund it", entity.OrderID, entity.ID)
		return models.WebhookStatusIgnored, "captured for a deleted account", nil
	}
	userID := *payment.UserID

	var plan models.Plan
	if err := tx.First(&plan, payment.PlanID).Error; err != nil {
		return "", "", err
	}

	// Checkout keeps one launch price per person by superseding older open
	// orders, but a Razorpay window already open on one can still be paid.
	// The money is taken by then, so the period is granted; the log is what
	// lets support refund the difference.
	if payment.PromotionCode == launchOfferCode {
		if used, err := userHasUsedLaunchOfferOn(tx, userID); err != nil {
			return "", "", err
		} else if used || isSupersededLaunchOrder(payment) {
			log.Printf("[WARN] launch offer paid a second time order=%s user=%d superseded=%t",
				entity.OrderID, userID, isSupersededLaunchOrder(payment))
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	subscription, err := activateSubscriptionForPayment(tx, &payment, plan, now)
	if err != nil {
		return "", "", err
	}
	if err := tx.Model(&models.Payment{}).Where("id = ?", payment.ID).Updates(map[string]any{
		"status":              models.PaymentStatusCaptured,
		"provider_payment_id": entity.ID,
		"method":              entity.Method,
		"subscription_id":     subscription.ID,
		"captured_at":         now,
		"updated_at":          now,
	}).Error; err != nil {
		return "", "", err
	}

	// The credit service uses a savepoint inside the caller's transaction.
	// A failed grant must also roll back activation and the event claim.
	subscription.Plan = plan
	if err := grantCreditsForSubscription(billing.NewCreditService(tx), subscription, plan, now); err != nil {
		return "", "", err
	}

	return models.WebhookStatusProcessed, "activated subscription " + fmt.Sprint(subscription.ID), nil
}

// Older versions could commit the pass without committing its first grant.
// Reuse that pass and the credit ledger's period deduplication on redelivery.
func repairCapturedPaymentCredits(tx *gorm.DB, payment models.Payment) error {
	if payment.UserID == nil || payment.SubscriptionID == nil {
		return nil
	}
	var subscription models.UserSubscription
	if err := tx.Preload("Plan").First(&subscription, *payment.SubscriptionID).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	if subscription.Status != "active" || !subscription.CurrentPeriodEnd.After(now) {
		return nil
	}
	return grantCreditsForSubscription(billing.NewCreditService(tx), subscription, subscription.Plan, now)
}

func applyPaymentFailed(tx *gorm.DB, entity payments.WebhookPayment) (string, string, error) {
	if entity.OrderID == "" {
		return models.WebhookStatusIgnored, "failure event carried no order id", nil
	}
	reason := strings.TrimSpace(entity.ErrorDescription)
	if reason == "" {
		reason = strings.TrimSpace(entity.ErrorCode)
	}
	if len(reason) > 255 {
		reason = reason[:255]
	}

	now := time.Now().UTC()
	// Only a payment still waiting is failed. A capture that already succeeded
	// must not be undone by a late failure event for an earlier attempt on the
	// same order.
	result := tx.Model(&models.Payment{}).
		Where("provider = ? AND provider_order_id = ? AND status = ?",
			payments.ProviderRazorpay, entity.OrderID, models.PaymentStatusCreated).
		Updates(map[string]any{
			"status":              models.PaymentStatusFailed,
			"provider_payment_id": entity.ID,
			"failure_reason":      reason,
			"updated_at":          now,
		})
	if result.Error != nil {
		return "", "", result.Error
	}
	if result.RowsAffected == 0 {
		return models.WebhookStatusIgnored, "no open payment for order " + entity.OrderID, nil
	}
	return models.WebhookStatusProcessed, "marked payment failed: " + reason, nil
}

// applyRefund records money going back out, ends the subscription the
// refunded payment bought, and takes back the pass's unspent credits.
//
// Credits already spent are not clawed back. They were consumed against real
// provider cost, the ledger is append-only by design, and driving a balance
// negative would break every allowance check that reads it. The unspent rest
// does go: left in place, it kept a refunded pass spendable.
func applyRefund(tx *gorm.DB, entity payments.WebhookRefund) (string, string, error) {
	if entity.PaymentID == "" {
		return models.WebhookStatusIgnored, "refund event carried no payment id", nil
	}

	var payment models.Payment
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider = ? AND provider_payment_id = ?", payments.ProviderRazorpay, entity.PaymentID).
		First(&payment).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.WebhookStatusIgnored, "no local payment for refund " + entity.PaymentID, nil
	}
	if err != nil {
		return "", "", err
	}

	if entity.ID == "" {
		// Without its id a refund cannot be told apart from its own second
		// announcement, and counting it twice is the failure this guards.
		return models.WebhookStatusIgnored, "refund event carried no refund id", nil
	}

	now := time.Now().UTC()
	alreadyCounted := false
	fullyRefunded := false
	refunded := payment.AmountRefundedMinor
	err = tx.Transaction(func(tx *gorm.DB) error {
		refund := models.PaymentRefund{
			PaymentID:        payment.ID,
			Provider:         payments.ProviderRazorpay,
			ProviderRefundID: entity.ID,
			AmountMinor:      entity.AmountMinor,
			Status:           entity.Status,
		}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&refund)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			// refund.created then refund.processed: the same refund, seen
			// again. Only its status moves on; the amount is already counted.
			alreadyCounted = true
			return tx.Model(&models.PaymentRefund{}).
				Where("provider = ? AND provider_refund_id = ?", payments.ProviderRazorpay, entity.ID).
				Updates(map[string]any{"status": entity.Status, "updated_at": now}).Error
		}
		// Added in the database, not from the row read above, so two different
		// refunds landing together both count. Capped at what was paid.
		if err := tx.Model(&models.Payment{}).Where("id = ?", payment.ID).
			Updates(map[string]any{
				"amount_refunded_minor": gorm.Expr(
					"CASE WHEN amount_refunded_minor + ? > amount_minor THEN amount_minor ELSE amount_refunded_minor + ? END",
					entity.AmountMinor, entity.AmountMinor),
				"updated_at": now,
			}).Error; err != nil {
			return err
		}
		var current models.Payment
		if err := tx.Select("amount_refunded_minor", "amount_minor", "status").
			Where("id = ?", payment.ID).First(&current).Error; err != nil {
			return err
		}
		refunded = current.AmountRefundedMinor
		// A partial refund leaves the subscription running: the person still
		// paid for some of it, and deciding how much of a period a partial
		// refund buys is a support judgement, not an automatic one.
		if refunded < current.AmountMinor || current.Status == models.PaymentStatusRefunded {
			return nil
		}
		fullyRefunded = true
		if err := tx.Model(&models.Payment{}).Where("id = ?", payment.ID).
			Updates(map[string]any{
				"status":      models.PaymentStatusRefunded,
				"refunded_at": now,
				"updated_at":  now,
			}).Error; err != nil {
			return err
		}
		if payment.SubscriptionID == nil {
			return nil
		}
		if err := tx.Model(&models.UserSubscription{}).
			Where("id = ? AND status = ?", *payment.SubscriptionID, "active").
			Updates(map[string]any{
				"status":               "cancelled",
				"current_period_end":   now,
				"cancel_at_period_end": true,
				"updated_at":           now,
			}).Error; err != nil {
			return err
		}
		_, err := billing.RevokeSubscriptionCreditsTx(tx, *payment.SubscriptionID)
		return err
	})
	if err != nil {
		return "", "", err
	}

	if alreadyCounted {
		return models.WebhookStatusProcessed, "refund " + entity.ID + " already counted", nil
	}
	if fullyRefunded {
		return models.WebhookStatusProcessed, "refunded in full, subscription ended", nil
	}
	return models.WebhookStatusProcessed, fmt.Sprintf("partial refund recorded: %d of %d", refunded, payment.AmountMinor), nil
}
