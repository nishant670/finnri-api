package http

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// A settlement is one person's word about money that moved outside Finnri, and
// it rewrites both sides of a shared ledger. Until this file existed that word
// was final: the friend it named was never asked, never told, and the only
// record was a line in an activity feed among everything else that had ever
// happened. This is the other half — who has to agree, how they say yes or no,
// and what each of them hears back.

// settlementStatusOrDefault reads a status column written before the column
// existed. Rows created under the old rule have been counting in both balances
// since the day they were made, so silence means agreed, not unanswered.
func settlementStatusOrDefault(status string) string {
	switch strings.TrimSpace(status) {
	case models.SplitSettlementPending:
		return models.SplitSettlementPending
	case models.SplitSettlementDenied:
		return models.SplitSettlementDenied
	default:
		return models.SplitSettlementConfirmed
	}
}

// splitSettlementCounterparty is the Finnri account on the other side of a
// payment, when there is one.
//
// Nil has a precise meaning here and is not a failure: a friend row with no
// linked account stands for somebody who is not on Finnri, and a settlement
// naming them has nobody to confirm it. Asking for a confirmation that can
// never arrive would leave the row pending forever, so those are born agreed.
func splitSettlementCounterparty(db *gorm.DB, userID, friendID uint) (*uint, error) {
	var friend models.SplitFriend
	if err := db.Select("id", "user_id", "linked_user_id").
		Where("id = ? AND user_id = ?", friendID, userID).
		First(&friend).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	if friend.LinkedUserID == nil || *friend.LinkedUserID == 0 || *friend.LinkedUserID == userID {
		return nil, nil
	}
	linked := *friend.LinkedUserID
	return &linked, nil
}

// settlementStatusAtCreation decides whether a new settlement waits for the
// other side.
//
// Only a claim that costs the other side something needs their word. "I paid
// you" lowers what the recorder owes, so the person said to have been paid is
// asked. "You paid me" is the receiver writing down money they got: it only
// lowers what the other side owes, and nobody needs to be asked whether they
// accept being owed less. Asking anyway sent the payer a "Did it reach you?"
// about money they had sent (production, 11 Dec 2026).
func settlementStatusAtCreation(counterpartyID *uint, direction string) string {
	if counterpartyID == nil || direction == settlementDirectionFriendPaidUser {
		return models.SplitSettlementConfirmed
	}
	return models.SplitSettlementPending
}

// settlementCounterpartySentence states the payment from the point of view of
// the person being asked about it, which is the opposite of the one it was
// written in. `friend_paid_user` means the recorder says *you* paid them.
//
// It names how the money moved when that is known: "says they paid you ₹500
// by UPI" is something the reader can check against their UPI app, where a
// bare amount leaves them guessing which transfer is meant.
func settlementCounterpartySentence(direction string, amount models.Money, recorder, paymentMode string) string {
	how := ""
	if phrase := settlementPaymentModes[paymentMode]; phrase != "" {
		how = " " + phrase
	}
	switch direction {
	case settlementDirectionFriendPaidUser:
		return fmt.Sprintf("%s says you paid them %s%s.", recorder, rupeesForCopy(amount), how)
	case settlementDirectionUserPaidFriend:
		return fmt.Sprintf("%s says they paid you %s%s.", recorder, rupeesForCopy(amount), how)
	default:
		return fmt.Sprintf("%s recorded a settlement of %s%s.", recorder, rupeesForCopy(amount), how)
	}
}

// settlementGroupName is only ever used to decorate a message, so a group that
// cannot be read degrades to no name rather than to an error.
func settlementGroupName(db *gorm.DB, groupID *uint) string {
	if groupID == nil {
		return ""
	}
	var group models.SplitGroup
	if err := db.Select("id", "name").First(&group, *groupID).Error; err != nil {
		return ""
	}
	return group.Name
}

// settlementGroupNameFor is settlementGroupName for one reader: empty unless
// they can open the group. Somebody added to a group they never joined (or
// left) is told about their own payment, not about the group's name.
func settlementGroupNameFor(db *gorm.DB, groupID *uint, readerID uint) string {
	if groupID == nil {
		return ""
	}
	accessible, err := accessibleActiveSplitGroupIDs(db, readerID)
	if err != nil {
		return ""
	}
	for _, id := range accessible {
		if id == *groupID {
			return settlementGroupName(db, groupID)
		}
	}
	return ""
}

// notifySettlementRecorded tells the other side that a payment has been
// recorded against them, and that it is theirs to accept.
func notifySettlementRecorded(db *gorm.DB, settlement models.SplitSettlement, recorder models.User) {
	if settlement.CounterpartyUserID == nil {
		return
	}
	name := displayNameForUser(recorder)
	groupName := settlementGroupNameFor(db, settlement.GroupID, *settlement.CounterpartyUserID)
	sentence := settlementCounterpartySentence(settlement.Direction, settlement.Amount, name, settlement.PaymentMode)
	actionURL := fmt.Sprintf("/split/settlements/%d", settlement.ID)
	if settlementStatusOrDefault(settlement.Status) != models.SplitSettlementPending {
		// Nothing to answer: the recorder wrote down money they received. Told,
		// not asked, so the payer's balance does not move without a word.
		title := fmt.Sprintf("%s recorded your payment", name)
		if groupName != "" {
			title = fmt.Sprintf("%s recorded your payment in %s", name, groupName)
		}
		_ = createNotification(
			*settlement.CounterpartyUserID,
			"split.settlement.received",
			title,
			sentence+" Your balance is updated.",
			actionURL,
		)
		return
	}
	title := fmt.Sprintf("%s recorded a settlement", name)
	if groupName != "" {
		title = fmt.Sprintf("%s settled up in %s", name, groupName)
	}
	_ = createNotification(
		*settlement.CounterpartyUserID,
		"split.settlement.recorded",
		title,
		sentence+" Confirm it if that is right, or deny it if it is not.",
		actionURL,
	)
}

// notifySettlementDecision closes the loop back to whoever recorded the
// payment. A denial that only changed a row would leave them looking at a
// balance that moved for no reason they can see.
//
// reason is the denier's why, when they gave one (settlementDenyReasons).
func notifySettlementDecision(db *gorm.DB, settlement models.SplitSettlement, responder models.User, confirmed bool, reason string) {
	name := displayNameForUser(responder)
	suffix := ""
	if groupName := settlementGroupNameFor(db, settlement.GroupID, settlement.UserID); groupName != "" {
		suffix = fmt.Sprintf(" in %s", groupName)
	}
	if !confirmed && reason == settlementDenyAlreadyRecorded {
		// Not "it didn't reach me": the money arrived, and the receiver had
		// written it down first. Same kind, so every build shows it.
		_ = createNotification(
			settlement.UserID,
			"split.settlement.denied",
			fmt.Sprintf("%s had already recorded this payment", name),
			fmt.Sprintf("%s had already written down the %s you recorded%s, so it counts once, from their record. Nothing else changes.", name, rupeesForCopy(settlement.Amount), suffix),
			fmt.Sprintf("/split/settlements/%d", settlement.ID),
		)
		return
	}
	if confirmed {
		_ = createNotification(
			settlement.UserID,
			"split.settlement.confirmed",
			fmt.Sprintf("%s confirmed your settlement", name),
			fmt.Sprintf("The %s settlement you recorded%s is confirmed. The balance is settled.", rupeesForCopy(settlement.Amount), suffix),
			fmt.Sprintf("/split/settlements/%d", settlement.ID),
		)
		return
	}
	_ = createNotification(
		settlement.UserID,
		"split.settlement.denied",
		fmt.Sprintf("%s denied your settlement", name),
		fmt.Sprintf("The %s settlement you recorded%s was denied, so the balance is back to what it was. Check with %s.", rupeesForCopy(settlement.Amount), suffix, name),
		fmt.Sprintf("/split/settlements/%d", settlement.ID),
	)
}

// listPendingSplitSettlements answers "what am I being asked to agree to?".
//
// Deliberately its own endpoint rather than a filter on the settlements list:
// that list is scoped to rows the caller *wrote*, and every row here was
// written by somebody else about the caller.
func (s *Server) listPendingSplitSettlements(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	// Addressed by the live link, the rule every fold and decision uses: the
	// author's own friend row for the payment is linked to the caller now.
	var settlements []models.SplitSettlement
	if err := database.DB.Model(&models.SplitSettlement{}).
		Joins("JOIN split_friends ON split_friends.id = split_settlements.friend_id AND split_friends.user_id = split_settlements.user_id").
		Where("split_friends.linked_user_id = ? AND split_settlements.user_id <> ?", userID, userID).
		Where("split_settlements.status = ?", models.SplitSettlementPending).
		Order("split_settlements.created_at desc").
		Find(&settlements).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_pending_split_settlements"}, "failed_list_pending_split_settlements", err)
		return
	}
	decorateSettlementsForCounterparty(database.DB, settlements, userID)
	c.JSON(http.StatusOK, gin.H{"settlements": settlements})
}

// decorateSettlementsForCounterparty fills the response-only names a decision
// prompt has to say out loud. Without them the app can only offer "a
// settlement" — an amount with no author and no group behind it.
//
// A settlement in a group the viewer cannot open (invited and never joined,
// or left) is told as one-on-one: no group id, no group name.
func decorateSettlementsForCounterparty(db *gorm.DB, settlements []models.SplitSettlement, viewerID uint) {
	if len(settlements) == 0 {
		return
	}
	accessible := map[uint]bool{}
	if ids, err := accessibleActiveSplitGroupIDs(db, viewerID); err == nil {
		for _, id := range ids {
			accessible[id] = true
		}
	}
	for i := range settlements {
		if settlements[i].GroupID != nil && !accessible[*settlements[i].GroupID] {
			settlements[i].GroupID = nil
		}
	}
	userIDs := map[uint]struct{}{}
	groupIDs := map[uint]struct{}{}
	for _, settlement := range settlements {
		userIDs[settlement.UserID] = struct{}{}
		if settlement.GroupID != nil {
			groupIDs[*settlement.GroupID] = struct{}{}
		}
	}
	names := map[uint]string{}
	if len(userIDs) > 0 {
		ids := make([]uint, 0, len(userIDs))
		for id := range userIDs {
			ids = append(ids, id)
		}
		var users []models.User
		if err := db.Where("id IN ?", ids).Find(&users).Error; err == nil {
			for _, user := range users {
				names[user.ID] = displayNameForUser(user)
			}
		}
	}
	groupNames := map[uint]string{}
	if len(groupIDs) > 0 {
		ids := make([]uint, 0, len(groupIDs))
		for id := range groupIDs {
			ids = append(ids, id)
		}
		var groups []models.SplitGroup
		if err := db.Select("id", "name").Where("id IN ?", ids).Find(&groups).Error; err == nil {
			for _, group := range groups {
				groupNames[group.ID] = group.Name
			}
		}
	}
	for i := range settlements {
		settlements[i].Status = settlementStatusOrDefault(settlements[i].Status)
		settlements[i].RecordedByName = names[settlements[i].UserID]
		if settlements[i].GroupID != nil {
			settlements[i].GroupName = groupNames[*settlements[i].GroupID]
		}
	}
}

func (s *Server) confirmSplitSettlement(c *gin.Context) {
	s.decideSplitSettlement(c, true, "")
}

// Why a payment is denied, when the app says. Optional: older builds send no
// body, and a bare denial still means "it didn't reach me".
const settlementDenyAlreadyRecorded = "already_recorded"

var settlementDenyReasons = map[string]bool{settlementDenyAlreadyRecorded: true}

type settlementDenyInput struct {
	Reason string `json:"reason"`
}

func (s *Server) denySplitSettlement(c *gin.Context) {
	var input settlementDenyInput
	if c.Request.ContentLength != 0 && c.Request.Body != nil {
		if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
	}
	reason := strings.TrimSpace(input.Reason)
	if reason != "" && !settlementDenyReasons[reason] {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "invalid_settlement_decision",
			"fields": gin.H{"reason": "must be already_recorded or left out"},
		})
		return
	}
	s.decideSplitSettlement(c, false, reason)
}

// liveSettlementCounterparty is who a settlement is about *now*: the Finnri
// account its author's own friend row for it is linked to. The same rule the
// folds use, so whoever's balance a payment moves is the one person who can
// answer it. counterparty_user_id is only a record of who was asked when it
// was written; a row from before the two were linked has none, and that must
// not leave it answerable by nobody — or by anybody.
func liveSettlementCounterparty(db *gorm.DB, settlement models.SplitSettlement) (*uint, error) {
	return splitSettlementCounterparty(db, settlement.UserID, settlement.FriendID)
}

// decideSplitSettlement is the one place a pending settlement stops being
// pending.
//
// Only the named counterparty may answer, and only once: the row is moved with
// a status-guarded update rather than a read-then-save, so two taps arriving
// together cannot both win and send contradictory notifications back.
func (s *Server) decideSplitSettlement(c *gin.Context, confirmed bool, reason string) {
	userID := c.MustGet("userID").(uint)
	settlementID, ok := parseUintParam(c, "id")
	if !ok {
		return
	}

	var settlement models.SplitSettlement
	if err := database.DB.First(&settlement, settlementID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
		return
	}
	// A settlement the caller is not the counterparty of is not theirs to know
	// about, so this is a 404 rather than a 403.
	counterparty, err := liveSettlementCounterparty(database.DB, settlement)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
		return
	}
	if counterparty == nil || *counterparty != userID {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_settlement_not_found"})
		return
	}
	if settlementStatusOrDefault(settlement.Status) != models.SplitSettlementPending {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "split_settlement_already_decided",
			"status": settlementStatusOrDefault(settlement.Status),
		})
		return
	}

	if reason == settlementDenyAlreadyRecorded {
		// "I had already recorded this" is only true if the caller had: denying
		// on it otherwise leaves a real payment counted by nobody.
		matched, err := callerHasMatchingSettlement(database.DB, userID, settlement, time.Now())
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "split_settlement_lookup_failed"}, "split_settlement_lookup_failed", err)
			return
		}
		if !matched {
			c.JSON(http.StatusConflict, gin.H{"error": "no_matching_record"})
			return
		}
	}

	status := models.SplitSettlementDenied
	if confirmed {
		status = models.SplitSettlementConfirmed
	}
	now := time.Now().UTC()
	result := database.DB.Model(&models.SplitSettlement{}).
		Where("id = ? AND status = ?", settlement.ID, models.SplitSettlementPending).
		Updates(map[string]any{"status": status, "responded_at": now, "counterparty_user_id": userID})
	if result.Error != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_split_settlement"}, "failed_update_split_settlement", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "split_settlement_already_decided"})
		return
	}
	settlement.Status = status
	settlement.RespondedAt = &now
	settlement.CounterpartyUserID = &userID

	// The prompt that sent the user here has been answered. Leaving it unread
	// is how a decided settlement kept its dot on the bell.
	// Answered, so the prompt is done as well as read (P49).
	resolveNotifications(database.DB.
		Where("user_id = ? AND type = ?", userID, "split.settlement.recorded").
		Where("action_url = ?", fmt.Sprintf("/split/settlements/%d", settlement.ID)))

	var responder models.User
	if err := database.DB.First(&responder, userID).Error; err == nil {
		notifySettlementDecision(database.DB, settlement, responder, confirmed, reason)
	}
	// A denial puts the balance back where it was, which can be over the limit.
	checkSplitGroupBalanceAlerts(database.DB, derefUint(settlement.GroupID))
	// In an EMI's group, a confirmed payment closes its months and a denied
	// one reopens them. Nothing is stored either way — the months are read
	// from the settlements — but reminders for a month that is covered stop.
	syncEMIPayerResolutions(database.DB, derefUint(settlement.GroupID), time.Now())
	// A payment recorded, answered or removed: the friendly reminders on both
	// sides catch up now rather than at the next tick (SPL-AUTOREMIND).
	refreshSplitRemindersForFriendRow(database.DB, settlement.FriendID)

	decorated := []models.SplitSettlement{settlement}
	decorateSettlementsForCounterparty(database.DB, decorated, userID)
	c.JSON(http.StatusOK, decorated[0])
}
