package http

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
EMIs both ways: two friends each pay an EMI on the other's card, and each month
the smaller amount is set against the bigger one, so only the difference is due.

	Rahul's phone on your card   ₹10,000 ── ₹1,500 ──▶ Rahul pays you ₹8,500
	your watch on Rahul's card    ₹1,500 ── ₹1,500 ──▶ you pay nothing

An adjustment is written as two ordinary confirmed settlements, one in each
EMI's group, each recorded by the person receiving there. What a month still
needs, the balances and the amount a reminder names are all worked out from
settlements already, so they follow without knowing adjustments exist.

What must hold:

  - Both halves or neither, when written and when taken back (undoEMIOffset).
    One half alone would show the two people different balances.
  - Never without both people's yes, and never more than is open on either side.
  - Once per pair of months: the unique index on emi_offsets.
  - Before any reminder of the month goes out (syncEMIPayers).

The plan is docs/friend-emi/PLAN_ADJUST_BOTH_WAYS_2026-12-26.md.
*/

const (
	emiNotificationOffsetRequest  = "split.emi.offset_request"
	emiNotificationOffsetAccepted = "split.emi.offset_accepted"
	emiNotificationOffsetDeclined = "split.emi.offset_declined"
	emiNotificationOffsetApplied  = "split.emi.offset_applied"
	emiNotificationOffsetUndone   = "split.emi.offset_undone"
	emiNotificationOffsetEnded    = "split.emi.offset_ended"
)

const (
	// emiOffsetLeadDays is how long before the earlier pay-by date a month is
	// adjusted: the day of the first reminder.
	emiOffsetLeadDays = 3
	// emiOffsetAskAgainAfter is how long somebody who was told no waits before
	// asking the same person again.
	emiOffsetAskAgainAfter = 30 * 24 * time.Hour
	// Only EMIs in rupees are adjusted.
	emiOffsetCurrency = "INR"
)

func emiOffsetActionURL(agreementID uint) string {
	return fmt.Sprintf("/split/emi-adjustments/%d", agreementID)
}

func emiOffsetPair(a, b uint) (low, high uint) {
	if a < b {
		return a, b
	}
	return b, a
}

// emiOffsetDue is one open month somebody pays, with the EMI it belongs to.
type emiOffsetDue struct {
	payer models.EMIPlanPayer
	plan  models.CardEMIPlan
	due   models.EMIPayerDue
	// Neither paid nor waiting on an answer.
	open models.Money
}

// openEMIDuesBetween is every open month payingUserID pays receivingUserID
// back for, across accepted EMIs, soonest first.
func openEMIDuesBetween(db *gorm.DB, payingUserID, receivingUserID uint) ([]emiOffsetDue, error) {
	var payers []models.EMIPlanPayer
	if err := db.Where("user_id = ? AND counterparty_user_id = ? AND status = ?",
		receivingUserID, payingUserID, models.EMIPayerAccepted).
		Order("id ASC").Find(&payers).Error; err != nil {
		return nil, err
	}
	var open []emiOffsetDue
	for _, payer := range payers {
		var plan models.CardEMIPlan
		if err := db.First(&plan, payer.PlanID).Error; err != nil {
			return nil, err
		}
		if normalizedSplitCurrency(plan.Currency) != emiOffsetCurrency {
			continue
		}
		var dues []models.EMIPayerDue
		if err := db.Where("payer_id = ?", payer.ID).Order("seq ASC").Find(&dues).Error; err != nil {
			return nil, err
		}
		progress, err := loadEMIPayerProgress(db, payer, dues)
		if err != nil {
			return nil, err
		}
		for _, due := range dues {
			if left := due.Amount - progress[due.ID].Paid - progress[due.ID].Pending; left > 0 {
				open = append(open, emiOffsetDue{payer: payer, plan: plan, due: due, open: left})
			}
		}
	}
	sort.SliceStable(open, func(i, j int) bool {
		if open[i].due.PayBy != open[j].due.PayBy {
			return open[i].due.PayBy < open[j].due.PayBy
		}
		return open[i].due.ID < open[j].due.ID
	})
	return open, nil
}

func emiOffsetMonth(payBy string) string { return payBy[:min(len(payBy), len("2006-01"))] }

func emiOffsetByMonth(dues []emiOffsetDue) map[string][]emiOffsetDue {
	months := map[string][]emiOffsetDue{}
	for _, item := range dues {
		month := emiOffsetMonth(item.due.PayBy)
		months[month] = append(months[month], item)
	}
	return months
}

// emiOffsetMatch is an adjustment to write: one month of each person's.
type emiOffsetMatch struct {
	low, high emiOffsetDue
	amount    models.Money
}

// planEMIOffsets works out what to adjust today, month by month. low is what
// the lower-id person pays, high what the other pays, and earlier is every
// adjustment already made on those months.
//
// EMIs whose pay-by dates fall in one calendar month go together (decision
// A3). A month waits until emiOffsetLeadDays before its first pay-by date, so
// a payment made ahead is used first; one somebody undid by hand is left alone.
func planEMIOffsets(low, high []emiOffsetDue, earlier []models.EMIOffset, today string) []emiOffsetMatch {
	type pair struct{ low, high uint }
	done := map[pair]bool{}
	undone := undoneEMIOffsetDues(earlier)
	for _, offset := range earlier {
		if offset.LowDueID != nil && offset.HighDueID != nil {
			done[pair{*offset.LowDueID, *offset.HighDueID}] = true
		}
	}

	lowMonths, highMonths := emiOffsetByMonth(low), emiOffsetByMonth(high)
	months := make([]string, 0, len(lowMonths))
	for month := range lowMonths {
		if len(highMonths[month]) > 0 {
			months = append(months, month)
		}
	}
	sort.Strings(months)

	var matches []emiOffsetMatch
	for _, month := range months {
		lows := append([]emiOffsetDue(nil), lowMonths[month]...)
		highs := append([]emiOffsetDue(nil), highMonths[month]...)
		if !emiOffsetReady(min(lows[0].due.PayBy, highs[0].due.PayBy), today) {
			continue
		}
		if anyEMIOffsetUndone(undone, lows, highs) {
			continue
		}
		for i := range lows {
			for j := range highs {
				amount := min(lows[i].open, highs[j].open)
				if amount <= 0 || done[pair{lows[i].due.ID, highs[j].due.ID}] {
					continue
				}
				matches = append(matches, emiOffsetMatch{low: lows[i], high: highs[j], amount: amount})
				lows[i].open -= amount
				highs[j].open -= amount
			}
		}
	}
	return matches
}

// undoneEMIOffsetDues is the months somebody took back by hand.
func undoneEMIOffsetDues(earlier []models.EMIOffset) map[uint]bool {
	undone := map[uint]bool{}
	for _, offset := range earlier {
		if offset.UndoneAt == nil || offset.UndoneBy == nil {
			continue
		}
		for _, id := range []*uint{offset.LowDueID, offset.HighDueID} {
			if id != nil {
				undone[*id] = true
			}
		}
	}
	return undone
}

func loadUndoneEMIOffsetDues(db *gorm.DB, agreementID uint) (map[uint]bool, error) {
	if agreementID == 0 {
		return nil, nil
	}
	var earlier []models.EMIOffset
	err := db.Where("agreement_id = ? AND undone_by IS NOT NULL", agreementID).Find(&earlier).Error
	return undoneEMIOffsetDues(earlier), err
}

func anyEMIOffsetUndone(undone map[uint]bool, sides ...[]emiOffsetDue) bool {
	for _, side := range sides {
		for _, item := range side {
			if undone[item.due.ID] {
				return true
			}
		}
	}
	return false
}

func emiOffsetReady(firstPayBy, today string) bool {
	due, err := parseAPIDate(firstPayBy)
	return err == nil && due.AddDate(0, 0, -emiOffsetLeadDays).Format(apiDateLayout) <= today
}

// loadEMIOffsetMatches reads both sides and plans what to adjust today.
func loadEMIOffsetMatches(db *gorm.DB, agreement models.EMIOffsetAgreement, today string) ([]emiOffsetMatch, error) {
	low, err := openEMIDuesBetween(db, agreement.LowUserID, agreement.HighUserID)
	if err != nil || len(low) == 0 {
		return nil, err
	}
	high, err := openEMIDuesBetween(db, agreement.HighUserID, agreement.LowUserID)
	if err != nil || len(high) == 0 {
		return nil, err
	}
	var earlier []models.EMIOffset
	if err := db.Where("agreement_id = ?", agreement.ID).Find(&earlier).Error; err != nil {
		return nil, err
	}
	return planEMIOffsets(low, high, earlier, today), nil
}

// applyEMIOffsets adjusts every pair of people who agreed to it. It returns
// the payers whose adjustment failed: their reminders wait for the next run,
// because the amount they would name is the one before adjusting.
func applyEMIOffsets(now time.Time) (map[uint]bool, error) {
	var agreements []models.EMIOffsetAgreement
	if err := database.DB.Where("status = ?", models.EMIOffsetAccepted).
		Order("id ASC").Find(&agreements).Error; err != nil {
		return nil, err
	}
	held := map[uint]bool{}
	for _, agreement := range agreements {
		if err := applyEMIOffsetsFor(agreement, now); err != nil {
			log.Printf("emi offset agreement %d: could not adjust: %v", agreement.ID, err)
			var payerIDs []uint
			if err := database.DB.Model(&models.EMIPlanPayer{}).
				Where("(user_id = ? AND counterparty_user_id = ?) OR (user_id = ? AND counterparty_user_id = ?)",
					agreement.LowUserID, agreement.HighUserID, agreement.HighUserID, agreement.LowUserID).
				Pluck("id", &payerIDs).Error; err != nil {
				return held, err
			}
			for _, id := range payerIDs {
				held[id] = true
			}
		}
	}
	return held, nil
}

// applyEMIOffsetsFor adjusts one pair's months that are ready.
func applyEMIOffsetsFor(agreement models.EMIOffsetAgreement, now time.Time) error {
	today := indiaToday(now)
	// A look without locks first: almost every minute there is nothing to do.
	if matches, err := loadEMIOffsetMatches(database.DB, agreement, today); err != nil || len(matches) == 0 {
		return err
	}
	var written []emiOffsetMatch
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		written = nil
		// The agreement first, then the payers in id order. The payer row is
		// what recordEMISettlement locks too, so "I've paid" tapped at this
		// moment and this adjustment cannot both take the same open amount.
		claim := tx.Model(&models.EMIOffsetAgreement{}).
			Where("id = ? AND status = ?", agreement.ID, models.EMIOffsetAccepted).
			Update("updated_at", now)
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		matches, err := loadEMIOffsetMatches(tx, agreement, today)
		if err != nil || len(matches) == 0 {
			return err
		}
		var payerIDs []uint
		for _, match := range matches {
			payerIDs = append(payerIDs, match.low.payer.ID, match.high.payer.ID)
		}
		sort.Slice(payerIDs, func(i, j int) bool { return payerIDs[i] < payerIDs[j] })
		for _, id := range payerIDs {
			if err := tx.Model(&models.EMIPlanPayer{}).Where("id = ?", id).
				Update("updated_at", now).Error; err != nil {
				return err
			}
		}
		// Read again now nothing can move under it.
		if matches, err = loadEMIOffsetMatches(tx, agreement, today); err != nil {
			return err
		}
		for _, match := range matches {
			created, err := writeEMIOffset(tx, agreement, match, today)
			if err != nil {
				return err
			}
			if created {
				written = append(written, match)
			}
		}
		return nil
	})
	if err != nil || len(written) == 0 {
		return err
	}
	notifyEMIOffsetsApplied(database.DB, agreement, written)
	for _, match := range written {
		refreshAfterEMIOffset(database.DB, match.low.payer.GroupID, match.low.payer.FriendID, now)
		refreshAfterEMIOffset(database.DB, match.high.payer.GroupID, match.high.payer.FriendID, now)
	}
	return nil
}

// writeEMIOffset writes the adjustment and both its halves. False when these
// two months were adjusted already.
func writeEMIOffset(tx *gorm.DB, agreement models.EMIOffsetAgreement, match emiOffsetMatch, today string) (bool, error) {
	offset := models.EMIOffset{
		AgreementID: agreement.ID, LowDueID: &match.low.due.ID, HighDueID: &match.high.due.ID,
		LowTitle: strings.TrimSpace(match.low.plan.Title), HighTitle: strings.TrimSpace(match.high.plan.Title),
		Amount: match.amount,
	}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&offset)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	for _, half := range []struct {
		side  emiOffsetDue
		other string
	}{{match.low, offset.HighTitle}, {match.high, offset.LowTitle}} {
		groupID := half.side.payer.GroupID
		// Recorded by the person receiving, so it is agreed at once and nobody
		// is asked "Did it reach you?" about money that never moved.
		settlement := models.SplitSettlement{
			UserID: half.side.payer.UserID, FriendID: half.side.payer.FriendID, GroupID: &groupID,
			Amount: match.amount, Direction: settlementDirectionFriendPaidUser, Date: today,
			Notes:  fmt.Sprintf("Adjusted against %s. No money moved.", half.other),
			Status: models.SplitSettlementConfirmed, CounterpartyUserID: half.side.payer.CounterpartyUserID,
			EMIOffsetID: &offset.ID,
		}
		if err := tx.Create(&settlement).Error; err != nil {
			return false, err
		}
	}
	return true, nil
}

// emiOffsetCountsInLedger keeps an adjusted month out of the balances until the
// card has billed it. The adjustment is written days ahead, before the first
// reminder, while the month's own bill is not in the group yet: counted alone
// it reads as a debt the other way ("you owe Rahul" on the phone Rahul pays
// for). Each half waits for its own month. A month that is gone was billed,
// or its adjustment would have been undone with it.
const emiOffsetCountsInLedger = `NOT EXISTS (
	SELECT 1 FROM emi_offsets
	JOIN emi_payer_dues ON emi_payer_dues.id IN (emi_offsets.low_due_id, emi_offsets.high_due_id)
	JOIN emi_plan_payers ON emi_plan_payers.id = emi_payer_dues.payer_id
	WHERE emi_offsets.id = split_settlements.emi_offset_id
		AND emi_plan_payers.group_id = split_settlements.group_id
		AND emi_payer_dues.split_bill_id IS NULL)`

// refreshAfterEMIOffset brings what hangs off a group's settlements up to date
// after an adjustment is written or taken back.
func refreshAfterEMIOffset(db *gorm.DB, groupID, friendID uint, now time.Time) {
	checkSplitGroupBalanceAlerts(db, groupID)
	syncEMIPayerResolutions(db, groupID, now)
	refreshSplitRemindersForFriendRow(db, friendID)
}

// undoEMIOffset takes an adjustment back: both halves, or, when somebody else
// got there first, nothing. by is the person who undid it; nil means Finnri
// did, because one of the EMIs went away.
func undoEMIOffset(tx *gorm.DB, offsetID uint, by *uint) (bool, error) {
	result := tx.Model(&models.EMIOffset{}).
		Where("id = ? AND undone_at IS NULL", offsetID).
		Updates(map[string]any{"undone_at": time.Now(), "undone_by": by})
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	return true, tx.Where("emi_offset_id = ?", offsetID).Delete(&models.SplitSettlement{}).Error
}

// undoEMIOffsetsForDues undoes what was adjusted on months that are being
// dropped before the card billed them. The other person's month reopens, and
// they are told why. Months already billed keep their adjustment.
func undoEMIOffsetsForDues(tx *gorm.DB, dueIDs []uint) error {
	if len(dueIDs) == 0 {
		return nil
	}
	unbilled := func() *gorm.DB {
		return tx.Model(&models.EMIPayerDue{}).Select("id").Where("id IN ? AND split_bill_id IS NULL", dueIDs)
	}
	var offsets []models.EMIOffset
	if err := tx.Where("undone_at IS NULL").
		Where("low_due_id IN (?) OR high_due_id IN (?)", unbilled(), unbilled()).
		Order("id ASC").Find(&offsets).Error; err != nil {
		return err
	}
	dropped := make(map[uint]bool, len(dueIDs))
	for _, id := range dueIDs {
		dropped[id] = true
	}
	return undoEMIOffsetsForGoneEMI(tx, offsets, func(dueID uint) bool { return dropped[dueID] })
}

// undoEMIOffsetsForGoneEMI undoes each one and leaves a row for whoever's
// month is open again. gone says which months are the ones going away.
func undoEMIOffsetsForGoneEMI(tx *gorm.DB, offsets []models.EMIOffset, gone func(dueID uint) bool) error {
	for _, offset := range offsets {
		undone, err := undoEMIOffset(tx, offset.ID, nil)
		if err != nil {
			return err
		}
		if !undone {
			continue
		}
		for _, side := range []struct {
			dueID           *uint
			reopened, ended string
		}{{offset.LowDueID, offset.LowTitle, offset.HighTitle}, {offset.HighDueID, offset.HighTitle, offset.LowTitle}} {
			if side.dueID == nil || gone(*side.dueID) {
				continue
			}
			var due models.EMIPayerDue
			if err := tx.Where("id = ?", *side.dueID).Limit(1).Find(&due).Error; err != nil {
				return err
			}
			var payer models.EMIPlanPayer
			if err := tx.Where("id = ?", due.PayerID).Limit(1).Find(&payer).Error; err != nil {
				return err
			}
			if payer.CounterpartyUserID == nil {
				continue
			}
			// The inbox only: this can be inside a transaction that still
			// fails, and the month's own reminder does the asking.
			if err := tx.Create(&models.Notification{
				UserID: *payer.CounterpartyUserID, Type: emiNotificationOffsetUndone,
				Title: emiNotificationTitle(fmt.Sprintf("%s is due in full again", side.reopened)),
				Body: fmt.Sprintf("%s was adjusted against %s, which has ended.",
					rupeesForCopy(offset.Amount), side.ended),
				ActionURL: emiDueActionURL(payer.ID, due.ID),
			}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// undoEMIOffsetsForGroup undoes everything adjusted in a group that is being
// deleted with all its settlements: half of each would go and half would stay.
func undoEMIOffsetsForGroup(tx *gorm.DB, groupID uint) error {
	var offsets []models.EMIOffset
	if err := tx.Where("undone_at IS NULL AND id IN (?)", tx.Model(&models.SplitSettlement{}).
		Select("emi_offset_id").Where("group_id = ? AND emi_offset_id IS NOT NULL", groupID)).
		Order("id ASC").Find(&offsets).Error; err != nil || len(offsets) == 0 {
		return err
	}
	var dueIDs []uint
	if err := tx.Model(&models.EMIPayerDue{}).
		Where("payer_id IN (?)", tx.Model(&models.EMIPlanPayer{}).Select("id").Where("group_id = ?", groupID)).
		Pluck("id", &dueIDs).Error; err != nil {
		return err
	}
	inGroup := make(map[uint]bool, len(dueIDs))
	for _, id := range dueIDs {
		inGroup[id] = true
	}
	return undoEMIOffsetsForGoneEMI(tx, offsets, func(dueID uint) bool { return inGroup[dueID] })
}

// detachEMIOffsetsFromDues stops adjustments naming months about to be deleted.
func detachEMIOffsetsFromDues(tx *gorm.DB, dueIDs []uint) error {
	for _, column := range []string{"low_due_id", "high_due_id"} {
		if err := tx.Model(&models.EMIOffset{}).Where(column+" IN ?", dueIDs).
			Update(column, nil).Error; err != nil {
			return err
		}
	}
	return nil
}

// endEMIOffsetAgreement stops adjusting between two people. What was already
// adjusted stays. It reports whether this call was the one that ended it.
func endEMIOffsetAgreement(db *gorm.DB, userA, userB uint) (models.EMIOffsetAgreement, bool, error) {
	low, high := emiOffsetPair(userA, userB)
	var agreements []models.EMIOffsetAgreement
	if err := db.Where("low_user_id = ? AND high_user_id = ? AND status IN ?", low, high,
		[]string{models.EMIOffsetPending, models.EMIOffsetAccepted}).
		Limit(1).Find(&agreements).Error; err != nil || len(agreements) == 0 {
		return models.EMIOffsetAgreement{}, false, err
	}
	agreement := agreements[0]
	result := db.Model(&models.EMIOffsetAgreement{}).
		Where("id = ? AND status = ?", agreement.ID, agreement.Status).
		Updates(map[string]any{"status": models.EMIOffsetEnded, "ended_at": time.Now()})
	if result.Error != nil || result.RowsAffected == 0 {
		return agreement, false, result.Error
	}
	return agreement, true, resolveNotificationsChecked(db.
		Where("type = ? AND action_url = ?", emiNotificationOffsetRequest, emiOffsetActionURL(agreement.ID)))
}

// deleteEMIOffsetDataForUser clears a person's adjustments ahead of their
// account going. Months not yet billed are undone first, so the other person's
// side does not read as paid by somebody who is gone.
func deleteEMIOffsetDataForUser(tx *gorm.DB, userID uint) error {
	var agreementIDs []uint
	if err := tx.Model(&models.EMIOffsetAgreement{}).
		Where("low_user_id = ? OR high_user_id = ?", userID, userID).
		Pluck("id", &agreementIDs).Error; err != nil || len(agreementIDs) == 0 {
		return err
	}
	var offsets []models.EMIOffset
	if err := tx.Where("agreement_id IN ?", agreementIDs).Find(&offsets).Error; err != nil {
		return err
	}
	offsetIDs := make([]uint, 0, len(offsets))
	for _, offset := range offsets {
		offsetIDs = append(offsetIDs, offset.ID)
		if offset.UndoneAt != nil {
			continue
		}
		var unbilled int64
		if err := tx.Model(&models.EMIPayerDue{}).
			Where("id IN ? AND split_bill_id IS NULL", []uint{derefUint(offset.LowDueID), derefUint(offset.HighDueID)}).
			Count(&unbilled).Error; err != nil {
			return err
		}
		if unbilled > 0 {
			if _, err := undoEMIOffset(tx, offset.ID, nil); err != nil {
				return err
			}
		}
	}
	if len(offsetIDs) > 0 {
		if err := tx.Unscoped().Model(&models.SplitSettlement{}).Where("emi_offset_id IN ?", offsetIDs).
			Update("emi_offset_id", nil).Error; err != nil {
			return err
		}
		if err := tx.Where("id IN ?", offsetIDs).Delete(&models.EMIOffset{}).Error; err != nil {
			return err
		}
	}
	return tx.Where("id IN ?", agreementIDs).Delete(&models.EMIOffsetAgreement{}).Error
}

// emiDueAdjustment is how much of one month an adjustment covers.
type emiDueAdjustment struct {
	OffsetID uint
	Amount   models.Money
}

// emiDueAdjustmentView is that, for a screen: "₹10,000 − ₹1,500 Watch".
type emiDueAdjustmentView struct {
	OffsetID uint         `json:"offset_id"`
	Amount   models.Money `json:"amount"`
	// The other EMI it was set against.
	Title string `json:"title"`
	// False once either EMI's month is gone, when there is nothing to reopen.
	CanUndo bool `json:"can_undo"`
}

// emiDueAdjustmentViews names the other EMI in each adjustment on a payer's
// months, by due id.
func emiDueAdjustmentViews(db *gorm.DB, payer models.EMIPlanPayer, progress map[uint]emiDueProgress) (map[uint][]emiDueAdjustmentView, error) {
	views := map[uint][]emiDueAdjustmentView{}
	var ids []uint
	for _, state := range progress {
		for _, adjustment := range state.Adjustments {
			ids = append(ids, adjustment.OffsetID)
		}
	}
	if len(ids) == 0 {
		return views, nil
	}
	var offsets []models.EMIOffset
	if err := db.Where("id IN ?", ids).Find(&offsets).Error; err != nil {
		return nil, err
	}
	var agreementIDs []uint
	for _, offset := range offsets {
		agreementIDs = append(agreementIDs, offset.AgreementID)
	}
	var agreements []models.EMIOffsetAgreement
	if err := db.Where("id IN ?", agreementIDs).Find(&agreements).Error; err != nil {
		return nil, err
	}
	ownerIsLow := map[uint]bool{}
	for _, agreement := range agreements {
		ownerIsLow[agreement.ID] = agreement.LowUserID == payer.UserID
	}
	byID := make(map[uint]models.EMIOffset, len(offsets))
	for _, offset := range offsets {
		byID[offset.ID] = offset
	}
	for dueID, state := range progress {
		for _, adjustment := range state.Adjustments {
			offset, ok := byID[adjustment.OffsetID]
			if !ok {
				continue
			}
			// The plan's owner pays the other EMI.
			title := offset.HighTitle
			if ownerIsLow[offset.AgreementID] {
				title = offset.LowTitle
			}
			views[dueID] = append(views[dueID], emiDueAdjustmentView{
				OffsetID: offset.ID, Amount: adjustment.Amount, Title: title,
				CanUndo: offset.LowDueID != nil && offset.HighDueID != nil,
			})
		}
	}
	return views, nil
}

// emiAdjustedCopy is "after ₹1,500 adjusted for Watch", or "".
func emiAdjustedCopy(adjustments []emiDueAdjustmentView) string {
	if len(adjustments) == 0 {
		return ""
	}
	total := models.Money(0)
	var titles []string
	for _, adjustment := range adjustments {
		total += adjustment.Amount
		if len(titles) == 0 || titles[len(titles)-1] != adjustment.Title {
			titles = append(titles, adjustment.Title)
		}
	}
	return fmt.Sprintf("after %s adjusted for %s", rupeesForCopy(total), strings.Join(titles, " and "))
}

// emiOffsetPersonName is what a reader calls the other person: the name on
// their own friend row, else the account's.
func emiOffsetPersonName(db *gorm.DB, readerID, otherID uint) string {
	if friend, err := emiOffsetFriendRow(db, readerID, otherID); err == nil && friend.ID != 0 {
		return fallbackSplitFriendName(friend)
	}
	var user models.User
	if err := db.First(&user, otherID).Error; err != nil {
		return "Your friend"
	}
	return displayNameForUser(user)
}

// emiOffsetFriendRow is a reader's live friend row for somebody. ID 0 when
// they have none.
func emiOffsetFriendRow(db *gorm.DB, readerID, otherID uint) (models.SplitFriend, error) {
	var friend models.SplitFriend
	err := db.Where("user_id = ? AND linked_user_id = ? AND archived = ?", readerID, otherID, false).
		Order("id ASC").Limit(1).Find(&friend).Error
	return friend, err
}

// notifyEMIOffsetsApplied leaves a quiet row for whoever has nothing left to
// pay (decision A5): the inbox, no push. The person still paying reads it in
// their reminder, unless no reminder is coming: they turned reminders off, or
// this month's had already gone out with the full amount.
func notifyEMIOffsetsApplied(db *gorm.DB, agreement models.EMIOffsetAgreement, written []emiOffsetMatch) {
	type side struct {
		item  emiOffsetDue
		total models.Money
		other string
	}
	sides := map[uint]*side{}
	var order []uint
	add := func(item emiOffsetDue, amount models.Money, other string) {
		current := sides[item.due.ID]
		if current == nil {
			current = &side{item: item}
			sides[item.due.ID] = current
			order = append(order, item.due.ID)
		}
		// A month matched twice is already down by its first match.
		current.item.open = max(current.item.open, item.open)
		current.total += amount
		current.other = other
	}
	for _, match := range written {
		add(match.low, match.amount, match.high.plan.Title)
		add(match.high, match.amount, match.low.plan.Title)
	}
	for _, dueID := range order {
		current := sides[dueID]
		payer := current.item.payer
		if payer.CounterpartyUserID == nil {
			continue
		}
		left := current.item.open - current.total
		if left > 0 && !payer.RemindersMuted {
			var reminded int64
			if err := db.Model(&models.EMIPayerReminder{}).
				Where("due_id = ? AND stage <> ?", dueID, models.EMIReminderNudgeSuggested).
				Count(&reminded).Error; err != nil || reminded == 0 {
				continue
			}
		}
		title := strings.TrimSpace(current.item.plan.Title)
		name := emiOffsetPersonName(db, *payer.CounterpartyUserID, payer.UserID)
		body := fmt.Sprintf("Nothing to pay %s for it this month.", name)
		if left > 0 {
			body = fmt.Sprintf("%s left to pay %s this month.", rupeesForCopy(left), name)
		}
		if err := db.Create(&models.Notification{
			UserID: *payer.CounterpartyUserID, Type: emiNotificationOffsetApplied,
			Title: emiNotificationTitle(fmt.Sprintf("%s for %s adjusted against %s",
				rupeesForCopy(current.total), title, strings.TrimSpace(current.other))),
			Body: body, ActionURL: emiDueActionURL(payer.ID, dueID), Amount: moneyPointer(current.total),
		}).Error; err != nil {
			log.Printf("emi offset agreement %d: could not note the adjustment: %v", agreement.ID, err)
		}
	}
}

// notifyEMIOffset sends one of the messages about the agreement itself, or a
// month undone by hand.
func notifyEMIOffset(db *gorm.DB, userID uint, kind, title, body, actionURL string) {
	if err := createEMINotification(db, models.Notification{
		UserID: userID, Type: kind, Title: title, Body: body, ActionURL: actionURL,
	}); err != nil {
		log.Printf("emi offset: could not tell user %d (%s): %v", userID, kind, err)
	}
}

// undoEMIOffsetByPerson is somebody undoing one month themselves, from either
// side, or removing or disputing one half of it as a payment. Both halves go,
// the other person is told, and the month is not adjusted again.
func undoEMIOffsetByPerson(offsetID, userID uint, now time.Time) error {
	var offset models.EMIOffset
	if err := database.DB.First(&offset, offsetID).Error; err != nil {
		return errEMIOffsetNotFound
	}
	var agreement models.EMIOffsetAgreement
	if err := database.DB.First(&agreement, offset.AgreementID).Error; err != nil || !agreement.Includes(userID) {
		return errEMIOffsetNotFound
	}
	// Before they go: which groups to bring up to date.
	var halves []models.SplitSettlement
	if err := database.DB.Where("emi_offset_id = ?", offset.ID).Find(&halves).Error; err != nil {
		return err
	}
	undone := false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		undone, err = undoEMIOffset(tx, offset.ID, &userID)
		return err
	}); err != nil {
		return err
	}
	if !undone {
		return errEMIOffsetUndone
	}
	other := agreement.Other(userID)
	// The month the other person pays, which is what is open again for them.
	dueID := offset.LowDueID
	if other == agreement.HighUserID {
		dueID = offset.HighDueID
	}
	actionURL := emiOffsetActionURL(agreement.ID)
	if dueID != nil {
		var due models.EMIPayerDue
		if err := database.DB.First(&due, *dueID).Error; err == nil {
			actionURL = emiDueActionURL(due.PayerID, due.ID)
		}
	}
	notifyEMIOffset(database.DB, other, emiNotificationOffsetUndone,
		fmt.Sprintf("%s undid an EMI adjustment", emiOffsetPersonName(database.DB, other, userID)),
		fmt.Sprintf("%s is due again on each of your EMIs, %s and %s, for that month.",
			rupeesForCopy(offset.Amount), offset.LowTitle, offset.HighTitle), actionURL)
	for _, half := range halves {
		refreshAfterEMIOffset(database.DB, derefUint(half.GroupID), half.FriendID, now)
	}
	return nil
}

var (
	errEMIOffsetNotFound = errors.New("emi_adjustment_not_found")
	errEMIOffsetUndone   = errors.New("emi_adjustment_already_undone")
)
