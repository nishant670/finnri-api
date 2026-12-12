package http

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
Recurring payments, in one place.

Every kind — subscription, loan EMI, investment, bill — is a Subscription row
on the same schedule machinery (autopay occurrences, reminders, instalment
counts). This file adds what the Recurring tab needs on top: each item's
schedule in plain figures, and an overview that also lists the card EMI plans,
which stay their own system because statements and card limits depend on them
and are shown read-only.
*/

// recurringSchedule is an item's schedule worked out for display. Loan figures
// appear only when the user gave what they need.
type recurringSchedule struct {
	// MonthlyEquivalent puts weekly, quarterly and yearly payments on one
	// scale, so the tab can total what a month commits.
	MonthlyEquivalent models.Money `json:"monthly_equivalent"`

	// Instalment-limited schedules (loans) only.
	TotalInstalments     int    `json:"total_instalments,omitempty"`
	InstalmentsPaid      int    `json:"instalments_paid,omitempty"`
	RemainingInstalments int    `json:"remaining_instalments,omitempty"`
	EndDate              string `json:"end_date,omitempty"`
	Completed            bool   `json:"completed,omitempty"`

	AmountPaid           *models.Money `json:"amount_paid,omitempty"`
	OutstandingPrincipal *models.Money `json:"outstanding_principal,omitempty"`
	TotalInterest        *models.Money `json:"total_interest,omitempty"`

	// Loans: "entered" when OutstandingPrincipal comes from the figure the
	// user typed from their lender (rolled forward with EMIs confirmed
	// since), "worked_out" when it comes from principal, rate and EMIs.
	OutstandingSource string `json:"outstanding_source,omitempty"`

	// Investments: what has gone in so far — the amount the user said was
	// already invested plus every payment confirmed since (audit I1). It used
	// to be amount × scheduled dates, which ignored skipped months, changed
	// amounts and anything paid before.
	InvestedSoFar *models.Money `json:"invested_so_far,omitempty"`
	// Payments confirmed (marked paid or autopay confirmed) and, with a start
	// date, payments the schedule has had so far: paid versus due.
	PaymentsConfirmed int `json:"payments_confirmed,omitempty"`
	PaymentsScheduled int `json:"payments_scheduled,omitempty"`
}

// monthlyEquivalent scales one payment to an average month.
func monthlyEquivalent(amount models.Money, interval string) models.Money {
	perYear := map[string]float64{
		subscriptionIntervalDaily:         365,
		subscriptionIntervalBusinessDaily: 252,
		subscriptionIntervalWeekly:        52,
		subscriptionIntervalBiweekly:      26,
		subscriptionIntervalMonthly:       12,
		subscriptionIntervalQuarterly:     4,
		subscriptionIntervalYearly:        1,
	}[interval]
	if perYear == 0 {
		perYear = 12
	}
	return models.Money(math.Round(float64(amount) * perYear / 12))
}

func computeRecurringSchedule(subscription models.Subscription, today time.Time) recurringSchedule {
	schedule := recurringSchedule{
		MonthlyEquivalent: monthlyEquivalent(subscription.Amount, subscription.BillingInterval),
	}

	if subscription.TotalInstalments > 0 {
		total, paid := subscription.TotalInstalments, subscription.InstalmentsPaid
		if paid > total {
			paid = total
		}
		schedule.TotalInstalments = total
		schedule.InstalmentsPaid = paid
		schedule.RemainingInstalments = total - paid
		schedule.Completed = paid >= total
		amountPaid := subscription.Amount * models.Money(paid)
		schedule.AmountPaid = &amountPaid

		if schedule.Completed {
			schedule.EndDate = subscription.LastChargedDate
		} else if next, err := parseAPIDate(subscription.NextDueDate); err == nil {
			end := next
			for step := 1; step < schedule.RemainingInstalments; step++ {
				end = addSubscriptionInterval(end, subscription.BillingInterval)
			}
			schedule.EndDate = end.Format(apiDateLayout)
		}

		if subscription.Principal > 0 && subscription.OutstandingAmount == nil {
			if subscription.BillingInterval == subscriptionIntervalMonthly {
				outstanding := outstandingPrincipal(subscription.Principal, subscription.AnnualRatePct, subscription.Amount, paid)
				if schedule.Completed {
					outstanding = 0
				}
				schedule.OutstandingPrincipal = &outstanding
			}
		}
	}

	if subscription.Principal > 0 && subscription.TotalInstalments > 0 {
		interest := subscription.Amount*models.Money(subscription.TotalInstalments) - subscription.Principal
		if interest < 0 {
			interest = 0
		}
		schedule.TotalInterest = &interest
	}

	if subscription.Kind == recurringKindLoan && subscription.OutstandingAmount != nil {
		// What the lender showed, less the EMIs counted since: by the
		// instalment count (mark paid, logged or not, and autopay all move
		// it), or for a loan with no count by the payments confirmed after
		// that day.
		paidSince := subscription.InstalmentsPaid - subscription.OutstandingPaidBase
		if subscription.OutstandingOn != "" {
			paidSince = max(paidSince, len(confirmedAfter(subscription.ConfirmedPayments, subscription.OutstandingOn)))
		}
		paidSince = max(paidSince, 0)
		outstanding := *subscription.OutstandingAmount
		if subscription.BillingInterval == subscriptionIntervalMonthly {
			outstanding = outstandingPrincipal(outstanding, subscription.AnnualRatePct, subscription.Amount, paidSince)
		} else if outstanding -= subscription.Amount * models.Money(paidSince); outstanding < 0 {
			outstanding = 0
		}
		if schedule.Completed {
			outstanding = 0
		}
		schedule.OutstandingPrincipal = &outstanding
		schedule.OutstandingSource = "entered"
	} else if schedule.OutstandingPrincipal != nil {
		schedule.OutstandingSource = "worked_out"
	}

	if subscription.Kind == recurringKindInvestment {
		// A payment due on or before the "already invested" date is inside
		// that figure already.
		since := confirmedAfter(subscription.ConfirmedPayments, subscription.InvestedBeforeOn)
		invested := subscription.InvestedBefore + subscription.UnloggedPaid
		for _, payment := range since {
			invested += payment.Amount
		}
		schedule.PaymentsConfirmed = len(subscription.ConfirmedPayments) + subscription.UnloggedPayments
		if invested > 0 {
			schedule.InvestedSoFar = &invested
		}
		if subscription.StartDate != "" {
			schedule.PaymentsScheduled = paymentsSince(subscription, today)
		}
	}
	return schedule
}

// confirmedAfter keeps the payments due after a date; every payment when the
// date is blank.
func confirmedAfter(payments []models.ConfirmedPayment, date string) []models.ConfirmedPayment {
	if strings.TrimSpace(date) == "" {
		return payments
	}
	kept := make([]models.ConfirmedPayment, 0, len(payments))
	for _, payment := range payments {
		if payment.DueDate > date {
			kept = append(kept, payment)
		}
	}
	return kept
}

// loadConfirmedPayments fills ConfirmedPayments on the investments and loans
// given: each confirmed occurrence's due date and the amount its entry
// recorded. One query for the lot.
func loadConfirmedPayments(tx *gorm.DB, subscriptions []models.Subscription) error {
	index := map[uint][]int{}
	ids := []uint{}
	for i, subscription := range subscriptions {
		if subscription.ID == 0 || (subscription.Kind != recurringKindInvestment && subscription.Kind != recurringKindLoan) {
			continue
		}
		subscriptions[i].ConfirmedPayments = []models.ConfirmedPayment{}
		if _, seen := index[subscription.ID]; !seen {
			ids = append(ids, subscription.ID)
		}
		index[subscription.ID] = append(index[subscription.ID], i)
	}
	if len(ids) == 0 || tx == nil {
		return nil
	}
	var rows []struct {
		SubscriptionID uint
		DueDate        string
		Amount         models.Money
	}
	if err := tx.Table("subscription_occurrences").
		Select("subscription_occurrences.subscription_id, subscription_occurrences.due_date, entries.amount").
		Joins("JOIN entries ON entries.id = subscription_occurrences.entry_id").
		Where("subscription_occurrences.subscription_id IN ? AND subscription_occurrences.status = ?", ids, subscriptionOccurrenceConfirmed).
		Order("subscription_occurrences.due_date").
		Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		payment := models.ConfirmedPayment{DueDate: models.CalendarDay(row.DueDate), Amount: row.Amount}
		for _, i := range index[row.SubscriptionID] {
			subscriptions[i].ConfirmedPayments = append(subscriptions[i].ConfirmedPayments, payment)
		}
	}
	return nil
}

// outstandingPrincipal is a reducing-balance loan's principal after `paid`
// monthly payments of `emi`. It uses the EMI the user pays, not one computed
// from the rate, so it stays consistent with what actually leaves the account.
func outstandingPrincipal(principal models.Money, annualRatePct float64, emi models.Money, paid int) models.Money {
	p, a := float64(principal), float64(emi)
	var remaining float64
	if annualRatePct <= 0 {
		remaining = p - a*float64(paid)
	} else {
		r := annualRatePct / 12 / 100
		growth := math.Pow(1+r, float64(paid))
		remaining = p*growth - a*(growth-1)/r
	}
	if remaining < 0 {
		return 0
	}
	return models.Money(math.Round(remaining))
}

// paymentsSince counts the scheduled payments from the start date up to the
// last one taken (or today, when nothing has been recorded yet).
func paymentsSince(subscription models.Subscription, today time.Time) int {
	start, err := parseAPIDate(subscription.StartDate)
	if err != nil {
		return 0
	}
	until := truncateDate(today)
	if last, err := parseAPIDate(subscription.LastChargedDate); err == nil {
		until = last
	}
	count := 0
	for date := start; !date.After(until) && count < 10000; date = addSubscriptionInterval(date, subscription.BillingInterval) {
		count++
	}
	return count
}

// recurringCardEMI is a card EMI plan as the Recurring tab lists it: read-only,
// opening the plan's own screen.
type recurringCardEMI struct {
	PlanID           uint         `json:"plan_id"`
	AccountID        uint         `json:"account_id"`
	CardName         string       `json:"card_name"`
	Title            string       `json:"title"`
	MonthlyAmount    models.Money `json:"monthly_amount"`
	NextDueDate      string       `json:"next_due_date,omitempty"`
	TotalInstalments int          `json:"total_instalments"`
	InstalmentsPaid  int          `json:"instalments_paid"`
}

type recurringNextDue struct {
	Name   string       `json:"name"`
	Kind   string       `json:"kind"`
	Amount models.Money `json:"amount"`
	Date   string       `json:"date"`
}

type recurringSummary struct {
	// MonthlyTotal is what active recurring payments commit an average month
	// to — including card EMIs and investments, which leave the account too.
	MonthlyTotal models.Money            `json:"monthly_total"`
	ByKind       map[string]models.Money `json:"by_kind"`
	ActiveCount  int                     `json:"active_count"`
	NextDue      *recurringNextDue       `json:"next_due,omitempty"`
	// Recurring income is summed apart and never enters the figures above,
	// which are money going out. by_kind has no income key, so an older app
	// that labels every key it gets is not handed one it cannot name.
	MonthlyIncome     models.Money      `json:"monthly_income"`
	IncomeActiveCount int               `json:"income_active_count"`
	NextIncome        *recurringNextDue `json:"next_income,omitempty"`
}

type recurringOverview struct {
	Summary  recurringSummary       `json:"summary"`
	Items    []subscriptionResponse `json:"items"`
	CardEMIs []recurringCardEMI     `json:"card_emis"`
}

func (s *Server) listRecurring(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	now := time.Now().In(indiaLocation())

	var subscriptions []models.Subscription
	if err := database.DB.Preload("Account").Where("user_id = ?", userID).
		Order("next_due_date asc, name asc").Find(&subscriptions).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_recurring"}, "failed_list_recurring", err)
		return
	}
	cardEMIs, err := loadRecurringCardEMIs(userID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_card_emis"}, "failed_list_card_emis", err)
		return
	}
	items := buildSubscriptionResponses(subscriptions, now)
	c.JSON(http.StatusOK, recurringOverview{
		Summary:  summariseRecurring(items, cardEMIs),
		Items:    items,
		CardEMIs: cardEMIs,
	})
}

func loadRecurringCardEMIs(userID uint) ([]recurringCardEMI, error) {
	var plans []models.CardEMIPlan
	if err := database.DB.Preload("Account").Preload("Installments").
		Where("user_id = ? AND status = ?", userID, emiPlanActive).
		Order("first_installment asc").Find(&plans).Error; err != nil {
		return nil, err
	}
	rows := make([]recurringCardEMI, 0, len(plans))
	for _, plan := range plans {
		row := recurringCardEMI{
			PlanID: plan.ID, AccountID: plan.AccountID, Title: plan.Title,
			MonthlyAmount: plan.MonthlyAmount, TotalInstalments: plan.TenureMonths,
		}
		if plan.Account != nil {
			row.CardName = plan.Account.Name
		}
		installments := append([]models.CardEMIInstallment(nil), plan.Installments...)
		sort.Slice(installments, func(i, j int) bool { return installments[i].Seq < installments[j].Seq })
		for _, installment := range installments {
			if installment.Status == emiInstallmentScheduled {
				if row.NextDueDate == "" {
					row.NextDueDate = installment.DueDate
				}
			} else {
				row.InstalmentsPaid++
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func summariseRecurring(items []subscriptionResponse, cardEMIs []recurringCardEMI) recurringSummary {
	summary := recurringSummary{ByKind: map[string]models.Money{
		recurringKindLoan: 0, recurringKindSubscription: 0, recurringKindInvestment: 0,
		recurringKindBill: 0, "card_emi": 0,
	}}
	consider := func(name, kind string, amount models.Money, date string) {
		if date == "" {
			return
		}
		if summary.NextDue == nil || date < summary.NextDue.Date {
			summary.NextDue = &recurringNextDue{Name: name, Kind: kind, Amount: amount, Date: date}
		}
	}
	for _, item := range items {
		if item.Status != subscriptionStatusActive {
			continue
		}
		kind := item.Kind
		if kind == "" {
			kind = recurringKindSubscription
		}
		if kind == recurringKindIncome {
			summary.IncomeActiveCount++
			summary.MonthlyIncome += item.Schedule.MonthlyEquivalent
			if item.NextDueDate != "" && (summary.NextIncome == nil || item.NextDueDate < summary.NextIncome.Date) {
				summary.NextIncome = &recurringNextDue{Name: item.Name, Kind: kind, Amount: item.Amount, Date: item.NextDueDate}
			}
			continue
		}
		summary.ActiveCount++
		summary.MonthlyTotal += item.Schedule.MonthlyEquivalent
		summary.ByKind[kind] += item.Schedule.MonthlyEquivalent
		consider(item.Name, kind, item.Amount, item.NextDueDate)
	}
	for _, emi := range cardEMIs {
		summary.ActiveCount++
		summary.MonthlyTotal += emi.MonthlyAmount
		summary.ByKind["card_emi"] += emi.MonthlyAmount
		consider(emi.Title, "card_emi", emi.MonthlyAmount, emi.NextDueDate)
	}
	return summary
}

// recurringNoun is what a reminder calls the payment.
func recurringNoun(kind string) string {
	switch kind {
	case recurringKindLoan:
		return "EMI"
	case recurringKindInvestment:
		return "Investment"
	case recurringKindBill:
		return "Bill"
	case recurringKindIncome:
		return "Income"
	default:
		return "Subscription"
	}
}

func recurringAutopayTitle(kind string) string {
	switch kind {
	case recurringKindLoan:
		return "EMI recorded"
	case recurringKindInvestment:
		return "Investment recorded"
	case recurringKindBill:
		return "Bill payment recorded"
	case recurringKindIncome:
		return "Income recorded"
	default:
		return "Autopay transaction added"
	}
}

// recurringCompletedType notifications open the Recurring tab.
const recurringCompletedType = "recurring.completed"

// notifyRecurringCompleted marks the last instalment of a schedule: a loan
// paid off, or a fixed-term investment finished. Best-effort — the schedule is
// already closed, and a missed notification costs a moment of good news, not
// a wrong number.
func notifyRecurringCompleted(subscription models.Subscription) {
	name := strings.TrimSpace(subscription.Name)
	if name == "" {
		name = "Your loan"
	}
	title := "Loan paid off"
	body := fmt.Sprintf("%s: all %d EMIs are done. It has moved out of your monthly commitments.", name, subscription.TotalInstalments)
	if subscription.Kind != recurringKindLoan && subscription.Kind != "" {
		title = "Schedule complete"
		body = fmt.Sprintf("%s: all %d payments are done.", name, subscription.TotalInstalments)
	}
	actionURL := fmt.Sprintf("/recurring/%d", subscription.ID)
	notification := models.Notification{
		UserID: subscription.UserID, Type: recurringCompletedType,
		Title: title, Body: body, ActionURL: actionURL,
	}
	if err := database.DB.Create(&notification).Error; err != nil {
		return
	}
	go sendUserPush(database.DB, subscription.UserID, title, body, map[string]any{
		"action_url": actionURL, "type": recurringCompletedType, "subscription_id": subscription.ID,
	})
}
