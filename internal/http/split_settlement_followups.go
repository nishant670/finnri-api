package http

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Since one-on-one payments count on both sides, both people can write down
// the same money: he records "she paid me ₹500", she records "I paid him
// ₹500", and each balance moves by ₹1,000. Nothing here guesses which one to
// drop — two real ₹500 payments an hour apart are both real. The app asks
// (duplicate_check), the person answers, and the answer is theirs to undo:
// a receiver can take their own record back (DELETE) and a payer can say a
// record of "their" payment is wrong (dispute).

// settlementDuplicateWindow is how far back a matching record from the other
// side is worth asking about.
const settlementDuplicateWindow = 3 * 24 * time.Hour

// settlementDuplicateMatch is the other person's record a new one may repeat,
// told from the caller's side.
type settlementDuplicateMatch struct {
	ID             uint         `json:"id"`
	Amount         models.Money `json:"amount"`
	Date           string       `json:"date"`
	CreatedAt      time.Time    `json:"created_at"`
	RecordedByName string       `json:"recorded_by_name"`
	// they_paid_you or you_paid_them, from the caller's point of view.
	Direction string `json:"direction"`
	// pending or confirmed.
	Status string `json:"status"`
	// The match is waiting on the caller's Confirm: "Same payment" should
	// confirm it (POST /v1/split/settlements/:id/confirm) rather than save
	// nothing, or a pending claim the caller then denies would leave the
	// money recorded by nobody.
	CanConfirm bool `json:"can_confirm"`
}

// settlementAlreadyRecordedWindow is how far back the caller's own record may
// be when they deny the other side's as "already recorded".
const settlementAlreadyRecordedWindow = 30 * 24 * time.Hour

// callerHasMatchingSettlement says whether the caller wrote their own record
// of the money a settlement by the other person describes: about that person
// (the caller's own row for them linked to the author), same amount, the same
// flow seen from the caller's side, not denied or removed, and recent.
func callerHasMatchingSettlement(db *gorm.DB, callerID uint, settlement models.SplitSettlement, now time.Time) (bool, error) {
	ours := flipSettlementDirection(settlement.Direction)
	if ours == "" {
		return false, nil
	}
	var count int64
	err := db.Model(&models.SplitSettlement{}).
		Joins("JOIN split_friends ON split_friends.id = split_settlements.friend_id AND split_friends.user_id = split_settlements.user_id").
		Where("split_settlements.user_id = ? AND split_friends.linked_user_id = ?", callerID, settlement.UserID).
		Where("split_settlements.amount = ? AND split_settlements.direction = ?", settlement.Amount, ours).
		Where("split_settlements.status <> ?", models.SplitSettlementDenied).
		Where("split_settlements.emi_offset_id IS NULL"). // no money moved
		Where("split_settlements.created_at >= ?", now.Add(-settlementAlreadyRecordedWindow)).
		Count(&count).Error
	return count > 0, err
}

// findDuplicateSettlement looks for a record the other person already made of
// the same money: written by the account the caller's friend row is linked to,
// about the caller (their own row for it linked to the caller), same amount,
// the same flow seen from their side, not denied or removed, and recent.
// Matches in any group: a payment the other side wrote inside a shared group
// counts on the caller's side just the same.
func findDuplicateSettlement(db *gorm.DB, callerID, otherID uint, request models.SplitSettlement, now time.Time) (*settlementDuplicateMatch, error) {
	theirDirection := flipSettlementDirection(request.Direction)
	if theirDirection == "" {
		return nil, nil
	}
	var candidates []models.SplitSettlement
	if err := db.Model(&models.SplitSettlement{}).
		Joins("JOIN split_friends ON split_friends.id = split_settlements.friend_id AND split_friends.user_id = split_settlements.user_id").
		Where("split_settlements.user_id = ? AND split_friends.linked_user_id = ?", otherID, callerID).
		Where("split_settlements.amount = ? AND split_settlements.direction = ?", request.Amount, theirDirection).
		Where("split_settlements.status <> ?", models.SplitSettlementDenied).
		Where("split_settlements.emi_offset_id IS NULL"). // no money moved
		Where("split_settlements.created_at >= ?", now.Add(-settlementDuplicateWindow)).
		Order("split_settlements.created_at desc").
		Limit(1).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	match := candidates[0]
	var author models.User
	if err := db.First(&author, otherID).Error; err != nil {
		return nil, err
	}
	direction := "you_paid_them"
	if match.Direction == settlementDirectionUserPaidFriend {
		direction = "they_paid_you"
	}
	status := settlementStatusOrDefault(match.Status)
	return &settlementDuplicateMatch{
		ID:             match.ID,
		Amount:         match.Amount,
		Date:           match.Date,
		CreatedAt:      match.CreatedAt,
		RecordedByName: displayNameForUser(author),
		Direction:      direction,
		Status:         status,
		// Written by the other person about the caller (the query's live
		// link), so a pending one is the caller's to confirm.
		CanConfirm: status == models.SplitSettlementPending,
	}, nil
}

// loadSettlementIncludingRemoved reads a settlement whether or not its author
// has taken it back, so a second answer about a removed one is told so.
func loadSettlementIncludingRemoved(c *gin.Context) (models.SplitSettlement, bool) {
	settlementID, ok := parseUintParam(c, "id")
	if !ok {
		return models.SplitSettlement{}, false
	}
	var settlement models.SplitSettlement
	if err := database.DB.Unscoped().First(&settlement, settlementID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"})
			return models.SplitSettlement{}, false
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
		return models.SplitSettlement{}, false
	}
	return settlement, true
}

// deleteSplitSettlement takes a payment record back. Only its author may, in
// any state; anybody else gets a 404, as for a row they cannot see. The row is
// soft-deleted, so it leaves both balances and every list at once.
func (s *Server) deleteSplitSettlement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	settlement, ok := loadSettlementIncludingRemoved(c)
	if !ok {
		return
	}
	if settlement.UserID != userID || settlement.DeletedAt.Valid {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"})
		return
	}
	if settlement.EMIOffsetID != nil {
		// Half of an EMI adjustment. Its other half goes with it.
		respondEMIOffsetUndone(c, *settlement.EMIOffsetID, userID)
		return
	}
	counterparty, err := liveSettlementCounterparty(database.DB, settlement)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
		return
	}
	result := database.DB.Where("id = ? AND user_id = ?", settlement.ID, userID).Delete(&models.SplitSettlement{})
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_split_settlement"}, "failed_delete_split_settlement", result.Error)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"})
		return
	}

	actionURL := fmt.Sprintf("/split/settlements/%d", settlement.ID)
	if counterparty != nil {
		// Whatever they were asked about it has nothing left to answer.
		resolveNotifications(database.DB.
			Where("user_id = ? AND type IN ? AND action_url = ?", *counterparty,
				[]string{"split.settlement.recorded", "split.settlement.received"}, actionURL))
		var author models.User
		if err := database.DB.First(&author, userID).Error; err == nil {
			name := displayNameForUser(author)
			_ = createNotification(
				*counterparty,
				"split.settlement.removed",
				fmt.Sprintf("%s removed a payment record", name),
				fmt.Sprintf("%s removed a payment record of %s from %s. Your balance is updated.",
					name, rupeesForCopy(settlement.Amount), dateForCopy(settlement.Date, time.Now())),
				actionURL,
			)
		}
	}
	checkSplitGroupBalanceAlerts(database.DB, derefUint(settlement.GroupID))
	syncEMIPayerResolutions(database.DB, derefUint(settlement.GroupID), time.Now())
	// A payment recorded, answered or removed: the friendly reminders on both
	// sides catch up now rather than at the next tick (SPL-AUTOREMIND).
	refreshSplitRemindersForFriendRow(database.DB, settlement.FriendID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// disputeSplitSettlement is the payer saying a receiver's record of "their"
// payment is wrong. A receiver's own record (friend_paid_user) is confirmed
// the moment it is written — nobody is asked whether they accept being owed
// less — so this is the payer's only way to object. It takes the record off
// both balances (status denied, as a denial would) and tells its author.
//
// Any such record: one-on-one, in a group the payer cannot open, in a group
// they can (they were told "X recorded your payment in Flat"), and a
// friend's-EMI month marked received — EMI progress is read from the group's
// settlements and skips denied ones, so the month reopens exactly as it does
// after a denial. Only the payer it names (the live link), and only once.
func (s *Server) disputeSplitSettlement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	settlement, ok := loadSettlementIncludingRemoved(c)
	if !ok {
		return
	}
	notFound := func() { c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"}) }
	if settlement.UserID == userID {
		notFound()
		return
	}
	counterparty, err := liveSettlementCounterparty(database.DB, settlement)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
		return
	}
	if counterparty == nil || *counterparty != userID {
		notFound()
		return
	}
	// The other person's claim that *they* paid the caller names the caller
	// as the receiver, not the payer: that one is answered with Confirm /
	// Deny while it is pending.
	if settlement.Direction != settlementDirectionFriendPaidUser {
		notFound()
		return
	}
	if settlement.GroupID != nil {
		// A group that has since been deleted has nothing left to settle.
		var live int64
		if err := database.DB.Model(&models.SplitGroup{}).
			Where("id = ? AND archived = ?", *settlement.GroupID, false).Count(&live).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_group_lookup_failed"}, "split_group_lookup_failed", err)
			return
		}
		if live == 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_not_disputable"})
			return
		}
	}
	if settlement.DeletedAt.Valid {
		c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_removed"})
		return
	}
	switch settlementStatusOrDefault(settlement.Status) {
	case models.SplitSettlementDenied:
		c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_already_decided", "status": models.SplitSettlementDenied})
		return
	case models.SplitSettlementPending:
		// Still waiting on this very person: Deny is the answer to that.
		c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_pending", "status": models.SplitSettlementPending})
		return
	}

	if settlement.EMIOffsetID != nil {
		respondEMIOffsetUndone(c, *settlement.EMIOffsetID, userID)
		return
	}

	now := time.Now().UTC()
	result := database.DB.Model(&models.SplitSettlement{}).
		Where("id = ? AND status NOT IN ?", settlement.ID,
			[]string{models.SplitSettlementDenied, models.SplitSettlementPending}).
		Updates(map[string]any{"status": models.SplitSettlementDenied, "responded_at": now, "counterparty_user_id": userID})
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_settlement"}, "failed_update_split_settlement", result.Error)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_already_decided"})
		return
	}

	actionURL := fmt.Sprintf("/split/settlements/%d", settlement.ID)
	resolveNotifications(database.DB.
		Where("user_id = ? AND type = ? AND action_url = ?", userID, "split.settlement.received", actionURL))
	var payer models.User
	if err := database.DB.First(&payer, userID).Error; err == nil {
		name := displayNameForUser(payer)
		_ = createNotification(
			settlement.UserID,
			"split.settlement.disputed",
			fmt.Sprintf("%s disputes a payment", name),
			fmt.Sprintf("%s says they didn't make this %s payment. It is off both balances now. Check with %s.",
				name, rupeesForCopy(settlement.Amount), name),
			actionURL,
		)
	}
	checkSplitGroupBalanceAlerts(database.DB, derefUint(settlement.GroupID))
	syncEMIPayerResolutions(database.DB, derefUint(settlement.GroupID), time.Now())
	// A payment recorded, answered or removed: the friendly reminders on both
	// sides catch up now rather than at the next tick (SPL-AUTOREMIND).
	refreshSplitRemindersForFriendRow(database.DB, settlement.FriendID)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
