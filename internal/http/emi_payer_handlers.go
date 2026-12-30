package http

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/identity"
	"finnri/internal/models"
)

// emiPlanPayerInput is "someone else is paying this". Everything but the
// friend has a default, so the simplest request names only who.
type emiPlanPayerInput struct {
	FriendID uint `json:"friend_id"`
	// What the friend pays each month. Defaults to what the card bills.
	MonthlyAmount *models.Money `json:"monthly_amount"`
	// A one-off amount on the first month, for a processing fee.
	FirstMonthExtra *models.Money `json:"first_month_extra"`
	// The day of the month they pay by. Defaults to the instalment's day.
	PayByDay *int `json:"pay_by_day"`
	// The friend pays what the card bills each month. Left out, a saved payer
	// keeps its setting unless the monthly amount changes, which an app from
	// before the switch sends when somebody types a different one.
	FollowCard *bool `json:"follow_card"`
	// Also charge the friend the instalments the card has already billed.
	IncludeBilled bool `json:"include_billed"`
}

// putEMIPlanPayer adds a payer to a plan, or changes the terms of the one it
// has. Months the card has not billed yet follow the new terms; months already
// billed are left as they were.
func (s *Server) putEMIPlanPayer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	planID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	plan, err := loadEMIPlanWithInstallments(userID, planID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}

	var input emiPlanPayerInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}

	fields := map[string]string{}
	var friend models.SplitFriend
	if input.FriendID == 0 {
		fields["friend_id"] = "is required"
	} else {
		// A row merged away since the picker was opened is the row that
		// absorbed it, as on every other split write.
		resolved, err := resolveMergedSplitFriendID(database.DB, userID, input.FriendID)
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
			return
		}
		err = database.DB.Where("id = ? AND user_id = ? AND archived = ?", resolved, userID, false).
			First(&friend).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			fields["friend_id"] = "must belong to the current user"
		case err != nil:
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", nil)
			return
		case friend.LinkedUserID != nil && *friend.LinkedUserID == userID:
			fields["friend_id"] = "cannot be yourself"
		}
	}

	monthly := plan.MonthlyAmount
	if input.MonthlyAmount != nil {
		monthly = *input.MonthlyAmount
	}
	if !monthly.IsPositive() {
		fields["monthly_amount"] = "must be positive"
	}
	extra := models.Money(0)
	if input.FirstMonthExtra != nil {
		extra = *input.FirstMonthExtra
	}
	if extra < 0 {
		fields["first_month_extra"] = "must not be negative"
	}
	payByDay := 0
	if first, err := parseAPIDate(plan.FirstInstallment); err == nil {
		payByDay = first.Day()
	}
	if input.PayByDay != nil {
		payByDay = *input.PayByDay
	}
	if payByDay < 1 || payByDay > 31 {
		fields["pay_by_day"] = "must be between 1 and 31"
	}
	if input.FollowCard != nil && *input.FollowCard {
		monthly = plan.MonthlyAmount
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_payer", "fields": fields})
		return
	}

	var payer models.EMIPlanPayer
	created := false
	// What an accepted friend had agreed to, when this call changes it.
	var agreedBefore, agreedAfter []models.EMIPayerDue
	var monthlyBefore models.Money
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// Read again inside the transaction: the statement ticker may have
		// billed a month since the plan was loaded above, and the schedule is
		// written from which instalments are still scheduled.
		if err := tx.Where("plan_id = ?", plan.ID).Order("seq ASC").
			Find(&plan.Installments).Error; err != nil {
			return err
		}
		existing, err := loadEMIPayerForPlan(tx, plan.ID)
		if err != nil {
			return err
		}
		var kept []models.EMIPayerDue
		if existing != nil && existing.FriendID != friend.ID {
			// One payer per plan. Somebody new can take over only while the
			// last one has nothing on record; after that the months they were
			// billed and the payments they made belong to them.
			hasHistory, err := emiPayerHasHistory(tx, *existing)
			if err != nil {
				return err
			}
			if hasHistory {
				return errEMIPayerHasHistory
			}
			if err := tx.Where("payer_id = ? AND bill_on IS NOT NULL", existing.ID).
				Order("seq ASC").Find(&kept).Error; err != nil {
				return err
			}
			if err := discardEMIPayer(tx, *existing); err != nil {
				return err
			}
			existing = nil
		}

		if existing == nil {
			groupID, err := createEMIPayerGroup(tx, plan, friend.ID)
			if err != nil {
				return err
			}
			payer = models.EMIPlanPayer{
				PlanID: plan.ID, UserID: userID, FriendID: friend.ID, GroupID: groupID,
				MonthlyAmount: monthly, FirstMonthExtra: extra, PayByDay: payByDay,
				Status: models.EMIPayerPending, FollowCard: input.FollowCard != nil && *input.FollowCard,
			}
			if err := tx.Create(&payer).Error; err != nil {
				return err
			}
			// The months the card no longer bills move to the new friend; the
			// sync below puts them on this friend's terms.
			for _, due := range kept {
				moved := models.EMIPayerDue{PayerID: payer.ID, Seq: due.Seq, BillOn: due.BillOn, PayBy: due.PayBy, Amount: due.Amount}
				if err := tx.Create(&moved).Error; err != nil {
					return err
				}
			}
			created = true
		} else {
			payer = *existing
			if existing.Status == models.EMIPayerAccepted {
				monthlyBefore = existing.MonthlyAmount
				if agreedBefore, err = loadUnbilledEMIPayerDues(tx, existing.ID); err != nil {
					return err
				}
			}
			if input.FollowCard != nil {
				payer.FollowCard = *input.FollowCard
			} else if monthly != payer.MonthlyAmount {
				payer.FollowCard = false
			}
			changes := map[string]any{
				"monthly_amount": monthly, "first_month_extra": extra, "pay_by_day": payByDay,
				"follow_card": payer.FollowCard,
			}
			payer.MonthlyAmount, payer.FirstMonthExtra, payer.PayByDay = monthly, extra, payByDay

			// The group may have been deleted since; the debt needs one.
			var groups []models.SplitGroup
			if err := tx.Where("id = ? AND archived = ?", payer.GroupID, false).
				Limit(1).Find(&groups).Error; err != nil {
				return err
			}
			if len(groups) == 0 {
				groupID, err := createEMIPayerGroup(tx, plan, friend.ID)
				if err != nil {
					return err
				}
				payer.GroupID = groupID
				changes["group_id"] = groupID
			} else if _, err := createSplitGroupMembers(tx, userID, payer.GroupID, []uint{friend.ID}); err != nil {
				return err
			}

			// Putting back a payer who declined, left or was removed is asking
			// them again, not carrying on as if they had said yes.
			if !emiPayerBuildsDues(payer.Status) {
				payer.Status = models.EMIPayerPending
				payer.RequestedAt, payer.RequestRemindedAt, payer.RespondedAt = nil, nil, nil
				payer.RemindersMuted = false
				changes["status"] = models.EMIPayerPending
				changes["requested_at"] = nil
				changes["request_reminded_at"] = nil
				changes["responded_at"] = nil
				changes["reminders_muted"] = false
			}
			if err := tx.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
				Updates(changes).Error; err != nil {
				return err
			}
		}
		if err := syncEMIPayerDues(tx, plan, payer, input.IncludeBilled); err != nil {
			return err
		}
		if agreedBefore != nil {
			agreedAfter, err = loadUnbilledEMIPayerDues(tx, payer.ID)
		}
		return err
	})
	if errors.Is(err, errEMIPayerHasHistory) {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "emi_payer_has_history",
			"message": "This EMI already has months billed to someone else. Remove them first, or keep tracking it with them.",
		})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_emi_payer"}, "failed_save_emi_payer", err)
		return
	}

	// After the commit: a request that cannot be rolled back must not go out
	// for a payer that was never saved.
	if err := reachEMIPayer(database.DB, &payer, time.Now(), true); err != nil {
		log.Printf("emi payer %d: could not reach the friend: %v", payer.ID, err)
	}
	// A friend who accepted agreed to an amount and a date. When either moves
	// for a month still to come, they are told what it was and what it is now.
	if change, changed := emiTermsChange(agreedBefore, agreedAfter); changed {
		change.monthlyBefore, change.monthlyAfter = monthlyBefore, payer.MonthlyAmount
		notifyEMIPayerTermsChanged(database.DB, payer, plan, change, time.Now())
	}
	checkSplitGroupBalanceAlerts(database.DB, payer.GroupID)

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.respondWithEMIPlan(c, userID, plan.ID, status)
}

// deleteEMIPlanPayer removes the payer. Months not yet billed become the
// owner's own spending again; months already billed stay owed.
func (s *Server) deleteEMIPlanPayer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	planID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var plan models.CardEMIPlan
	if err := database.DB.Where("id = ? AND user_id = ?", planID, userID).First(&plan).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}
	payer, err := loadEMIPayerForPlan(database.DB, plan.ID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_payer_lookup_failed"}, "emi_payer_lookup_failed", err)
		return
	}
	if payer == nil || payer.Status == models.EMIPayerEnded {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_not_found"})
		return
	}

	wasAsked := emiPayerBuildsDues(payer.Status)
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		return endEMIPayer(tx, payer)
	}); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_remove_emi_payer"}, "failed_remove_emi_payer", err)
		return
	}
	if wasAsked {
		notifyEMIPayerEndedByOwner(database.DB, *payer, plan)
	}
	s.respondWithEMIPlan(c, userID, plan.ID, http.StatusOK)
}

// createEMIPayerGroup opens the two-person group one plan's debt lives in. It
// is an ordinary "other" group labelled EMI, so every build of the app can
// show it.
func createEMIPayerGroup(tx *gorm.DB, plan models.CardEMIPlan, friendID uint) (uint, error) {
	group := models.SplitGroup{
		UserID:    plan.UserID,
		Name:      emiPayerGroupName(plan),
		Kind:      "other",
		KindLabel: "EMI",
	}
	if err := tx.Create(&group).Error; err != nil {
		return 0, err
	}
	if _, err := createSplitGroupMembers(tx, plan.UserID, group.ID, []uint{friendID}); err != nil {
		return 0, err
	}
	return group.ID, nil
}

// emiPayerHasHistory says whether anything has happened between the owner and
// this payer that removing the row would lose: a month billed, a month kept for
// them after the card plan was closed, or a payment.
func emiPayerHasHistory(tx *gorm.DB, payer models.EMIPlanPayer) (bool, error) {
	history := tx.Model(&models.EMIPayerDue{}).Where("payer_id = ?", payer.ID)
	if emiPayerBuildsDues(payer.Status) {
		history = history.Where("split_bill_id IS NOT NULL OR bill_on IS NOT NULL")
	} else {
		// Kept months outlast a "not mine", and go to whoever is asked next.
		history = history.Where("split_bill_id IS NOT NULL")
	}
	var billed int64
	if err := history.
		Count(&billed).Error; err != nil {
		return false, err
	}
	if billed > 0 {
		return true, nil
	}
	var settlements int64
	if err := tx.Model(&models.SplitSettlement{}).
		Where("group_id = ?", payer.GroupID).
		Count(&settlements).Error; err != nil {
		return false, err
	}
	return settlements > 0, nil
}

// discardEMIPayer removes a payer with no history, and the empty group that
// was opened for them, so somebody else can be put on the plan.
func discardEMIPayer(tx *gorm.DB, payer models.EMIPlanPayer) error {
	var dueIDs []uint
	if err := tx.Model(&models.EMIPayerDue{}).Where("payer_id = ?", payer.ID).
		Pluck("id", &dueIDs).Error; err != nil {
		return err
	}
	if err := deleteEMIPayerDues(tx, dueIDs); err != nil {
		return err
	}
	if err := tx.Where("id = ?", payer.ID).Delete(&models.EMIPlanPayer{}).Error; err != nil {
		return err
	}
	if err := resolveNotificationsChecked(tx.
		Where("type = ? AND action_url = ?", emiNotificationRequest, emiRequestActionURL(payer.ID))); err != nil {
		return err
	}
	return tx.Model(&models.SplitGroup{}).Where("id = ? AND user_id = ?", payer.GroupID, payer.UserID).
		Update("archived", true).Error
}

// reachEMIPayer finds the friend's own account if they have one and asks them,
// once. For somebody who is not on Finnri it makes sure the group has an
// invite link the owner can send, pointed at the friend's row so that joining
// later lands on it.
//
// Called when a payer is saved and from the reminder ticker, so a friend who
// signs up weeks later still gets the request. Safe to repeat.
//
// ensureInvite is true only when the owner has just saved the payer. The
// ticker must not raise invites: an invite the owner revoked would come back
// a minute later.
func reachEMIPayer(db *gorm.DB, payer *models.EMIPlanPayer, now time.Time, ensureInvite bool) error {
	if payer.Status != models.EMIPayerPending {
		return nil
	}
	var friend models.SplitFriend
	if err := db.Where("id = ?", payer.FriendID).First(&friend).Error; err != nil {
		return err
	}

	if payer.CounterpartyUserID == nil {
		user, err := splitFriendUser(db, friend)
		if err != nil {
			return err
		}
		if user != nil && user.ID != payer.UserID {
			// Record the link, as adding somebody to any group does: it is how
			// the settlement they make later knows who has to confirm it.
			if friend.LinkedUserID == nil || *friend.LinkedUserID != user.ID {
				if err := db.Model(&models.SplitFriend{}).Where("id = ?", friend.ID).
					Update("linked_user_id", user.ID).Error; err != nil {
					return err
				}
			}
			if err := db.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
				Update("counterparty_user_id", user.ID).Error; err != nil {
				return err
			}
			counterparty := user.ID
			payer.CounterpartyUserID = &counterparty
		}
	}

	if payer.CounterpartyUserID == nil {
		if !ensureInvite {
			return nil
		}
		invite, err := shareableSplitGroupInvite(db, payer.UserID, payer.GroupID, now)
		if err != nil {
			return err
		}
		email := strings.ToLower(strings.TrimSpace(friend.Email))
		phone := strings.TrimSpace(friend.Phone)
		if email == "" && identity.NormalizePhone(phone) == "" {
			return nil
		}
		direct, err := getOrCreateSplitGroupDirectInvite(db, payer.UserID, payer.GroupID, invite.ID, email, phone, nil)
		if err != nil {
			return err
		}
		if direct.FriendID == nil || *direct.FriendID != friend.ID {
			direct.FriendID = &friend.ID
			return db.Save(&direct).Error
		}
		return nil
	}

	if payer.RequestedAt != nil {
		return nil
	}
	// Claimed with a guarded update, so the save and a ticker running at the
	// same moment cannot both send it.
	result := db.Model(&models.EMIPlanPayer{}).
		Where("id = ? AND requested_at IS NULL AND status = ?", payer.ID, models.EMIPayerPending).
		Update("requested_at", now)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return nil
	}
	payer.RequestedAt = &now
	return sendEMIPayerRequest(db, *payer, now)
}

// respondWithEMIPlan is respondWithEMIPlan with a server, for the invite link.
func (s *Server) respondWithEMIPlan(c *gin.Context, userID, planID uint, status int) {
	plan, err := loadEMIPlanWithInstallments(userID, planID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}
	response, err := s.emiPlanResponse(plan, true)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_payer_lookup_failed"}, "emi_payer_lookup_failed", err)
		return
	}
	c.JSON(status, response)
}

// emiPlanResponse is a plan with its progress and, when it has one, its payer.
func (s *Server) emiPlanResponse(plan models.CardEMIPlan, renewInvite bool) (cardEMIPlanResponse, error) {
	response := cardEMIPlanResponse{
		CardEMIPlan: plan,
		Progress:    summariseEMIPlan(plan.Installments),
	}
	payer, err := loadEMIPayerForPlan(database.DB, plan.ID)
	if err != nil || payer == nil {
		return response, err
	}
	view, err := buildEMIPayerView(database.DB, plan, *payer, s.webBaseURL(), renewInvite, time.Now())
	if err != nil {
		return response, err
	}
	response.Payer = &view
	return response, nil
}

// loadOwnedEMIPayerDue is a due the caller owns the plan of.
func loadOwnedEMIPayerDue(userID, dueID uint) (models.EMIPayerDue, models.EMIPlanPayer, bool) {
	var due models.EMIPayerDue
	if err := database.DB.First(&due, dueID).Error; err != nil {
		return due, models.EMIPlanPayer{}, false
	}
	var payer models.EMIPlanPayer
	if err := database.DB.Where("id = ? AND user_id = ?", due.PayerID, userID).First(&payer).Error; err != nil {
		return due, payer, false
	}
	return due, payer, true
}

// emiDuePaymentInput is how a month was paid. All of it is optional: the
// amount defaults to what is still open on the month, the date to today.
type emiDuePaymentInput struct {
	Amount      *models.Money `json:"amount"`
	PaymentMode string        `json:"payment_mode"`
	Date        string        `json:"date"`
	Notes       string        `json:"notes"`
}

// emiDuePayment is a payment against one month, read and checked.
type emiDuePayment struct {
	// Nil means "whatever is still open on the month".
	amount *models.Money
	mode   string
	date   string
	notes  string
	// The request's Idempotency-Key, when the app sent one.
	key string
}

// readEMIDuePayment reads and validates the body. It answers the request
// itself when the payment cannot stand.
func readEMIDuePayment(c *gin.Context, due models.EMIPayerDue, plan models.CardEMIPlan) (emiDuePayment, bool) {
	var input emiDuePaymentInput
	// An empty body is the common case: "the whole month, today".
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return emiDuePayment{}, false
		}
	}

	fields := map[string]string{}
	if input.Amount != nil && !input.Amount.IsPositive() {
		fields["amount"] = "must be positive"
	}
	mode, modeOK := normalizeSettlementPaymentMode(input.PaymentMode)
	if !modeOK {
		fields["payment_mode"] = "must be cash, upi, bank_transfer, card, wallet or other"
	}
	date := strings.TrimSpace(input.Date)
	if date == "" {
		date = indiaToday(time.Now())
	} else if _, err := time.Parse(apiDateLayout, date); err != nil {
		fields["date"] = "must use YYYY-MM-DD"
	}
	key, keyFields := parseIdempotencyKey(c.GetHeader("Idempotency-Key"))
	for field, message := range keyFields {
		fields[field] = message
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_payment", "fields": fields})
		return emiDuePayment{}, false
	}
	notes := strings.TrimSpace(input.Notes)
	if notes == "" {
		notes = fmt.Sprintf("%s · %s", emiDueLabelFor(due, plan.TenureMonths), strings.TrimSpace(plan.Title))
	}
	return emiDuePayment{amount: input.Amount, mode: mode, date: date, notes: notes, key: key}, true
}

// errEMIPaymentKeyReused is one Idempotency-Key sent for two different plans.
var errEMIPaymentKeyReused = errors.New("idempotency_key_reused")

// recordEMISettlement writes the payment as an ordinary settlement in the
// plan's group, from whichever side is recording it. When the friend says they
// paid, the owner is asked to confirm — the same prompt, the same Confirm /
// Deny, as any settle-up; when the owner says they received it, the friend is
// only told. Either way only when they have an account and are part of the
// arrangement: a friend who
// declined, has not answered, left or was removed is not asked to vouch for a
// payment on an EMI they never agreed to, so the owner's word stands alone.
//
// "Is this month still open" and the insert are one transaction, and the
// transaction starts by writing to the payer row. That write is the lock: two
// taps arriving together queue behind it, and the second finds the month
// covered and is refused instead of quietly paying the month after.
//
// A part payment leaves the month open, so that check cannot tell a retry
// from a second payment. The request's Idempotency-Key can: a send repeated
// because its answer was lost finds the settlement the first one wrote, and
// gets it back (replayed) instead of writing another.
func recordEMISettlement(recorderID, friendID uint, payer models.EMIPlanPayer, due models.EMIPayerDue, direction string, payment emiDuePayment) (models.SplitSettlement, bool, error) {
	groupID := payer.GroupID
	settlement := models.SplitSettlement{
		UserID: recorderID, FriendID: friendID, GroupID: &groupID,
		Direction: direction, Date: payment.date, Notes: payment.notes, PaymentMode: payment.mode,
		Status: models.SplitSettlementConfirmed,
	}
	if payment.key != "" {
		key := payment.key
		settlement.IdempotencyKey = &key
	}
	replayed := false
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
			Update("updated_at", time.Now()).Error; err != nil {
			return err
		}
		if payment.key != "" {
			earlier, found, err := findSplitSettlementByKey(tx, recorderID, payment.key)
			if err != nil {
				return err
			}
			if found {
				if earlier.DeletedAt.Valid {
					// Its author has since removed that payment.
					return errMoneyKeyDeleted
				}
				if earlier.GroupID == nil || *earlier.GroupID != groupID {
					return errEMIPaymentKeyReused
				}
				settlement, replayed = earlier, true
				return nil
			}
		}
		var dues []models.EMIPayerDue
		if err := tx.Where("payer_id = ?", payer.ID).Find(&dues).Error; err != nil {
			return err
		}
		progress, err := loadEMIPayerProgress(tx, payer, dues)
		if err != nil {
			return err
		}
		open := due.Amount - progress[due.ID].Paid - progress[due.ID].Pending
		if open <= 0 {
			return errEMIDueSettled
		}
		settlement.Amount = open
		if payment.amount != nil {
			settlement.Amount = *payment.amount
		}

		// Read under the lock: the friend may have answered since the caller
		// loaded the payer.
		var current models.EMIPlanPayer
		if err := tx.Select("status").First(&current, payer.ID).Error; err != nil {
			return err
		}
		// A friend who was removed after accepting can still say they paid what
		// they already owe. That too is for the owner to confirm: their own
		// word alone never closes a month.
		if current.Status == models.EMIPayerAccepted ||
			(current.Status == models.EMIPayerEnded && recorderID != payer.UserID) {
			counterpartyID, err := splitSettlementCounterparty(tx, recorderID, friendID)
			if err != nil {
				return err
			}
			settlement.CounterpartyUserID = counterpartyID
			// The same rule as any settle-up: the owner marking a month
			// received is told to the friend, not asked of them.
			settlement.Status = settlementStatusAtCreation(counterpartyID, direction)
		}
		return tx.Create(&settlement).Error
	})
	if err != nil && payment.key != "" && !errors.Is(err, errEMIDueSettled) && !errors.Is(err, errEMIPaymentKeyReused) &&
		!errors.Is(err, errMoneyKeyDeleted) {
		// Two sends of one key at once, for different plans' locks: the unique
		// index on (user, key) let one in, and this is the other.
		if earlier, found, lookupErr := findSplitSettlementByKey(database.DB, recorderID, payment.key); lookupErr == nil && found {
			if earlier.DeletedAt.Valid {
				return settlement, false, errMoneyKeyDeleted
			}
			if earlier.GroupID == nil || *earlier.GroupID != groupID {
				return settlement, false, errEMIPaymentKeyReused
			}
			return earlier, true, nil
		}
	}
	if err != nil {
		return settlement, false, err
	}
	if replayed {
		return settlement, true, nil
	}
	if settlement.CounterpartyUserID != nil {
		var recorder models.User
		if err := database.DB.First(&recorder, recorderID).Error; err == nil {
			notifySettlementRecorded(database.DB, settlement, recorder)
		}
	}
	checkSplitGroupBalanceAlerts(database.DB, groupID)
	// A month that is now covered stops asking.
	syncEMIPayerResolutions(database.DB, groupID, time.Now())
	return settlement, false, nil
}

// findSplitSettlementByKey is the settlement this caller's Idempotency-Key
// already wrote, if it wrote one — including one its author has since taken
// back (DeletedAt set): the key is still spent, and the unique index on
// (user_id, idempotency_key) still holds it.
func findSplitSettlementByKey(db *gorm.DB, recorderID uint, key string) (models.SplitSettlement, bool, error) {
	var earlier []models.SplitSettlement
	if err := db.Unscoped().Where("user_id = ? AND idempotency_key = ?", recorderID, key).
		Limit(1).Find(&earlier).Error; err != nil {
		return models.SplitSettlement{}, false, err
	}
	if len(earlier) == 0 {
		return models.SplitSettlement{}, false, nil
	}
	return earlier[0], true, nil
}

// respondEMISettlementError answers a failed "paid" or "received".
func respondEMISettlementError(c *gin.Context, err error) {
	if respondMoneyKeyError(c, err) {
		return
	}
	switch {
	case errors.Is(err, errEMIDueSettled):
		c.JSON(http.StatusConflict, gin.H{"error": errEMIDueSettled.Error()})
	case errors.Is(err, errEMIPaymentKeyReused):
		c.JSON(http.StatusConflict, gin.H{
			"error":   errEMIPaymentKeyReused.Error(),
			"message": "This Idempotency-Key was already used for a different payment.",
		})
	default:
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_split_settlement"}, "failed_create_split_settlement", nil)
	}
}

// moneyWriteStatus is 201 for a payment just written and 200, marked as a
// replay, for one an earlier send of the same Idempotency-Key wrote.
func moneyWriteStatus(c *gin.Context, replayed bool) int {
	if replayed {
		c.Header("Idempotency-Replayed", "true")
		return http.StatusOK
	}
	return http.StatusCreated
}

// markEMIPayerDueReceived is the owner saying the friend paid a month.
func (s *Server) markEMIPayerDueReceived(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	dueID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	due, payer, ok := loadOwnedEMIPayerDue(userID, dueID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_due_not_found"})
		return
	}
	plan, err := loadEMIPlanWithInstallments(userID, payer.PlanID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}
	payment, ok := readEMIDuePayment(c, due, plan)
	if !ok {
		return
	}
	settlement, replayed, err := recordEMISettlement(userID, payer.FriendID, payer, due, settlementDirectionFriendPaidUser, payment)
	if err != nil {
		respondEMISettlementError(c, err)
		return
	}
	response, err := s.emiPlanResponse(plan, true)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_payer_lookup_failed"}, "emi_payer_lookup_failed", err)
		return
	}
	c.JSON(moneyWriteStatus(c, replayed), gin.H{"settlement": settlement, "plan": response})
}

// markEMIPayerDueNudged records that the owner sent their own nudge, so Finnri
// stops suggesting one for this month.
func (s *Server) markEMIPayerDueNudged(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	dueID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	due, payer, ok := loadOwnedEMIPayerDue(userID, dueID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_due_not_found"})
		return
	}
	if err := database.DB.Model(&models.EMIPayerDue{}).Where("id = ?", due.ID).
		Update("nudged_at", time.Now()).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_emi_payer_due"}, "failed_update_emi_payer_due", err)
		return
	}
	// The suggestion has been acted on.
	resolveEMIDueNotifications(database.DB, []uint{due.ID}, []string{models.EMIReminderNudgeSuggested})
	s.respondWithEMIPlan(c, userID, payer.PlanID, http.StatusOK)
}

// loadEMIRequestForPayer is an arrangement the caller is the payer of. A
// request that is somebody else's is not theirs to know about: 404.
func loadEMIRequestForPayer(c *gin.Context) (models.EMIPlanPayer, uint, bool) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return models.EMIPlanPayer{}, userID, false
	}
	var payer models.EMIPlanPayer
	if err := database.DB.Where("id = ? AND counterparty_user_id = ?", id, userID).
		First(&payer).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_request_not_found"})
		return payer, userID, false
	}
	return payer, userID, true
}

func respondWithEMIRequest(c *gin.Context, payerID, viewerID uint, status int) {
	var payer models.EMIPlanPayer
	if err := database.DB.First(&payer, payerID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_request_not_found"})
		return
	}
	view, err := buildEMIRequestView(database.DB, payer, viewerID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_request_lookup_failed"}, "emi_request_lookup_failed", err)
		return
	}
	c.JSON(status, view)
}

// listEMIRequests is the EMIs the caller pays somebody back for: the ones
// waiting on their answer, and the ones they have accepted.
//
// With ?include=owed it also has the ones that stopped or ended while money
// was still owed on them. That is asked for rather than always sent because
// apps before 1.11 send a settle-up to any EMI on this list, and have no way
// to pay one that ended. Only for somebody who had said yes (RespondedAt): an
// EMI they never agreed to is not theirs to be shown as owing.
func (s *Server) listEMIRequests(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	live := []string{models.EMIPayerPending, models.EMIPayerAccepted}
	query := database.DB.Where("counterparty_user_id = ?", userID)
	if c.Query("include") == "owed" {
		query = query.Where("status IN ? OR (status IN ? AND responded_at IS NOT NULL AND group_id IN (?))", live,
			[]string{models.EMIPayerStopped, models.EMIPayerEnded}, emiGroupsJoinedBy(userID))
	} else {
		query = query.Where("status IN ?", live)
	}
	var payers []models.EMIPlanPayer
	if err := query.
		Order("created_at DESC").
		Find(&payers).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_requests"}, "failed_list_emi_requests", err)
		return
	}
	now := time.Now()
	requests := make([]emiRequestView, 0, len(payers))
	for _, payer := range payers {
		view, err := buildEMIRequestView(database.DB, payer, userID, now)
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_requests"}, "failed_list_emi_requests", err)
			return
		}
		if !emiPayerBuildsDues(payer.Status) && view.OwedAmount+view.PendingAmount <= 0 {
			continue // Over, and settled.
		}
		requests = append(requests, view)
	}
	c.JSON(http.StatusOK, gin.H{"requests": requests})
}

// emiGroupsJoinedBy is the groups somebody has ever been a member of, which
// accepting an EMI makes them. RespondedAt alone does not say they accepted:
// before 1.11 it was left on a "not mine" the owner then removed.
func emiGroupsJoinedBy(userID uint) *gorm.DB {
	return database.DB.Model(&models.SplitGroupUserMember{}).Select("group_id").Where("user_id = ?", userID)
}

// getEMIRequest is one of them. Opening it is half of what "seen" means, so
// it stamps the time.
func (s *Server) getEMIRequest(c *gin.Context) {
	payer, userID, ok := loadEMIRequestForPayer(c)
	if !ok {
		return
	}
	if err := database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
		Update("last_viewed_at", time.Now()).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_request_lookup_failed"}, "emi_request_lookup_failed", err)
		return
	}
	respondWithEMIRequest(c, payer.ID, userID, http.StatusOK)
}

// acceptEMIRequest is the friend agreeing. From here reminders run, and they
// are in the plan's group: they can see what they owe and settle it.
func (s *Server) acceptEMIRequest(c *gin.Context) {
	payer, userID, ok := loadEMIRequestForPayer(c)
	if !ok {
		return
	}
	if payer.Status != models.EMIPayerPending {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_already_answered", "status": payer.Status})
		return
	}

	now := time.Now()
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		// Status-guarded, so two taps cannot both answer.
		result := tx.Model(&models.EMIPlanPayer{}).
			Where("id = ? AND status = ?", payer.ID, models.EMIPayerPending).
			Updates(map[string]any{"status": models.EMIPayerAccepted, "responded_at": now, "last_viewed_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errEMIRequestAnswered
		}
		return joinEMIPayerGroup(tx, payer, userID)
	})
	if errors.Is(err, errEMIRequestAnswered) {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_already_answered"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_accept_emi_request"}, "failed_accept_emi_request", err)
		return
	}
	resolveNotifications(database.DB.
		Where("user_id = ? AND type = ? AND action_url = ?", userID, emiNotificationRequest, emiRequestActionURL(payer.ID)))
	notifyEMIPayerAnswered(database.DB, payer, true)
	respondWithEMIRequest(c, payer.ID, userID, http.StatusOK)
}

var errEMIRequestAnswered = errors.New("emi_request_already_answered")

// joinEMIPayerGroup puts the payer in the plan's group as a member, with a row
// of their own for the owner. It is what accepting a group invite does, minus
// the invite: the EMI request was the invitation.
func joinEMIPayerGroup(tx *gorm.DB, payer models.EMIPlanPayer, payerUserID uint) error {
	var members []models.SplitGroupUserMember
	if err := tx.Where("group_id = ? AND user_id = ?", payer.GroupID, payerUserID).
		Limit(1).Find(&members).Error; err != nil {
		return err
	}
	if len(members) == 0 {
		member := models.SplitGroupUserMember{
			GroupID: payer.GroupID, UserID: payerUserID, Role: "member", Status: "active",
		}
		if err := tx.Create(&member).Error; err != nil {
			return err
		}
	} else if members[0].Status != "active" {
		if err := tx.Model(&models.SplitGroupUserMember{}).Where("id = ?", members[0].ID).
			Updates(map[string]any{"status": "active", "role": "member"}).Error; err != nil {
			return err
		}
	}
	// A group invite raised for the same person has done its job.
	if err := tx.Model(&models.SplitGroupDirectInvite{}).
		Where("group_id = ? AND status = ?", payer.GroupID, "pending").
		Where("invited_user_id = ? OR friend_id = ?", payerUserID, payer.FriendID).
		Update("status", "accepted").Error; err != nil {
		return err
	}
	return syncSplitGroupMemberLinks(tx, payer.GroupID)
}

// declineEMIRequest is "not mine". Nothing is sent to the friend again; the
// owner is told and keeps their own record.
func (s *Server) declineEMIRequest(c *gin.Context) {
	payer, userID, ok := loadEMIRequestForPayer(c)
	if !ok {
		return
	}
	if payer.Status != models.EMIPayerPending {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_already_answered", "status": payer.Status})
		return
	}
	declined := false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		changed, err := closeEMIPayer(tx, payer, models.EMIPayerDeclined)
		declined = changed
		return err
	}); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_decline_emi_request"}, "failed_decline_emi_request", err)
		return
	}
	if !declined {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_already_answered"})
		return
	}
	payer.Status = models.EMIPayerDeclined
	notifyEMIPayerAnswered(database.DB, payer, false)
	respondWithEMIRequest(c, payer.ID, userID, http.StatusOK)
}

type emiRequestMuteInput struct {
	// Absent means "stop reminders", which is what the button says.
	Muted *bool `json:"muted"`
}

// muteEMIRequest is the friend's own switch: no more reminders for this plan.
// The owner is told, because from then on chasing is theirs to do.
func (s *Server) muteEMIRequest(c *gin.Context) {
	payer, userID, ok := loadEMIRequestForPayer(c)
	if !ok {
		return
	}
	if payer.Status != models.EMIPayerAccepted {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_not_accepted", "status": payer.Status})
		return
	}
	var input emiRequestMuteInput
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&input); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
	}
	muted := input.Muted == nil || *input.Muted
	if muted != payer.RemindersMuted {
		if err := database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
			Update("reminders_muted", muted).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_emi_request"}, "failed_update_emi_request", err)
			return
		}
		if muted {
			notifyEMIPayerStopped(database.DB, payer, emiStoppedMuted)
		}
	}
	respondWithEMIRequest(c, payer.ID, userID, http.StatusOK)
}

// markEMIPayerDuePaid is the friend saying they paid a month. The owner gets
// the settlement's Confirm / Deny.
func (s *Server) markEMIPayerDuePaid(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	dueID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var due models.EMIPayerDue
	if err := database.DB.First(&due, dueID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_due_not_found"})
		return
	}
	var payer models.EMIPlanPayer
	if err := database.DB.Where("id = ? AND counterparty_user_id = ?", due.PayerID, userID).
		First(&payer).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_due_not_found"})
		return
	}
	// Removed by the owner after saying yes, they are still in the group and may
	// still owe months already billed. Somebody who left the group is not.
	removedOwing := false
	if payer.Status == models.EMIPayerEnded && payer.RespondedAt != nil {
		var joined int64
		if err := emiGroupsJoinedBy(userID).Where("group_id = ?", payer.GroupID).Count(&joined).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "emi_request_lookup_failed"}, "emi_request_lookup_failed", err)
			return
		}
		removedOwing = joined > 0
	}
	if payer.Status != models.EMIPayerAccepted && !removedOwing {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_not_accepted", "status": payer.Status})
		return
	}
	ownerFriendID, err := emiPayerOwnerFriendID(database.DB, payer, userID)
	if err != nil || ownerFriendID == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_request_not_accepted"})
		return
	}
	var plan models.CardEMIPlan
	if err := database.DB.First(&plan, payer.PlanID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi_payer_due_not_found"})
		return
	}
	payment, ok := readEMIDuePayment(c, due, plan)
	if !ok {
		return
	}
	settlement, replayed, err := recordEMISettlement(userID, ownerFriendID, payer, due, settlementDirectionUserPaidFriend, payment)
	if err != nil {
		respondEMISettlementError(c, err)
		return
	}
	// Paying is reading.
	_ = database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
		Update("last_viewed_at", time.Now()).Error
	view, err := buildEMIRequestView(database.DB, payer, userID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_request_lookup_failed"}, "emi_request_lookup_failed", err)
		return
	}
	c.JSON(moneyWriteStatus(c, replayed), gin.H{"settlement": settlement, "request": view})
}
