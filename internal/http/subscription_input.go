package http

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"finnri/internal/models"
)

const (
	subscriptionIntervalDaily         = "daily"
	subscriptionIntervalBusinessDaily = "business_daily"
	subscriptionIntervalWeekly        = "weekly"
	subscriptionIntervalBiweekly      = "biweekly"
	subscriptionIntervalMonthly       = "monthly"
	subscriptionIntervalQuarterly     = "quarterly"
	subscriptionIntervalYearly        = "yearly"

	subscriptionStatusActive    = "active"
	subscriptionStatusPaused    = "paused"
	subscriptionStatusCancelled = "cancelled"

	defaultSubscriptionReminderDays = 3
	maxSubscriptionReminderDays     = 30
	maxSubscriptionNameLength       = 120
	maxSubscriptionInstalments      = 600

	recurringKindSubscription = "subscription"
	recurringKindLoan         = "loan"
	recurringKindInvestment   = "investment"
	recurringKindBill         = "bill"
	// recurringKindIncome is money that comes in on a schedule: a salary,
	// rent received, a retainer. Same scheduling as the outflows; its
	// payments are written as income and it is never counted as a commitment.
	recurringKindIncome = "income"

	maxRecurringRatePct = 60.0
)

var recurringLoanTypes = map[string]bool{
	"personal": true, "car": true, "two_wheeler": true, "home": true, "education": true,
	"gold": true, "consumer": true, "business": true, "other": true,
}

type subscriptionInput struct {
	AccountID       *uint        `json:"account_id"`
	Name            string       `json:"name"`
	Merchant        string       `json:"merchant"`
	Category        string       `json:"category"`
	Amount          models.Money `json:"amount"`
	Currency        string       `json:"currency"`
	BillingInterval string       `json:"billing_interval"`
	NextDueDate     string       `json:"next_due_date"`
	LastChargedDate string       `json:"last_charged_date"`
	Status          string       `json:"status"`
	ReminderDays    *int         `json:"reminder_days"`
	CancelBeforeDue bool         `json:"cancel_before_due"`
	CancelOnDate    string       `json:"cancel_on_date"`
	AutoPay         bool         `json:"autopay"`
	PaymentMode     string       `json:"payment_mode"`
	TransactionTag  string       `json:"transaction_tag"`
	PurposeType     string       `json:"purpose_type"`
	Notes           string       `json:"notes"`
	// Both optional. Left out, an update keeps what is stored.
	TotalInstalments *int `json:"total_instalments"`
	InstalmentsPaid  *int `json:"instalments_paid"`

	// Everything below is optional and, like the instalment counts, leaves
	// the stored value alone when omitted — an older client that knows only
	// subscriptions must not wipe a loan's details by editing its name.
	// Kind is inferred on create when absent; see inferRecurringKind.
	Kind                 *string       `json:"kind"`
	LoanType             *string       `json:"loan_type"`
	Lender               *string       `json:"lender"`
	Principal            *models.Money `json:"principal"`
	AnnualRatePct        *float64      `json:"annual_rate_pct"`
	ProcessingFee        *models.Money `json:"processing_fee"`
	ForeclosureChargePct *float64      `json:"foreclosure_charge_pct"`
	StartDate            *string       `json:"start_date"`
	Platform             *string       `json:"platform"`
	StepUpPct            *float64      `json:"step_up_pct"`

	// Create only: a payment already made, to record as a transaction now.
	// Without it, nothing reached the ledger until the next due date, so an
	// SIP added on the day it was paid — or the month before its next date —
	// left that month's instalment out. See logSubscriptionPayment.
	LogPaymentOn string `json:"log_payment_on"`

	// GoalID links an investment to a savings goal; null unlinks. Left out,
	// an update keeps the stored link. Investments only.
	GoalID optionalAccountID `json:"goal_id"`

	// Investments (audit I1, I2). Left out, an update keeps what is stored;
	// expected_return_pct null clears it.
	InvestedBefore    *models.Money         `json:"invested_before"`
	InvestedBeforeOn  *string               `json:"invested_before_on"`
	ExpectedReturnPct optionalJSON[float64] `json:"expected_return_pct"`
	InvestUntil       *string               `json:"invest_until"`
	// Loans (audit N1): what the lender shows as left, and when. Null clears.
	OutstandingAmount optionalJSON[models.Money] `json:"outstanding_amount"`
	OutstandingOn     *string                    `json:"outstanding_on"`

	// Update only: the schedule as the form read it. Sent, the save is
	// refused with 409 when autopay or Mark paid has moved the item since —
	// a stale form would otherwise put back the old due date and status,
	// reopening a closed loan for one more EMI. Left out (older apps), no
	// check is made.
	ExpectedNextDueDate *string `json:"expected_next_due_date"`
	ExpectedStatus      *string `json:"expected_status"`
}

// staleAgainst reports whether the item has moved on since the form read it.
func (input subscriptionInput) staleAgainst(current models.Subscription) bool {
	if input.ExpectedNextDueDate != nil && strings.TrimSpace(*input.ExpectedNextDueDate) != current.NextDueDate {
		return true
	}
	if input.ExpectedStatus != nil && normalizeSubscriptionStatus(*input.ExpectedStatus) != current.Status {
		return true
	}
	return false
}

// optionalJSON tells a field left out (Set false) from one sent as null
// (Set, Value nil) and one sent with a value.
type optionalJSON[T any] struct {
	Set   bool
	Value *T
}

func (field *optionalJSON[T]) UnmarshalJSON(data []byte) error {
	field.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		field.Value = nil
		return nil
	}
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	field.Value = &value
	return nil
}

const (
	// ₹100 crore, as for transfers: far inside NUMERIC(19,2).
	maxRecurringFigure   = models.Money(1_000_000_000 * 100)
	maxExpectedReturnPct = 50.0
)

type markSubscriptionPaidInput struct {
	PaidDate string `json:"paid_date"`
	// Also write the payment to the transactions. Off unless asked, so an
	// older app that only moves the schedule on keeps doing just that.
	LogTransaction bool `json:"log_transaction"`
	// Where this payment came from, when it differs from the item's own
	// account. Only read with log_transaction; the item is not changed.
	AccountID   *uint  `json:"account_id"`
	PaymentMode string `json:"payment_mode"`
}

func (input subscriptionInput) validate() map[string]string {
	fields := map[string]string{}
	if strings.TrimSpace(input.Name) == "" {
		fields["name"] = "is required"
	} else if len([]rune(strings.TrimSpace(input.Name))) > maxSubscriptionNameLength {
		fields["name"] = "must not exceed 120 characters"
	}
	if !input.Amount.IsPositive() {
		fields["amount"] = "must be greater than zero"
	}
	if currency := normalizeSubscriptionCurrency(input.Currency); currency != "" && currency != "INR" {
		fields["currency"] = "must be INR"
	}
	if normalizeSubscriptionInterval(input.BillingInterval) == "" {
		fields["billing_interval"] = "must be daily, business_daily, weekly, biweekly, monthly, quarterly, or yearly"
	}
	if _, err := parseStrictAPIDate(input.NextDueDate); err != nil {
		fields["next_due_date"] = "must use YYYY-MM-DD"
	}
	if strings.TrimSpace(input.LastChargedDate) != "" {
		if _, err := parseStrictAPIDate(input.LastChargedDate); err != nil {
			fields["last_charged_date"] = "must use YYYY-MM-DD"
		}
	}
	if normalizeSubscriptionStatus(input.Status) == "" {
		fields["status"] = "must be active, paused, or cancelled"
	}
	if input.ExpectedNextDueDate != nil {
		if _, err := parseStrictAPIDate(*input.ExpectedNextDueDate); err != nil {
			fields["expected_next_due_date"] = "must use YYYY-MM-DD"
		}
	}
	if input.ExpectedStatus != nil && normalizeSubscriptionStatus(*input.ExpectedStatus) == "" {
		fields["expected_status"] = "must be active, paused, or cancelled"
	}
	if input.ReminderDays != nil && (*input.ReminderDays < 0 || *input.ReminderDays > maxSubscriptionReminderDays) {
		fields["reminder_days"] = "must be between 0 and 30"
	}
	interval := normalizeSubscriptionInterval(input.BillingInterval)
	if (interval == subscriptionIntervalDaily || interval == subscriptionIntervalBusinessDaily) && !input.AutoPay {
		fields["autopay"] = "must be enabled for daily and market-day schedules"
	}
	if input.AutoPay && input.AccountID == nil {
		fields["account_id"] = "is required when autopay is enabled"
	}
	if strings.TrimSpace(input.PaymentMode) != "" && normalizeSubscriptionPaymentMode(input.PaymentMode) == "" {
		fields["payment_mode"] = "must be Cash, Bank Account, UPI, Credit Card, or Wallets"
	}
	if input.CancelBeforeDue {
		if _, err := parseStrictAPIDate(input.CancelOnDate); err != nil {
			fields["cancel_on_date"] = "is required and must use YYYY-MM-DD"
		}
	} else if strings.TrimSpace(input.CancelOnDate) != "" {
		fields["cancel_on_date"] = "must be blank when cancellation reminder is disabled"
	}
	if input.AccountID != nil && *input.AccountID == 0 {
		fields["account_id"] = "must be a positive integer"
	}
	if input.TotalInstalments != nil && (*input.TotalInstalments < 0 || *input.TotalInstalments > maxSubscriptionInstalments) {
		fields["total_instalments"] = "must be between 0 and 600"
	}
	if input.Kind != nil && normalizeRecurringKind(*input.Kind) == "" {
		fields["kind"] = "must be subscription, loan, investment, bill, or income"
	}
	if input.Kind != nil && normalizeRecurringKind(*input.Kind) == recurringKindIncome &&
		normalizeSubscriptionPaymentMode(input.PaymentMode) == "Credit Card" {
		// Money is not received onto a credit card in this app's ledger;
		// the income form never offers it.
		fields["payment_mode"] = "must not be Credit Card for income"
	}
	if input.LoanType != nil && strings.TrimSpace(*input.LoanType) != "" &&
		!recurringLoanTypes[strings.ToLower(strings.TrimSpace(*input.LoanType))] {
		fields["loan_type"] = "must be personal, car, two_wheeler, home, education, gold, consumer, business, or other"
	}
	if input.Principal != nil && *input.Principal < 0 {
		fields["principal"] = "must not be negative"
	}
	if input.ProcessingFee != nil && *input.ProcessingFee < 0 {
		fields["processing_fee"] = "must not be negative"
	}
	if input.AnnualRatePct != nil && (*input.AnnualRatePct < 0 || *input.AnnualRatePct > maxRecurringRatePct) {
		fields["annual_rate_pct"] = "must be between 0 and 60"
	}
	if input.ForeclosureChargePct != nil && (*input.ForeclosureChargePct < 0 || *input.ForeclosureChargePct > 20) {
		fields["foreclosure_charge_pct"] = "must be between 0 and 20"
	}
	if input.StepUpPct != nil && (*input.StepUpPct < 0 || *input.StepUpPct > 100) {
		fields["step_up_pct"] = "must be between 0 and 100"
	}
	if input.StartDate != nil && strings.TrimSpace(*input.StartDate) != "" {
		if _, err := parseStrictAPIDate(*input.StartDate); err != nil {
			fields["start_date"] = "must use YYYY-MM-DD"
		}
	}
	if strings.TrimSpace(input.LogPaymentOn) != "" {
		logged, err := parseStrictAPIDate(input.LogPaymentOn)
		if err != nil {
			fields["log_payment_on"] = "must use YYYY-MM-DD"
		} else if due, err := parseStrictAPIDate(input.NextDueDate); err == nil && logged.After(due) {
			// A payment after the next due date is a later instalment, not
			// the one being caught up on.
			fields["log_payment_on"] = "must not be after next_due_date"
		}
	}
	if input.InvestedBefore != nil && (*input.InvestedBefore < 0 || *input.InvestedBefore > maxRecurringFigure) {
		fields["invested_before"] = "must be between 0 and 100 crore"
	}
	if input.ExpectedReturnPct.Value != nil &&
		(*input.ExpectedReturnPct.Value < 0 || *input.ExpectedReturnPct.Value > maxExpectedReturnPct) {
		fields["expected_return_pct"] = "must be between 0 and 50"
	}
	if input.OutstandingAmount.Value != nil &&
		(*input.OutstandingAmount.Value < 0 || *input.OutstandingAmount.Value > maxRecurringFigure) {
		fields["outstanding_amount"] = "must be between 0 and 100 crore"
	}
	for field, value := range map[string]*string{
		"invested_before_on": input.InvestedBeforeOn,
		"invest_until":       input.InvestUntil,
		"outstanding_on":     input.OutstandingOn,
	} {
		if value != nil && strings.TrimSpace(*value) != "" {
			if _, err := parseStrictAPIDate(*value); err != nil {
				fields[field] = "must use YYYY-MM-DD"
			}
		}
	}
	if input.InvestUntil != nil && input.StartDate != nil && fields["invest_until"] == "" {
		until, start := strings.TrimSpace(*input.InvestUntil), strings.TrimSpace(*input.StartDate)
		if until != "" && start != "" && until < start {
			fields["invest_until"] = "must not be before start_date"
		}
	}
	if input.InstalmentsPaid != nil {
		if *input.InstalmentsPaid < 0 {
			fields["instalments_paid"] = "must not be negative"
		} else if input.TotalInstalments != nil && *input.TotalInstalments > 0 && *input.InstalmentsPaid > *input.TotalInstalments {
			fields["instalments_paid"] = "must not exceed total_instalments"
		}
	}
	return fields
}

func (input subscriptionInput) apply(subscription *models.Subscription) {
	subscription.AccountID = input.AccountID
	subscription.Name = strings.TrimSpace(input.Name)
	subscription.Merchant = strings.TrimSpace(input.Merchant)
	subscription.Category = strings.TrimSpace(input.Category)
	subscription.Amount = input.Amount
	subscription.Currency = normalizeSubscriptionCurrency(input.Currency)
	if subscription.Currency == "" {
		subscription.Currency = "INR"
	}
	subscription.BillingInterval = normalizeSubscriptionInterval(input.BillingInterval)
	if subscription.BillingInterval == "" {
		subscription.BillingInterval = subscriptionIntervalMonthly
	}
	subscription.NextDueDate = strings.TrimSpace(input.NextDueDate)
	subscription.LastChargedDate = strings.TrimSpace(input.LastChargedDate)
	subscription.Status = normalizeSubscriptionStatus(input.Status)
	if subscription.Status == "" {
		subscription.Status = subscriptionStatusActive
	}
	subscription.ReminderDays = defaultSubscriptionReminderDays
	if input.ReminderDays != nil {
		subscription.ReminderDays = *input.ReminderDays
	}
	subscription.CancelBeforeDue = input.CancelBeforeDue
	subscription.CancelOnDate = strings.TrimSpace(input.CancelOnDate)
	subscription.AutoPay = input.AutoPay
	subscription.PaymentMode = normalizeSubscriptionPaymentMode(input.PaymentMode)
	if subscription.PaymentMode == "" {
		subscription.PaymentMode = "Cash"
	}
	if input.TotalInstalments != nil {
		subscription.TotalInstalments = *input.TotalInstalments
	}
	if input.InstalmentsPaid != nil {
		subscription.InstalmentsPaid = *input.InstalmentsPaid
	}
	input.applyRecurringDetails(subscription)

	// Tag and purpose follow the kind when the client leaves them out, so the
	// entries a loan or SIP writes are filed as EMI or Investment.
	subscription.TransactionTag = strings.TrimSpace(input.TransactionTag)
	if subscription.TransactionTag == "" || subscription.Kind == recurringKindIncome {
		// Income carries no tags anywhere in the app.
		subscription.TransactionTag = defaultRecurringTag(subscription.Kind)
	}
	// A recurring item's purpose is copied onto every entry it logs, so the
	// server's own for_friend mark is refused here as it is on an entry.
	subscription.PurposeType = serverOwnedPurposeType("", strings.ToLower(strings.TrimSpace(input.PurposeType)))
	if subscription.PurposeType == "" {
		subscription.PurposeType = "normal_spend"
		if subscription.Kind == recurringKindInvestment {
			subscription.PurposeType = "investment"
		}
	}
	if subscription.BillingInterval == subscriptionIntervalDaily || subscription.BillingInterval == subscriptionIntervalBusinessDaily {
		subscription.ReminderDays = 0
	}
	subscription.Notes = strings.TrimSpace(input.Notes)
}

// applyRecurringDetails sets the kind and the loan and investment details,
// touching only what the request names.
func (input subscriptionInput) applyRecurringDetails(subscription *models.Subscription) {
	if input.GoalID.Set {
		subscription.GoalID = input.GoalID.Value
	}
	switch {
	case input.Kind != nil:
		subscription.Kind = normalizeRecurringKind(*input.Kind)
	case subscription.Kind == "":
		subscription.Kind = inferRecurringKind(input.TransactionTag, input.PurposeType, subscription.TotalInstalments)
	}
	if input.LoanType != nil {
		subscription.LoanType = strings.ToLower(strings.TrimSpace(*input.LoanType))
	}
	if input.Lender != nil {
		subscription.Lender = strings.TrimSpace(*input.Lender)
	}
	if input.Principal != nil {
		subscription.Principal = *input.Principal
	}
	if input.AnnualRatePct != nil {
		subscription.AnnualRatePct = *input.AnnualRatePct
	}
	if input.ProcessingFee != nil {
		subscription.ProcessingFee = *input.ProcessingFee
	}
	if input.ForeclosureChargePct != nil {
		subscription.ForeclosureChargePct = *input.ForeclosureChargePct
	}
	if input.StartDate != nil {
		subscription.StartDate = strings.TrimSpace(*input.StartDate)
	}
	if input.Platform != nil {
		subscription.Platform = strings.TrimSpace(*input.Platform)
	}
	if input.StepUpPct != nil {
		subscription.StepUpPct = *input.StepUpPct
	}
	// What the item said before this save: a save that repeats the same
	// figures (the app sends every field) must not move what counts after them.
	previousInvested, previousInvestedOn := subscription.InvestedBefore, subscription.InvestedBeforeOn
	previousOutstandingOn := subscription.OutstandingOn
	var previousOutstanding *models.Money
	if subscription.OutstandingAmount != nil {
		value := *subscription.OutstandingAmount
		previousOutstanding = &value
	}
	if input.InvestedBefore != nil {
		subscription.InvestedBefore = *input.InvestedBefore
	}
	if input.InvestedBeforeOn != nil {
		subscription.InvestedBeforeOn = strings.TrimSpace(*input.InvestedBeforeOn)
	}
	if input.ExpectedReturnPct.Set {
		subscription.ExpectedReturnPct = input.ExpectedReturnPct.Value
	}
	if input.InvestUntil != nil {
		subscription.InvestUntil = strings.TrimSpace(*input.InvestUntil)
	}
	if input.OutstandingAmount.Set {
		subscription.OutstandingAmount = input.OutstandingAmount.Value
	}
	if input.OutstandingOn != nil {
		subscription.OutstandingOn = strings.TrimSpace(*input.OutstandingOn)
	}
	// A figure with no date is a figure as of today: without one, payments
	// already inside it would be counted again (investments) or none would
	// ever come off it (loans).
	today := time.Now().In(indiaLocation()).Format(apiDateLayout)
	if subscription.InvestedBefore > 0 && subscription.InvestedBeforeOn == "" {
		subscription.InvestedBeforeOn = today
	}
	// A new "already invested" figure already holds the payments marked paid
	// without a transaction, so they stop being added on top of it.
	if subscription.InvestedBefore != previousInvested || subscription.InvestedBeforeOn != previousInvestedOn {
		subscription.UnloggedPaid = 0
	}
	if subscription.OutstandingAmount != nil {
		if subscription.OutstandingOn == "" {
			subscription.OutstandingOn = today
		}
		// EMIs counted from a new lender's figure on come off it. The same
		// figure saved again (a rename) keeps counting from where it was.
		changed := previousOutstanding == nil || *previousOutstanding != *subscription.OutstandingAmount ||
			previousOutstandingOn != subscription.OutstandingOn
		if changed {
			subscription.OutstandingPaidBase = subscription.InstalmentsPaid
		}
	}
}

func normalizeRecurringKind(value string) string {
	switch kind := strings.ToLower(strings.TrimSpace(value)); kind {
	case recurringKindSubscription, recurringKindLoan, recurringKindInvestment, recurringKindBill, recurringKindIncome:
		return kind
	case "salary":
		return recurringKindIncome
	case "emi":
		return recurringKindLoan
	case "sip":
		return recurringKindInvestment
	default:
		return ""
	}
}

// inferRecurringKind files a payment made by a client that does not send a
// kind — the current app's EMI tag and its SIP-style investments — the same
// way the migration filed the existing rows.
func inferRecurringKind(tag, purpose string, totalInstalments int) string {
	switch {
	case strings.EqualFold(strings.TrimSpace(tag), "EMI") || totalInstalments > 0:
		return recurringKindLoan
	case strings.EqualFold(strings.TrimSpace(tag), "Investment") ||
		strings.EqualFold(strings.TrimSpace(purpose), "investment"):
		return recurringKindInvestment
	default:
		return recurringKindSubscription
	}
}

func defaultRecurringTag(kind string) string {
	switch kind {
	case recurringKindLoan:
		return "EMI"
	case recurringKindInvestment:
		return "Investment"
	case recurringKindBill:
		return "General"
	case recurringKindIncome:
		// Never empty: GORM would store the column default, "Subscription".
		// The entries income writes carry no tag either way.
		return "General"
	default:
		return "Subscription"
	}
}

// recurringEntryType is the transaction type one payment of a kind writes.
func recurringEntryType(kind string) string {
	if kind == recurringKindIncome {
		return "income"
	}
	return "expense"
}

func normalizeSubscriptionPaymentMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "cash":
		return "Cash"
	case "bank", "bank account", "savings account", "saving account":
		return "Bank Account"
	case "upi":
		return "UPI"
	case "credit card", "creditcard":
		return "Credit Card"
	case "wallet", "wallets":
		return "Wallets"
	default:
		return ""
	}
}

func normalizeSubscriptionInterval(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", subscriptionIntervalMonthly:
		return subscriptionIntervalMonthly
	case subscriptionIntervalDaily:
		return subscriptionIntervalDaily
	case subscriptionIntervalBusinessDaily:
		return subscriptionIntervalBusinessDaily
	case subscriptionIntervalWeekly:
		return subscriptionIntervalWeekly
	case subscriptionIntervalBiweekly:
		return subscriptionIntervalBiweekly
	case subscriptionIntervalQuarterly:
		return subscriptionIntervalQuarterly
	case subscriptionIntervalYearly:
		return subscriptionIntervalYearly
	default:
		return ""
	}
}

func normalizeSubscriptionStatus(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", subscriptionStatusActive:
		return subscriptionStatusActive
	case subscriptionStatusPaused:
		return subscriptionStatusPaused
	case subscriptionStatusCancelled:
		return subscriptionStatusCancelled
	default:
		return ""
	}
}

func normalizeSubscriptionCurrency(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

func parseAPIDate(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if len(value) >= len("2006-01-02") {
		value = value[:len("2006-01-02")]
	}
	return time.Parse("2006-01-02", value)
}

func parseStrictAPIDate(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed, nil
}
