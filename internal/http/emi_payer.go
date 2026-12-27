package http

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
Friend's EMI: a friend pays back an EMI that runs on the user's card.

	plan ──< instalments          the card's side: what the bank bills
	  │           │
	payer ──< dues ── split bill   the friend's side: what they owe, month by month
	  │
	split group (two people)       where the debt, settle-up and Confirm / Deny live

Three rules hold the two sides together:

 1. A due row exists for every month from the day the payer is added, so the
    reminder three days before the pay-by date has something to hang on. The
    month only becomes money owed when the card bills the instalment: that is
    when the split bill is written, in the same transaction as the instalment's
    entry, and the entry is marked for_friend so it stays out of the owner's
    spending totals.
 2. Nothing here records a payment of its own. "I've paid" and "Mark received"
    write ordinary split settlements in the plan's group, so the other side
    confirms or denies them exactly as they would any settle-up.
 3. Whether a month is paid is derived, never stored: the group's settlements
    are applied to the dues oldest first. A part payment leaves the rest of
    that month open; a lump sum closes several. A denied settlement stops
    counting, which reopens the month on its own.
*/

// friendEMIPurposeType marks a card instalment somebody else is paying back.
// The entry is real — it is on the card and inside the statement cycle — but
// it is not the owner's spending. See notForFriendClause.
const friendEMIPurposeType = "for_friend"

// How one month stands for the person looking at it.
const (
	emiDueUpcoming = "upcoming" // before the pay-by date
	emiDueToday    = "due"      // the pay-by date
	emiDueOverdue  = "overdue"  // past it, and not covered
	emiDueClaimed  = "claimed"  // covered, with a payment waiting on Confirm / Deny
	emiDuePaid     = "paid"     // covered by agreed payments
)

var (
	errEMIPayerHasHistory = errors.New("emi_payer_has_history")
	errEMIDueSettled      = errors.New("emi_due_already_paid")
)

// emiPayerBuildsDues says whether a payer's months still become what the
// friend owes. Declined, stopped and ended payers keep their past months and
// take no new ones.
func emiPayerBuildsDues(status string) bool {
	return status == models.EMIPayerPending || status == models.EMIPayerAccepted
}

// loadEMIPayerForPlan is the plan's payer, or nil when it has none.
func loadEMIPayerForPlan(db *gorm.DB, planID uint) (*models.EMIPlanPayer, error) {
	var payers []models.EMIPlanPayer
	if err := db.Where("plan_id = ?", planID).Limit(1).Find(&payers).Error; err != nil {
		return nil, err
	}
	if len(payers) == 0 {
		return nil, nil
	}
	return &payers[0], nil
}

// emiPayByDate is the day the friend pays one instalment by: the first date
// with the chosen day of month on or after the instalment's own date. A
// pay-by day earlier in the month than the instalment therefore lands in the
// following month, never before the card has billed.
func emiPayByDate(installmentDue string, payByDay int) string {
	due, err := parseAPIDate(installmentDue)
	if err != nil {
		return dateOnly(installmentDue)
	}
	candidate := clampDayToMonth(due.Year(), due.Month(), payByDay)
	if candidate.Before(due) {
		candidate = clampDayToMonth(due.Year(), due.Month()+1, payByDay)
	}
	return candidate.Format(apiDateLayout)
}

// emiDueAmount is what the friend pays for one month: what the card bills that
// month when they follow the card, else the monthly amount; plus the one-off
// extra on the payer's first month. billed is zero for a month the card no
// longer bills.
func emiDueAmount(payer models.EMIPlanPayer, seq, firstSeq int, billed models.Money) models.Money {
	amount := payer.MonthlyAmount
	if payer.FollowCard && billed.IsPositive() {
		amount = billed
	}
	if seq == firstSeq {
		amount += payer.FirstMonthExtra
	}
	return amount
}

// syncEMIPayerDues writes the payer's schedule from the plan's instalments.
//
// Scheduled instalments always get a due. Instalments the card has already
// billed get one only when the owner asked for them (includeBilled), and those
// are billed to the friend at once. Months not yet billed follow the payer's
// current terms; a month already billed is never rewritten.
func syncEMIPayerDues(tx *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, includeBilled bool) error {
	var existing []models.EMIPayerDue
	if err := tx.Where("payer_id = ?", payer.ID).Find(&existing).Error; err != nil {
		return err
	}
	dueByInstallment := make(map[uint]models.EMIPayerDue, len(existing))
	firstSeq := 0
	consider := func(seq int) {
		if firstSeq == 0 || seq < firstSeq {
			firstSeq = seq
		}
	}
	for _, due := range existing {
		if due.InstallmentID != nil {
			dueByInstallment[*due.InstallmentID] = due
		}
		consider(due.Seq)
	}
	// Months that outlived their instalment (the card plan was closed early)
	// follow new terms like any other month not yet owed.
	for _, due := range existing {
		if due.InstallmentID != nil || due.SplitBillID != nil || due.BillOn == nil {
			continue
		}
		changes := map[string]any{"pay_by": emiPayByDate(*due.BillOn, payer.PayByDay)}
		if !payer.FollowCard {
			// Following the card, the month keeps what the card was to bill.
			changes["amount"] = emiDueAmount(payer, due.Seq, firstSeq, 0)
		}
		if err := tx.Model(&models.EMIPayerDue{}).Where("id = ?", due.ID).
			Updates(changes).Error; err != nil {
			return err
		}
	}

	installments := append([]models.CardEMIInstallment(nil), plan.Installments...)
	sort.Slice(installments, func(i, j int) bool { return installments[i].Seq < installments[j].Seq })
	wanted := make([]models.CardEMIInstallment, 0, len(installments))
	for _, installment := range installments {
		_, has := dueByInstallment[installment.ID]
		if has || installment.Status == emiInstallmentScheduled || includeBilled {
			wanted = append(wanted, installment)
			consider(installment.Seq)
		}
	}

	for _, installment := range wanted {
		amount := emiDueAmount(payer, installment.Seq, firstSeq, installment.Amount)
		payBy := emiPayByDate(installment.DueDate, payer.PayByDay)

		due, has := dueByInstallment[installment.ID]
		if has {
			if due.SplitBillID != nil {
				continue
			}
			if installment.Status != emiInstallmentScheduled {
				// A month the card billed while nobody was paying it back (the
				// friend had declined or left at the time). It was the owner's
				// own spending then; it becomes the friend's only if asked.
				if !includeBilled {
					if err := deleteEMIPayerDues(tx, []uint{due.ID}); err != nil {
						return err
					}
					continue
				}
				due.Amount, due.PayBy = amount, payBy
				if err := tx.Model(&models.EMIPayerDue{}).Where("id = ?", due.ID).
					Updates(map[string]any{"amount": amount, "pay_by": payBy}).Error; err != nil {
					return err
				}
				if err := chargeBilledEMIInstallment(tx, plan, payer, &due, installment); err != nil {
					return err
				}
				continue
			}
			if due.Amount == amount && due.PayBy == payBy {
				continue
			}
			if err := tx.Model(&models.EMIPayerDue{}).Where("id = ?", due.ID).
				Updates(map[string]any{"amount": amount, "pay_by": payBy}).Error; err != nil {
				return err
			}
			continue
		}

		installmentID := installment.ID
		due = models.EMIPayerDue{
			PayerID: payer.ID, InstallmentID: &installmentID, Seq: installment.Seq,
			PayBy: payBy, Amount: amount,
		}
		if err := tx.Create(&due).Error; err != nil {
			return err
		}
		if installment.Status == emiInstallmentScheduled {
			continue
		}
		if err := chargeBilledEMIInstallment(tx, plan, payer, &due, installment); err != nil {
			return err
		}
	}
	return nil
}

// chargeBilledEMIInstallment makes a month the card has already billed the
// friend's: they owe it from today, and the entry it wrote stops being the
// owner's own spending. The entry also leaves any event it was filed under,
// because an event's total is the owner's spending on that occasion.
func chargeBilledEMIInstallment(tx *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, due *models.EMIPayerDue, installment models.CardEMIInstallment) error {
	if err := attachEMIPayerBill(tx, plan, payer, due, installment.DueDate); err != nil {
		return err
	}
	if installment.EntryID == nil {
		return nil
	}
	return tx.Model(&models.Entry{}).
		Where("id = ? AND user_id = ?", *installment.EntryID, plan.UserID).
		Updates(map[string]any{"purpose_type": friendEMIPurposeType, "event_id": nil}).Error
}

// billEMIPayerDue is the payer's half of billing an instalment: the month
// becomes a bill in the plan's group, paid by the owner and owed in full by
// the friend. It runs inside the transaction that writes the instalment's
// entry, so the entry, the due and the bill exist together or not at all.
//
// Safe to repeat: a due that already has its bill is left alone.
func billEMIPayerDue(tx *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, installment models.CardEMIInstallment) error {
	var dues []models.EMIPayerDue
	if err := tx.Where("installment_id = ?", installment.ID).Limit(1).Find(&dues).Error; err != nil {
		return err
	}
	var due models.EMIPayerDue
	if len(dues) > 0 {
		due = dues[0]
	} else {
		var firstSeq int
		if err := tx.Model(&models.EMIPayerDue{}).Where("payer_id = ?", payer.ID).
			Select("COALESCE(MIN(seq), 0)").Scan(&firstSeq).Error; err != nil {
			return err
		}
		if firstSeq == 0 || installment.Seq < firstSeq {
			firstSeq = installment.Seq
		}
		due = models.EMIPayerDue{
			PayerID: payer.ID, InstallmentID: &installment.ID, Seq: installment.Seq,
			PayBy:  emiPayByDate(installment.DueDate, payer.PayByDay),
			Amount: emiDueAmount(payer, installment.Seq, firstSeq, installment.Amount),
		}
		if err := tx.Create(&due).Error; err != nil {
			return err
		}
	}
	if due.SplitBillID != nil {
		return nil
	}
	return attachEMIPayerBill(tx, plan, payer, &due, installment.DueDate)
}

// attachEMIPayerBill writes the split bill for one due, dated the day it
// became owed, and links it.
func attachEMIPayerBill(tx *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, due *models.EMIPayerDue, date string) error {
	groupID := payer.GroupID
	bill := models.SplitBill{
		UserID:      plan.UserID,
		GroupID:     &groupID,
		Title:       plan.Title,
		TotalAmount: due.Amount,
		Currency:    normalizedSplitCurrency(plan.Currency),
		Date:        dateOnly(date),
		Notes:       emiDueLabelFor(*due, plan.TenureMonths),
		Category:    emiEntryCategory(plan.Category),
		Merchant:    plan.Merchant,
		Tag:         emiInstallmentTag,
	}
	if err := tx.Create(&bill).Error; err != nil {
		return err
	}
	participant := models.SplitParticipant{
		UserID:      plan.UserID,
		BillID:      bill.ID,
		FriendID:    payer.FriendID,
		ShareAmount: due.Amount,
		Direction:   splitDirectionFriendOwesUser,
	}
	if err := tx.Create(&participant).Error; err != nil {
		return err
	}
	due.SplitBillID = &bill.ID
	return tx.Model(&models.EMIPayerDue{}).Where("id = ?", due.ID).
		Update("split_bill_id", bill.ID).Error
}

// emiDueLabel is "EMI 2 of 6".
func emiDueLabel(seq, tenure int) string {
	return "EMI " + strconv.Itoa(seq) + " of " + strconv.Itoa(tenure)
}

// emiDueLabelFor names a due: "EMI 2 of 6", or "EMI 3 to 6 of 6" for the rest
// of the plan asked for at once.
func emiDueLabelFor(due models.EMIPayerDue, tenure int) string {
	if due.LastSeq != nil && *due.LastSeq > due.Seq {
		return fmt.Sprintf("EMI %d to %d of %d", due.Seq, *due.LastSeq, tenure)
	}
	return emiDueLabel(due.Seq, tenure)
}

// deleteEMIPayerDues removes dues and, first, the reminders that hang off
// them. Child rows go first in code: the schema cascades, but nothing here
// leans on that. Whatever those reminders were still asking — the friend's
// "due soon", the owner's nudge suggestion — is marked done before the rows
// that lead to it are gone.
func deleteEMIPayerDues(tx *gorm.DB, dueIDs []uint) error {
	if len(dueIDs) == 0 {
		return nil
	}
	if err := undoEMIOffsetsForDues(tx, dueIDs); err != nil {
		return err
	}
	if err := detachEMIOffsetsFromDues(tx, dueIDs); err != nil {
		return err
	}
	if err := resolveEMIDueNotifications(tx, dueIDs, nil); err != nil {
		return err
	}
	if err := tx.Where("due_id IN ?", dueIDs).Delete(&models.EMIPayerReminder{}).Error; err != nil {
		return err
	}
	return tx.Where("id IN ?", dueIDs).Delete(&models.EMIPayerDue{}).Error
}

// deleteUnbilledEMIPayerDues drops the months that never became a bill, for a
// payer who declined, left or was removed.
//
// Months kept after the card plan was closed stay, out of sight (see
// buildEMIDueViews) and with their reminders cleared: their instalments are
// gone, so nothing could write them again if the friend is asked once more
// after a mistaken "not mine".
func deleteUnbilledEMIPayerDues(tx *gorm.DB, payerID uint) error {
	var dues []models.EMIPayerDue
	if err := tx.Where("payer_id = ? AND split_bill_id IS NULL", payerID).Find(&dues).Error; err != nil {
		return err
	}
	var gone, kept []uint
	for _, due := range dues {
		if due.BillOn != nil {
			kept = append(kept, due.ID)
		} else {
			gone = append(gone, due.ID)
		}
	}
	if len(kept) > 0 {
		if err := undoEMIOffsetsForDues(tx, kept); err != nil {
			return err
		}
		if err := tx.Where("due_id IN ?", kept).Delete(&models.EMIPayerReminder{}).Error; err != nil {
			return err
		}
	}
	return deleteEMIPayerDues(tx, gone)
}

// What becomes of a friend's months when the owner closes the card plan early
// (decision D6: the owner is asked each time, "keep" being the default).
const (
	// The friend pays month by month as before.
	emiForecloseKeepSchedule = "keep"
	// The months still to come become one amount, owed now.
	emiForecloseAskForRest = "ask_now"
)

// emiRestPayByDays is how long a friend asked for the rest at once has to pay.
const emiRestPayByDays = 7

// keepEMIPayerDuesWithoutInstallments lets the friend's months outlive the
// instalments they hang on. Amounts and pay-by dates stay exactly as they
// were; each month becomes owed on the day its instalment would have billed
// (see billKeptEMIPayerDues).
func keepEMIPayerDuesWithoutInstallments(tx *gorm.DB, installments []models.CardEMIInstallment) error {
	for _, installment := range installments {
		if err := tx.Model(&models.EMIPayerDue{}).
			Where("installment_id = ? AND split_bill_id IS NULL", installment.ID).
			Updates(map[string]any{"installment_id": nil, "bill_on": dateOnly(installment.DueDate)}).Error; err != nil {
			return err
		}
	}
	return nil
}

// askForRestOfEMI turns the friend's months not yet billed into one amount
// they owe from today. One due rather than several, so it brings one set of
// reminders. Nil when there was no month left to ask for.
func askForRestOfEMI(tx *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, installmentIDs []uint, today string) (*models.EMIPayerDue, error) {
	if len(installmentIDs) == 0 {
		return nil, nil
	}
	var dues []models.EMIPayerDue
	if err := tx.Where("payer_id = ? AND installment_id IN ? AND split_bill_id IS NULL", payer.ID, installmentIDs).
		Order("seq ASC").Find(&dues).Error; err != nil {
		return nil, err
	}
	if len(dues) == 0 {
		return nil, nil
	}
	from, err := parseAPIDate(today)
	if err != nil {
		return nil, err
	}
	rest := models.EMIPayerDue{
		PayerID: payer.ID, Seq: dues[0].Seq, BillOn: &today,
		PayBy: from.AddDate(0, 0, emiRestPayByDays).Format(apiDateLayout),
	}
	ids := make([]uint, 0, len(dues))
	for _, due := range dues {
		rest.Amount += due.Amount
		ids = append(ids, due.ID)
	}
	if len(dues) > 1 {
		last := dues[len(dues)-1].Seq
		rest.LastSeq = &last
	}
	if err := deleteEMIPayerDues(tx, ids); err != nil {
		return nil, err
	}
	if err := tx.Create(&rest).Error; err != nil {
		return nil, err
	}
	return &rest, attachEMIPayerBill(tx, plan, payer, &rest, today)
}

// billKeptEMIPayerDues makes the kept months whose day has come money the
// friend owes. There is no card entry to write: the card was paid off when the
// plan was closed. It fills in SplitBillID on the dues it was given.
//
// Each month is claimed with a guarded update first, so two sweeps at once
// cannot write two bills for it.
func billKeptEMIPayerDues(db *gorm.DB, payer models.EMIPlanPayer, dues []models.EMIPayerDue, today string) error {
	var plan *models.CardEMIPlan
	for index := range dues {
		due := &dues[index]
		if due.SplitBillID != nil || due.BillOn == nil || *due.BillOn > today {
			continue
		}
		if plan == nil {
			plan = &models.CardEMIPlan{}
			if err := db.First(plan, payer.PlanID).Error; err != nil {
				return err
			}
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			claim := tx.Model(&models.EMIPayerDue{}).
				Where("id = ? AND split_bill_id IS NULL", due.ID).
				Update("updated_at", time.Now())
			if claim.Error != nil || claim.RowsAffected == 0 {
				return claim.Error
			}
			return attachEMIPayerBill(tx, *plan, payer, due, *due.BillOn)
		}); err != nil {
			due.SplitBillID = nil
			return err
		}
	}
	return nil
}

// deleteEMIPayerDuesForInstallments clears the dues of instalments that are
// being removed (a foreclosed plan drops its scheduled ones). Those months
// were never billed, so there is no bill to take with them.
func deleteEMIPayerDuesForInstallments(tx *gorm.DB, installmentIDs []uint) error {
	if len(installmentIDs) == 0 {
		return nil
	}
	var dueIDs []uint
	if err := tx.Model(&models.EMIPayerDue{}).
		Where("installment_id IN ? AND split_bill_id IS NULL", installmentIDs).
		Pluck("id", &dueIDs).Error; err != nil {
		return err
	}
	return deleteEMIPayerDues(tx, dueIDs)
}

// endEMIPayer is the owner removing the payer: months not yet billed go back
// to being the owner's own, months already billed stay as they were.
func endEMIPayer(tx *gorm.DB, payer *models.EMIPlanPayer) error {
	// Before the dues go: the reminders that lead to them cannot be found
	// afterwards.
	if err := resolveEMIPayerNotifications(tx, *payer); err != nil {
		return err
	}
	if err := deleteUnbilledEMIPayerDues(tx, payer.ID); err != nil {
		return err
	}
	changes := map[string]any{"status": models.EMIPayerEnded}
	if payer.Status == models.EMIPayerDeclined {
		// RespondedAt on an ended payer means they had said yes, which is what
		// keeps the money they still owe on their own list. A "not mine" is
		// not that.
		payer.RespondedAt = nil
		changes["responded_at"] = nil
	}
	payer.Status = models.EMIPayerEnded
	return tx.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
		Updates(changes).Error
}

// removeEMIPayerForDeletedPlan clears everything a payer holds ahead of its
// plan being deleted.
//
// Months nobody has paid are removed from what the friend owes. A month with
// money against it keeps its bill — cut down to what was paid when it was only
// part paid — so the settlements already in the group still have something to
// stand against and the paid history stays readable there.
func removeEMIPayerForDeletedPlan(tx *gorm.DB, payer models.EMIPlanPayer) error {
	var dues []models.EMIPayerDue
	if err := tx.Where("payer_id = ?", payer.ID).Order("seq ASC").Find(&dues).Error; err != nil {
		return err
	}
	dueIDs := make([]uint, 0, len(dues))
	for _, due := range dues {
		dueIDs = append(dueIDs, due.ID)
	}
	// Before counting what was paid: an adjustment on a month that will never
	// be billed is not a payment of the months that were.
	if err := undoEMIOffsetsForDues(tx, dueIDs); err != nil {
		return err
	}
	progress, err := loadEMIPayerProgress(tx, payer, dues)
	if err != nil {
		return err
	}

	for _, due := range dues {
		if due.SplitBillID == nil {
			continue
		}
		covered := progress[due.ID].Paid + progress[due.ID].Pending
		switch {
		case covered >= due.Amount:
			// Paid in full: the bill is the record of it.
		case covered > 0:
			if err := tx.Model(&models.SplitBill{}).Where("id = ?", *due.SplitBillID).
				Update("total_amount", covered).Error; err != nil {
				return err
			}
			if err := tx.Model(&models.SplitParticipant{}).Where("bill_id = ?", *due.SplitBillID).
				Update("share_amount", covered).Error; err != nil {
				return err
			}
		default:
			if err := tx.Where("bill_id = ?", *due.SplitBillID).
				Delete(&models.SplitParticipant{}).Error; err != nil {
				return err
			}
			if err := tx.Where("id = ?", *due.SplitBillID).
				Delete(&models.SplitBill{}).Error; err != nil {
				return err
			}
		}
	}
	if err := deleteEMIPayerDues(tx, dueIDs); err != nil {
		return err
	}
	return tx.Where("id = ?", payer.ID).Delete(&models.EMIPlanPayer{}).Error
}

// emiDueProgress is how much of one month the group's settlements cover.
type emiDueProgress struct {
	// Covered by payments both sides agree on.
	Paid models.Money
	// Covered by payments still waiting on Confirm / Deny.
	Pending models.Money
	// The day the agreed payments finished covering the month.
	PaidOn string
	// The first waiting payment that reaches this month.
	PendingSettlement *models.SplitSettlement
	// The part of Paid that was set against the other person's EMI.
	Adjustments []emiDueAdjustment
}

// loadEMIPayerProgress applies the group's settlements to the dues, oldest
// month first.
//
// The group holds only this plan, so every payment in it from the friend to
// the owner is a payment of this schedule — whichever side recorded it, and
// whether it came from the EMI screen or the group's own settle-up. Agreed
// payments are applied before waiting ones, so a month reads "paid" as soon as
// agreed money covers it. Denied payments never count. A payment the other way
// (the owner handing money back) takes from the earliest payments first.
func loadEMIPayerProgress(db *gorm.DB, payer models.EMIPlanPayer, dues []models.EMIPayerDue) (map[uint]emiDueProgress, error) {
	progress := make(map[uint]emiDueProgress, len(dues))
	if len(dues) == 0 {
		return progress, nil
	}

	var settlements []models.SplitSettlement
	if err := db.Where("group_id = ?", payer.GroupID).
		Order("date ASC, created_at ASC, id ASC").
		Find(&settlements).Error; err != nil {
		return nil, err
	}

	type payment struct {
		settlement models.SplitSettlement
		left       models.Money
		pending    bool
	}
	var agreed, waiting []*payment
	reversed := models.Money(0)
	for _, settlement := range settlements {
		status := settlementStatusOrDefault(settlement.Status)
		if status == models.SplitSettlementDenied {
			continue
		}
		fromOwner := settlement.UserID == payer.UserID
		towardsOwner := (fromOwner && settlement.Direction == settlementDirectionFriendPaidUser) ||
			(!fromOwner && settlement.Direction == settlementDirectionUserPaidFriend)
		if !towardsOwner {
			reversed += settlement.Amount
			continue
		}
		item := &payment{settlement: settlement, left: settlement.Amount, pending: status == models.SplitSettlementPending}
		if item.pending {
			waiting = append(waiting, item)
		} else {
			agreed = append(agreed, item)
		}
	}
	queue := append(agreed, waiting...)
	for _, item := range queue {
		if reversed <= 0 {
			break
		}
		taken := item.left
		if taken > reversed {
			taken = reversed
		}
		item.left -= taken
		reversed -= taken
	}

	ordered := append([]models.EMIPayerDue(nil), dues...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	cursor := 0
	for _, due := range ordered {
		state := emiDueProgress{}
		need := due.Amount
		for need > 0 && cursor < len(queue) {
			item := queue[cursor]
			if item.left <= 0 {
				cursor++
				continue
			}
			taken := item.left
			if taken > need {
				taken = need
			}
			item.left -= taken
			need -= taken
			if item.pending {
				state.Pending += taken
				if state.PendingSettlement == nil {
					settlement := item.settlement
					state.PendingSettlement = &settlement
				}
			} else {
				state.Paid += taken
				if item.settlement.EMIOffsetID != nil {
					state.Adjustments = append(state.Adjustments,
						emiDueAdjustment{OffsetID: *item.settlement.EMIOffsetID, Amount: taken})
				}
				if need == 0 {
					state.PaidOn = item.settlement.Date
				}
			}
		}
		progress[due.ID] = state
	}
	return progress, nil
}

// emiDueState reads one month's standing on a given day (YYYY-MM-DD, India).
func emiDueState(due models.EMIPayerDue, progress emiDueProgress, today string) string {
	switch {
	case progress.Paid >= due.Amount:
		return emiDuePaid
	case progress.Paid+progress.Pending >= due.Amount:
		return emiDueClaimed
	case today < due.PayBy:
		return emiDueUpcoming
	case today == due.PayBy:
		return emiDueToday
	default:
		return emiDueOverdue
	}
}

// emiDueCovered says the month needs nothing more from the friend right now:
// it is paid, or they say it is and the owner has not answered.
func emiDueCovered(state string) bool {
	return state == emiDuePaid || state == emiDueClaimed
}

// indiaToday is today's date where reminder days are counted.
func indiaToday(now time.Time) string {
	return now.In(indiaLocation()).Format(apiDateLayout)
}

// How the app can reach the friend, for the owner's screen.
const (
	emiReachOK               = "ok"
	emiReachNotOnFinnri      = "not_on_finnri"
	emiReachNotAccepted      = "not_accepted"
	emiReachDeclined         = "declined"
	emiReachRemindersOff     = "reminders_off"
	emiReachNotificationsOff = "notifications_off"
	emiReachStopped          = "stopped"
	emiReachEnded            = "ended"
)

// emiPayerReach says whether Finnri's own reminders can get to the friend, and
// if not, why. Anything other than "ok" is a case where the owner is offered
// the WhatsApp nudge instead.
func emiPayerReach(db *gorm.DB, payer models.EMIPlanPayer) string {
	switch payer.Status {
	case models.EMIPayerDeclined:
		return emiReachDeclined
	case models.EMIPayerStopped:
		return emiReachStopped
	case models.EMIPayerEnded:
		return emiReachEnded
	}
	if payer.CounterpartyUserID == nil {
		return emiReachNotOnFinnri
	}
	if payer.Status != models.EMIPayerAccepted {
		return emiReachNotAccepted
	}
	if payer.RemindersMuted {
		return emiReachRemindersOff
	}
	var devices int64
	if err := db.Model(&models.PushDevice{}).
		Where("user_id = ? AND active = ?", *payer.CounterpartyUserID, true).
		Count(&devices).Error; err != nil || devices == 0 {
		return emiReachNotificationsOff
	}
	return emiReachOK
}

type emiReminderView struct {
	Stage  string    `json:"stage"`
	SentAt time.Time `json:"sent_at"`
	// Seen: the friend opened the reminder, or opened the EMI screen after it
	// was sent.
	Seen bool `json:"seen"`
}

type emiPendingSettlementView struct {
	ID          uint         `json:"id"`
	Amount      models.Money `json:"amount"`
	PaymentMode string       `json:"payment_mode"`
	Date        string       `json:"date"`
	// Whether the reader recorded it. The other side is the one who answers.
	RecordedByViewer bool `json:"recorded_by_viewer"`
	ViewerCanRespond bool `json:"viewer_can_respond"`
}

// emiPayerDueView is one month, for either side.
type emiPayerDueView struct {
	ID uint `json:"id"`
	// Zero for a month the card no longer bills.
	InstallmentID uint `json:"installment_id"`
	Seq           int  `json:"seq"`
	// Set when the amount covers several months: seq to last_seq.
	LastSeq int          `json:"last_seq,omitempty"`
	Label   string       `json:"label"`
	PayBy   string       `json:"pay_by"`
	Amount  models.Money `json:"amount"`
	// Billed: the card has charged this month, so the amount is in the group.
	Billed        bool         `json:"billed"`
	SplitBillID   *uint        `json:"split_bill_id,omitempty"`
	State         string       `json:"state"`
	PaidAmount    models.Money `json:"paid_amount"`
	PendingAmount models.Money `json:"pending_amount"`
	PaidOn        string       `json:"paid_on,omitempty"`
	DaysOverdue   int          `json:"days_overdue,omitempty"`

	PendingSettlement *emiPendingSettlementView `json:"pending_settlement,omitempty"`
	// What was set against the reader's or the friend's own EMI. Already
	// inside paid_amount.
	Adjustments []emiDueAdjustmentView `json:"adjustments,omitempty"`

	// The owner's side only: what was sent to the friend, and the nudges.
	LastReminder     *emiReminderView `json:"last_reminder,omitempty"`
	RemindersSent    int              `json:"reminders_sent,omitempty"`
	NudgeSuggestedAt *time.Time       `json:"nudge_suggested_at,omitempty"`
	NudgedAt         *time.Time       `json:"nudged_at,omitempty"`
}

type emiPayerTotals struct {
	// Every month on the schedule.
	TotalAmount models.Money `json:"total_amount"`
	// Covered by agreed payments, and by payments waiting on an answer.
	PaidAmount    models.Money `json:"paid_amount"`
	PendingAmount models.Money `json:"pending_amount"`
	// Billed by the card and not yet covered: what is owed today.
	OwedAmount models.Money `json:"owed_amount"`
}

// emiPayerView is the payer as the plan's owner sees it.
type emiPayerView struct {
	ID                 uint         `json:"id"`
	PlanID             uint         `json:"plan_id"`
	GroupID            uint         `json:"group_id"`
	FriendID           uint         `json:"friend_id"`
	FriendName         string       `json:"friend_name"`
	FriendPhone        string       `json:"friend_phone,omitempty"`
	CounterpartyUserID *uint        `json:"counterparty_user_id,omitempty"`
	Status             string       `json:"status"`
	MonthlyAmount      models.Money `json:"monthly_amount"`
	FirstMonthExtra    models.Money `json:"first_month_extra"`
	PayByDay           int          `json:"pay_by_day"`
	FollowCard         bool         `json:"follow_card"`
	RequestedAt        *time.Time   `json:"requested_at,omitempty"`
	RespondedAt        *time.Time   `json:"responded_at,omitempty"`
	RemindersMuted     bool         `json:"reminders_muted"`
	LastViewedAt       *time.Time   `json:"last_viewed_at,omitempty"`
	// Reach is "ok" when Finnri's own reminders get to the friend; anything
	// else is why they do not.
	Reach string `json:"reach"`
	// The group's invite link, for a friend who is not on Finnri yet.
	InviteURL      string `json:"invite_url,omitempty"`
	InviteDeepLink string `json:"invite_deep_link,omitempty"`
	emiPayerTotals
	Dues []emiPayerDueView `json:"dues"`
}

// emiRequestView is the same arrangement as the friend sees it. It carries the
// title, the amounts, the dates and the owner's name — never the card, the
// bank, the limit or anything else of the owner's.
type emiRequestView struct {
	ID        uint   `json:"id"`
	Title     string `json:"title"`
	Merchant  string `json:"merchant,omitempty"`
	OwnerName string `json:"owner_name"`
	GroupID   uint   `json:"group_id"`
	// The reader's own friend row for the owner, once they have accepted.
	OwnerFriendID   uint         `json:"owner_friend_id,omitempty"`
	Status          string       `json:"status"`
	Currency        string       `json:"currency"`
	MonthlyAmount   models.Money `json:"monthly_amount"`
	FirstMonthExtra models.Money `json:"first_month_extra"`
	PayByDay        int          `json:"pay_by_day"`
	// The months differ by a little, so MonthlyAmount reads "about".
	AmountVaries   bool       `json:"amount_varies"`
	TenureMonths   int        `json:"tenure_months"`
	RemindersMuted bool       `json:"reminders_muted"`
	RequestedAt    *time.Time `json:"requested_at,omitempty"`
	RespondedAt    *time.Time `json:"responded_at,omitempty"`
	emiPayerTotals
	Dues []emiPayerDueView `json:"dues"`
}

// buildEMIDueViews turns a payer's dues into what a screen shows. viewerID is
// who is reading; reminder and nudge details are only filled for the owner.
func buildEMIDueViews(db *gorm.DB, payer models.EMIPlanPayer, tenure int, viewerID uint, now time.Time) ([]emiPayerDueView, emiPayerTotals, error) {
	query := db.Where("payer_id = ?", payer.ID)
	if !emiPayerBuildsDues(payer.Status) {
		// Months kept in case the friend is asked again are nobody's to pay now.
		query = query.Where("split_bill_id IS NOT NULL")
	}
	var dues []models.EMIPayerDue
	if err := query.Order("seq ASC").Find(&dues).Error; err != nil {
		return nil, emiPayerTotals{}, err
	}
	views := make([]emiPayerDueView, 0, len(dues))
	totals := emiPayerTotals{}
	if len(dues) == 0 {
		return views, totals, nil
	}
	progress, err := loadEMIPayerProgress(db, payer, dues)
	if err != nil {
		return nil, emiPayerTotals{}, err
	}

	adjustments, err := emiDueAdjustmentViews(db, payer, progress)
	if err != nil {
		return nil, emiPayerTotals{}, err
	}

	forOwner := viewerID == payer.UserID
	remindersByDue := map[uint][]models.EMIPayerReminder{}
	notificationRead := map[uint]bool{}
	if forOwner {
		dueIDs := make([]uint, 0, len(dues))
		for _, due := range dues {
			dueIDs = append(dueIDs, due.ID)
		}
		var reminders []models.EMIPayerReminder
		if err := db.Where("due_id IN ?", dueIDs).Order("created_at ASC, id ASC").
			Find(&reminders).Error; err != nil {
			return nil, emiPayerTotals{}, err
		}
		notificationIDs := make([]uint, 0, len(reminders))
		for _, reminder := range reminders {
			remindersByDue[reminder.DueID] = append(remindersByDue[reminder.DueID], reminder)
			if reminder.NotificationID != nil {
				notificationIDs = append(notificationIDs, *reminder.NotificationID)
			}
		}
		if len(notificationIDs) > 0 {
			var read []uint
			if err := db.Model(&models.Notification{}).
				Where("id IN ? AND read_at IS NOT NULL", notificationIDs).
				Pluck("id", &read).Error; err != nil {
				return nil, emiPayerTotals{}, err
			}
			for _, id := range read {
				notificationRead[id] = true
			}
		}
	}

	today := indiaToday(now)
	for _, due := range dues {
		state := progress[due.ID]
		view := emiPayerDueView{
			ID: due.ID, Seq: due.Seq,
			Label: emiDueLabelFor(due, tenure), PayBy: due.PayBy, Amount: due.Amount,
			Billed: due.SplitBillID != nil, SplitBillID: due.SplitBillID,
			State:      emiDueState(due, state, today),
			PaidAmount: state.Paid, PendingAmount: state.Pending, PaidOn: state.PaidOn,
			Adjustments: adjustments[due.ID],
		}
		if due.InstallmentID != nil {
			view.InstallmentID = *due.InstallmentID
		}
		if due.LastSeq != nil {
			view.LastSeq = *due.LastSeq
		}
		if view.State == emiDueOverdue {
			view.DaysOverdue = daysBetween(due.PayBy, today)
		}
		if state.PendingSettlement != nil {
			settlement := state.PendingSettlement
			view.PendingSettlement = &emiPendingSettlementView{
				ID: settlement.ID, Amount: settlement.Amount,
				PaymentMode: settlement.PaymentMode, Date: settlement.Date,
				RecordedByViewer: settlement.UserID == viewerID,
				ViewerCanRespond: settlement.CounterpartyUserID != nil && *settlement.CounterpartyUserID == viewerID,
			}
		}
		if forOwner {
			view.NudgedAt = due.NudgedAt
			for _, reminder := range remindersByDue[due.ID] {
				if reminder.Stage == models.EMIReminderNudgeSuggested {
					sentAt := reminder.CreatedAt
					view.NudgeSuggestedAt = &sentAt
					continue
				}
				view.RemindersSent++
				view.LastReminder = &emiReminderView{
					Stage: reminder.Stage, SentAt: reminder.CreatedAt,
					Seen: emiReminderSeen(payer, reminder, notificationRead),
				}
			}
		}

		totals.TotalAmount += due.Amount
		totals.PaidAmount += state.Paid
		totals.PendingAmount += state.Pending
		if view.Billed {
			if open := due.Amount - state.Paid - state.Pending; open > 0 {
				totals.OwedAmount += open
			}
		}
		views = append(views, view)
	}
	return views, totals, nil
}

// emiReminderSeen is the "seen" check: the friend opened the reminder's row,
// or opened the EMI screen after it was sent.
func emiReminderSeen(payer models.EMIPlanPayer, reminder models.EMIPayerReminder, notificationRead map[uint]bool) bool {
	if reminder.NotificationID != nil && notificationRead[*reminder.NotificationID] {
		return true
	}
	return payer.LastViewedAt != nil && payer.LastViewedAt.After(reminder.CreatedAt)
}

// buildEMIPayerView is the payer block on the owner's plan response.
//
// renewInvite is for the plan's own screen, which sends the invite link as it
// is. A list only shows the EMI, so it must not renew the link: opening the
// Splits tab would keep it alive past its three days.
func buildEMIPayerView(db *gorm.DB, plan models.CardEMIPlan, payer models.EMIPlanPayer, webBaseURL string, renewInvite bool, now time.Time) (emiPayerView, error) {
	dues, totals, err := buildEMIDueViews(db, payer, plan.TenureMonths, payer.UserID, now)
	if err != nil {
		return emiPayerView{}, err
	}
	view := emiPayerView{
		ID: payer.ID, PlanID: payer.PlanID, GroupID: payer.GroupID, FriendID: payer.FriendID,
		CounterpartyUserID: payer.CounterpartyUserID, Status: payer.Status,
		MonthlyAmount: payer.MonthlyAmount, FirstMonthExtra: payer.FirstMonthExtra,
		PayByDay: payer.PayByDay, FollowCard: payer.FollowCard, RequestedAt: payer.RequestedAt, RespondedAt: payer.RespondedAt,
		RemindersMuted: payer.RemindersMuted, LastViewedAt: payer.LastViewedAt,
		Reach: emiPayerReach(db, payer), emiPayerTotals: totals, Dues: dues,
	}
	var friend models.SplitFriend
	if err := db.Where("id = ?", payer.FriendID).Limit(1).Find(&friend).Error; err != nil {
		return emiPayerView{}, err
	}
	view.FriendName = fallbackSplitFriendName(friend)
	view.FriendPhone = strings.TrimSpace(friend.Phone)

	if payer.CounterpartyUserID == nil && emiPayerBuildsDues(payer.Status) {
		var invite models.SplitGroupInvite
		if err := db.Where("user_id = ? AND group_id = ? AND status = ?", payer.UserID, payer.GroupID, "active").
			Order("created_at desc, id desc").Limit(1).Find(&invite).Error; err != nil {
			return emiPayerView{}, err
		}
		if invite.ID != 0 && renewInvite {
			var err error
			if invite, err = shareableSplitGroupInvite(db, payer.UserID, payer.GroupID, now); err != nil {
				return emiPayerView{}, err
			}
		}
		if invite.ID != 0 && !splitGroupInviteExpired(invite, now) {
			view.InviteURL = splitInviteURL(webBaseURL, invite.Token)
			view.InviteDeepLink = splitInviteDeepLink(invite.Token)
		}
	}
	return view, nil
}

// buildEMIRequestView is the arrangement as its payer sees it.
func buildEMIRequestView(db *gorm.DB, payer models.EMIPlanPayer, viewerID uint, now time.Time) (emiRequestView, error) {
	var plan models.CardEMIPlan
	if err := db.Where("id = ?", payer.PlanID).First(&plan).Error; err != nil {
		return emiRequestView{}, err
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return emiRequestView{}, err
	}
	dues, totals, err := buildEMIDueViews(db, payer, plan.TenureMonths, viewerID, now)
	if err != nil {
		return emiRequestView{}, err
	}
	view := emiRequestView{
		ID: payer.ID, Title: plan.Title, Merchant: plan.Merchant,
		OwnerName: displayNameForUser(owner), GroupID: payer.GroupID, Status: payer.Status,
		Currency: normalizedSplitCurrency(plan.Currency), MonthlyAmount: payer.MonthlyAmount,
		FirstMonthExtra: payer.FirstMonthExtra, PayByDay: payer.PayByDay, AmountVaries: payer.FollowCard,
		TenureMonths: plan.TenureMonths, RemindersMuted: payer.RemindersMuted,
		RequestedAt: payer.RequestedAt, RespondedAt: payer.RespondedAt,
		emiPayerTotals: totals, Dues: dues,
	}
	if ownerFriendID, err := emiPayerOwnerFriendID(db, payer, viewerID); err == nil {
		view.OwnerFriendID = ownerFriendID
	}
	return view, nil
}

// emiPayerOwnerFriendID is the payer's own friend row for the plan's owner:
// the row their side of a settlement has to name. Zero until they are in the
// group, which is what accepting does.
func emiPayerOwnerFriendID(db *gorm.DB, payer models.EMIPlanPayer, payerUserID uint) (uint, error) {
	var links []models.SplitGroupMemberLink
	if err := db.Where("group_id = ? AND user_id = ? AND slot = ?",
		payer.GroupID, payerUserID, models.SplitGroupDefaultSplitOwnerSlot).
		Limit(1).Find(&links).Error; err != nil {
		return 0, err
	}
	if len(links) == 0 {
		return 0, nil
	}
	return links[0].FriendID, nil
}

// emiPayerGroupName names the plan's group: "Phone for mom · EMI".
func emiPayerGroupName(plan models.CardEMIPlan) string {
	title := strings.TrimSpace(plan.Title)
	if title == "" {
		title = "Card EMI"
	}
	return fmt.Sprintf("%s · EMI", title)
}

// splitBillIsEMIDue says whether a split bill is one month of a friend's EMI.
// Those are written and removed with their due, so the ordinary bill editor
// must not change them on its own.
func splitBillIsEMIDue(db *gorm.DB, billID uint) (bool, error) {
	var count int64
	err := db.Model(&models.EMIPayerDue{}).Where("split_bill_id = ?", billID).Count(&count).Error
	return count > 0, err
}

// errSplitGroupHoldsEMI stops an ordinary bill being put in a plan's group.
// Every payment in that group is read as a payment of the plan's months (see
// loadEMIPayerProgress), so a dinner split added beside them would have its
// settle-up close EMI months, and the EMI's payments would look like they
// cleared the dinner.
var errSplitGroupHoldsEMI = errors.New("split_group_holds_emi")

// splitGroupHoldsEMI says whether a group is the home of a friend's EMI: a
// payer who is still being asked or has accepted, or any payer that still has
// months on record there.
func splitGroupHoldsEMI(db *gorm.DB, groupID uint) (bool, error) {
	var payers []models.EMIPlanPayer
	if err := db.Where("group_id = ?", groupID).Find(&payers).Error; err != nil {
		return false, err
	}
	for _, payer := range payers {
		if emiPayerBuildsDues(payer.Status) {
			return true, nil
		}
		var dues int64
		if err := db.Model(&models.EMIPayerDue{}).Where("payer_id = ?", payer.ID).
			Count(&dues).Error; err != nil {
			return false, err
		}
		if dues > 0 {
			return true, nil
		}
	}
	return false, nil
}

// emiGroupPayerAwaitingAccount is the friend an EMI's group was made for, while
// they are still being asked and no account stands behind them. Nil when there
// is no such friend, or when they also share money with the owner outside this
// group: a link can be passed on, and it must not open that.
func emiGroupPayerAwaitingAccount(tx *gorm.DB, ownerID, groupID uint) (*models.SplitFriend, error) {
	var friends []models.SplitFriend
	if err := tx.Where("user_id = ? AND archived = ? AND linked_user_id IS NULL", ownerID, false).
		Where("id IN (?)", tx.Model(&models.EMIPlanPayer{}).Select("friend_id").
			Where("user_id = ? AND group_id = ? AND status = ? AND counterparty_user_id IS NULL",
				ownerID, groupID, models.EMIPayerPending)).
		Where("id IN (?)", tx.Model(&models.SplitGroupMember{}).Select("friend_id").
			Where("group_id = ?", groupID)).
		Order("id ASC").Limit(1).Find(&friends).Error; err != nil {
		return nil, err
	}
	if len(friends) == 0 {
		return nil, nil
	}
	outside, err := splitFriendHasHistoryOutsideGroup(tx, friends[0].ID, groupID)
	if err != nil || outside {
		return nil, err
	}
	return &friends[0], nil
}

// markSplitGroupsHoldingEMI sets HoldsEMI on each group, by the same rule as
// splitGroupHoldsEMI, in two queries for the whole list.
func markSplitGroupsHoldingEMI(db *gorm.DB, groups []models.SplitGroup) error {
	if len(groups) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(groups))
	for _, group := range groups {
		ids = append(ids, group.ID)
	}
	var payers []models.EMIPlanPayer
	if err := db.Where("group_id IN ?", ids).Find(&payers).Error; err != nil {
		return err
	}
	holds := map[uint]bool{}
	groupOfPayer := map[uint]uint{}
	var askDues []uint
	for _, payer := range payers {
		if emiPayerBuildsDues(payer.Status) {
			holds[payer.GroupID] = true
			continue
		}
		groupOfPayer[payer.ID] = payer.GroupID
		askDues = append(askDues, payer.ID)
	}
	if len(askDues) > 0 {
		var withDues []uint
		if err := db.Model(&models.EMIPayerDue{}).Where("payer_id IN ?", askDues).
			Distinct().Pluck("payer_id", &withDues).Error; err != nil {
			return err
		}
		for _, payerID := range withDues {
			holds[groupOfPayer[payerID]] = true
		}
	}
	for index := range groups {
		groups[index].HoldsEMI = holds[groups[index].ID]
	}
	return nil
}

func respondSplitGroupHoldsEMI(c *gin.Context) {
	c.JSON(http.StatusConflict, gin.H{
		"error":   errSplitGroupHoldsEMI.Error(),
		"message": "This group is for one EMI. Add other bills to a different group.",
	})
}

// refuseBillInEMIGroup answers the request itself when the group a new bill
// names is a plan's group. It reports whether it answered.
func refuseBillInEMIGroup(c *gin.Context, groupID *uint) bool {
	if groupID == nil {
		return false
	}
	holds, err := splitGroupHoldsEMI(database.DB, *groupID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_group_lookup_failed"}, "split_group_lookup_failed", err)
		return true
	}
	if holds {
		respondSplitGroupHoldsEMI(c)
	}
	return holds
}
