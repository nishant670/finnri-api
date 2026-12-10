package http

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Marking a refund received used to flip refund_status and nothing else: the
// money never reached the ledger or the account it landed in, nothing said
// when it came back, and a split expense kept charging friends their share of
// money that had been returned. Receiving it now writes all three.

var errRefundAlreadyRecorded = errors.New("refund already recorded")

type refundReceiveInput struct {
	Amount    models.Money `json:"amount"`
	Date      string       `json:"date"`
	Time      string       `json:"time"`
	AccountID *uint        `json:"account_id"`
	// How the money came back when it landed in no saved account. Ignored
	// with account_id, which says it already.
	Mode string `json:"mode"`
	// Share the refund with the people the expense was split with, in the
	// same proportion as the split.
	ShareWithSplit bool `json:"share_with_split"`
}

type refundReceiveResponse struct {
	Entry       models.Entry `json:"entry"`
	RefundEntry models.Entry `json:"refund_entry"`
}

// refundNoteDate writes the expense's day as people read it ("19 Aug 2026"),
// with the year: the note stays on the entry long after this year ends.
func refundNoteDate(date string) string {
	day := models.CalendarDay(strings.TrimSpace(date))
	parsed, err := time.Parse(apiDateLayout, day)
	if err != nil {
		return day
	}
	return parsed.Format("2 Jan 2006")
}

func refundEntryTitle(expense models.Entry) string {
	title := strings.TrimSpace(expense.Title)
	if title == "" {
		title = strings.TrimSpace(expense.Merchant)
	}
	if title == "" {
		return "Refund"
	}
	return "Refund · " + title
}

// refundSplitCuts works out each friend's part of a refund shared the same
// way as the split: share × refund ÷ bill total, to the paisa. The friends
// together give up ceil(their shares × refund ÷ total), so their shares never
// add up to more than the smaller bill; the paise left over go to the largest
// remainders, earlier friends first. It refuses a bill a friend paid, where
// the money did not come back to the user, and a cut that would leave anyone
// owing nothing. The app's preview (lib/refund-receive) runs the same sums.
func refundSplitCuts(bill models.SplitBill, refund models.Money) ([]models.RefundSplitShareCut, error) {
	total := int64(bill.TotalAmount)
	if total <= 0 || refund <= 0 || len(bill.Participants) == 0 {
		return nil, errRefundSplitNotShareable
	}
	if int64(refund) >= total {
		return nil, errRefundSplitWholeBill
	}
	type part struct {
		index    int
		cut, rem int64
	}
	parts := make([]part, len(bill.Participants))
	friends, floors := int64(0), int64(0)
	for i, participant := range bill.Participants {
		if participant.Direction != splitDirectionFriendOwesUser {
			return nil, errRefundSplitNotShareable
		}
		// int64 holds share × refund for any amount the app can enter.
		product := int64(participant.ShareAmount) * int64(refund)
		parts[i] = part{index: i, cut: product / total, rem: product % total}
		friends += int64(participant.ShareAmount)
		floors += parts[i].cut
	}
	extra := (friends*int64(refund)+total-1)/total - floors
	order := make([]part, len(parts))
	copy(order, parts)
	sort.SliceStable(order, func(a, b int) bool { return order[a].rem > order[b].rem })
	for i := 0; i < len(order) && extra > 0; i++ {
		parts[order[i].index].cut++
		extra--
	}
	cuts := make([]models.RefundSplitShareCut, 0, len(parts))
	for i, participant := range bill.Participants {
		after := participant.ShareAmount - models.Money(parts[i].cut)
		if after <= 0 {
			return nil, errRefundSplitWipesShare
		}
		cuts = append(cuts, models.RefundSplitShareCut{
			FriendID: participant.FriendID, Before: participant.ShareAmount, After: after,
		})
	}
	return cuts, nil
}

func loadEntrySplitBill(tx *gorm.DB, userID, entryID uint) (*models.SplitBill, error) {
	var bill models.SplitBill
	err := tx.Preload("Participants").Where("user_id = ? AND entry_id = ?", userID, entryID).First(&bill).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &bill, nil
}

func (s *Server) receiveRefund(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	entryID, err := parsePositiveUint(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	var input refundReceiveInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}

	var expense models.Entry
	if err := ownedEntries(database.DB, userID).
		Where("id = ? AND refundable_amount IS NOT NULL", entryID).
		First(&expense).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "refundable entry not found"})
		return
	}

	fields := gin.H{}
	if !input.Amount.IsPositive() {
		fields["amount"] = "must be greater than zero"
	} else if input.Amount > expense.Amount {
		fields["amount"] = "must not exceed the transaction amount"
	}
	if _, err := time.Parse("2006-01-02", strings.TrimSpace(input.Date)); err != nil {
		fields["date"] = "must use YYYY-MM-DD"
	}
	accountID := expense.AccountID
	mode := expense.Mode
	if input.AccountID == nil && strings.TrimSpace(input.Mode) != "" {
		if canonical, ok := canonicalMode(input.Mode); ok {
			accountID, mode = nil, canonical
		} else {
			fields["mode"] = modeMessage()
		}
	}
	if input.AccountID != nil {
		var account models.Account
		if err := database.DB.Where("user_id = ? AND id = ?", userID, *input.AccountID).First(&account).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				fail(c, http.StatusInternalServerError, gin.H{"error": "account_lookup_failed"}, "account_lookup_failed", err)
				return
			}
			fields["account_id"] = "must belong to the current user"
		} else {
			accountID = &account.ID
			if derived, ok := paymentModeForAccountType(account.Type); ok {
				mode = derived
			}
		}
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_refund", "fields": fields})
		return
	}

	refundEntry := models.Entry{
		UserID: userID, Title: refundEntryTitle(expense), Type: "income",
		Amount: input.Amount, Currency: "INR", Source: models.EntrySourceManual,
		Mode: mode, Category: "Refund",
		Merchant: expense.Merchant, Tags: models.StringArray{},
		Notes: fmt.Sprintf("Refund for “%s” of %s.", strings.TrimSpace(expense.Title), refundNoteDate(expense.Date)),
		Date:  strings.TrimSpace(input.Date), Time: strings.TrimSpace(input.Time),
		AccountID: accountID, RefundOfEntryID: &expense.ID,
	}

	if mode == expense.Mode {
		// Back onto the card it was paid with; a refund into cash or a bank
		// has no card network.
		refundEntry.CardNetwork = expense.CardNetwork
	}

	now := time.Now()
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// Claim the refund first. A second send waits on this row, then finds
		// it already recorded. A refund an older app marked received without
		// recording the money can still be recorded once.
		received := refundStatusReceived
		claim := tx.Model(&models.Entry{}).
			Where("id = ? AND user_id = ?", expense.ID, userID).
			Where("refund_entry_id IS NULL AND refund_status IN ?", []string{refundStatusPending, refundStatusReceived}).
			Updates(map[string]any{"refund_status": received, "refund_resolved_at": now})
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return errRefundAlreadyRecorded
		}
		if err := tx.Create(&refundEntry).Error; err != nil {
			return err
		}
		updates := map[string]any{"refund_entry_id": refundEntry.ID}
		if input.ShareWithSplit {
			adjustment, err := shareRefundWithSplit(tx, userID, expense.ID, input.Amount)
			if err != nil {
				return err
			}
			updates["refund_split"] = adjustment
		}
		if err := tx.Model(&models.Entry{}).Where("id = ?", expense.ID).Updates(updates).Error; err != nil {
			return err
		}
		resolveNotifications(tx.Where("user_id = ? AND type = ? AND action_url = ?",
			userID, refundReminderType, fmt.Sprintf("/entry/%d", expense.ID)))
		return nil
	})
	switch {
	case errors.Is(err, errRefundAlreadyRecorded):
		s.answerRefundAlreadyResolved(c, userID, expense.ID, input.Amount)
		return
	case errors.Is(err, errRefundSplitNotShareable), errors.Is(err, errRefundSplitWholeBill), errors.Is(err, errRefundSplitWipesShare):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_refund", "fields": gin.H{
			"share_with_split": refundSplitMessage(err),
		}})
		return
	case err != nil:
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_receive_refund"}, "failed_receive_refund", nil)
		return
	}

	_ = database.DB.Preload("Account").First(&expense, expense.ID).Error
	_ = database.DB.Preload("Account").First(&refundEntry, refundEntry.ID).Error
	c.JSON(http.StatusOK, refundReceiveResponse{Entry: expense, RefundEntry: refundEntry})
}

func refundSplitMessage(err error) string {
	switch {
	case errors.Is(err, errRefundSplitWholeBill):
		return "a refund of the whole bill can't be shared with the split"
	case errors.Is(err, errRefundSplitWipesShare):
		return "sharing this refund would leave a friend owing nothing; keep it all instead"
	default:
		return "this expense has no split you paid for to share the refund with"
	}
}

// answerRefundAlreadyResolved answers a receive that lost its claim. The same
// refund sent again (a retry after a lost response) gets the recorded state,
// as if it had just been made; anything else is a conflict.
func (s *Server) answerRefundAlreadyResolved(c *gin.Context, userID, expenseID uint, amount models.Money) {
	var expense models.Entry
	if err := ownedEntries(database.DB.Preload("Account"), userID).Where("id = ?", expenseID).First(&expense).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "refund_already_recorded"})
		return
	}
	if expense.RefundEntryID == nil {
		if expense.RefundStatus != nil && *expense.RefundStatus == refundStatusWrittenOff {
			c.JSON(http.StatusConflict, gin.H{"error": "refund_written_off"})
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": "refund_already_recorded"})
		return
	}
	var refundEntry models.Entry
	if err := ownedEntries(database.DB.Preload("Account"), userID).Where("id = ?", *expense.RefundEntryID).
		First(&refundEntry).Error; err != nil || refundEntry.Amount != amount {
		c.JSON(http.StatusConflict, gin.H{"error": "refund_already_recorded"})
		return
	}
	c.JSON(http.StatusOK, refundReceiveResponse{Entry: expense, RefundEntry: refundEntry})
}

var (
	errRefundSplitNotShareable = errors.New("refund split not shareable")
	errRefundSplitWholeBill    = errors.New("refund covers the whole bill")
	errRefundSplitWipesShare   = errors.New("refund would wipe out a share")
)

// shareRefundWithSplit takes each friend's part of the refund off their share
// of the expense's split, and the refund off the bill's total, so the bill
// still adds up to what the expense cost in the end.
func shareRefundWithSplit(tx *gorm.DB, userID, expenseID uint, refund models.Money) (*models.RefundSplitAdjustment, error) {
	bill, err := loadEntrySplitBill(tx, userID, expenseID)
	if err != nil {
		return nil, err
	}
	if bill == nil {
		return nil, errRefundSplitNotShareable
	}
	cuts, err := refundSplitCuts(*bill, refund)
	if err != nil {
		return nil, err
	}
	for _, participant := range bill.Participants {
		for _, cut := range cuts {
			if cut.FriendID != participant.FriendID {
				continue
			}
			if err := tx.Model(&models.SplitParticipant{}).Where("id = ?", participant.ID).
				Update("share_amount", cut.After).Error; err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Model(&models.SplitBill{}).Where("id = ?", bill.ID).
		Update("total_amount", bill.TotalAmount-refund).Error; err != nil {
		return nil, err
	}
	return &models.RefundSplitAdjustment{BillID: bill.ID, Amount: refund, Shares: cuts}, nil
}

// restoreRefundSplit gives each friend back what a shared refund took off
// their share. It adds back the difference rather than writing the old
// figure, so a split edited since keeps that edit. A bill still split with
// its group is then divided equally again.
func restoreRefundSplit(tx *gorm.DB, userID, expenseID uint, adjustment *models.RefundSplitAdjustment) error {
	if adjustment == nil {
		return nil
	}
	bill, err := loadEntrySplitBill(tx, userID, expenseID)
	if err != nil || bill == nil {
		return err
	}
	for _, cut := range adjustment.Shares {
		if err := tx.Model(&models.SplitParticipant{}).
			Where("user_id = ? AND bill_id = ? AND friend_id = ?", userID, bill.ID, cut.FriendID).
			Update("share_amount", gorm.Expr("share_amount + ?", cut.Before-cut.After)).Error; err != nil {
			return err
		}
	}
	if err := tx.Model(&models.SplitBill{}).Where("id = ?", bill.ID).
		Update("total_amount", gorm.Expr("total_amount + ?", adjustment.Amount)).Error; err != nil {
		return err
	}
	// Somebody may have joined the group since the refund: they were given an
	// equal share of the smaller bill and have no cut to get back, so adding
	// the differences back would leave the shares unequal.
	return resplitIfSharedWithGroup(tx, bill.ID)
}

// errRefundChanged: the refund moved on (another undo, or a receive) between
// the caller's read and its lock. The caller must leave it alone.
var errRefundChanged = errors.New("refund changed")

// reopenRefund undoes a received refund: the split gets its shares back and
// the expense waits for the money again. It locks the expense and re-reads
// it, and does nothing unless its refund entry is still `recorded` (nil for a
// refund marked received or written off with no money recorded), so two undos
// at once restore the split once. It leaves the refund entry alone — callers
// either delete it or are deleting it.
func reopenRefund(tx *gorm.DB, userID, expenseID uint, recorded *uint) error {
	var expense models.Entry
	if err := ownedEntries(tx.Clauses(clause.Locking{Strength: "UPDATE"}), userID).
		Where("id = ?", expenseID).First(&expense).Error; err != nil {
		return err
	}
	if !sameRefundEntry(expense.RefundEntryID, recorded) {
		return errRefundChanged
	}
	if err := restoreRefundSplit(tx, userID, expense.ID, expense.RefundSplit); err != nil {
		return err
	}
	updates := map[string]any{
		"refund_resolved_at": nil,
		"refund_entry_id":    nil,
		"refund_split":       nil,
	}
	if expense.RefundableAmount != nil {
		// An expense no longer tagged Refundable has no refund to wait for.
		updates["refund_status"] = refundStatusPending
	}
	return tx.Model(&models.Entry{}).Where("id = ? AND user_id = ?", expense.ID, userID).Updates(updates).Error
}

func sameRefundEntry(a, b *uint) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// reopenRefundOf is the delete hook for a refund entry: deleting the money
// that came back means it did not come back yet.
func reopenRefundOf(tx *gorm.DB, userID uint, refundEntry models.Entry) error {
	if refundEntry.RefundOfEntryID == nil {
		return nil
	}
	var expense models.Entry
	err := ownedEntries(tx, userID).
		Where("id = ? AND refund_entry_id = ?", *refundEntry.RefundOfEntryID, refundEntry.ID).
		First(&expense).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	recorded := refundEntry.ID
	if err := reopenRefund(tx, userID, expense.ID, &recorded); err != nil && !errors.Is(err, errRefundChanged) {
		return err
	}
	return nil
}
