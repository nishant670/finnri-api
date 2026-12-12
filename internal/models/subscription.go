package models

import (
	"time"

	"gorm.io/gorm"
)

type Subscription struct {
	ID              uint     `gorm:"primaryKey" json:"id"`
	UserID          uint     `gorm:"index;not null" json:"user_id"`
	User            User     `json:"-" gorm:"foreignKey:UserID"`
	AccountID       *uint    `gorm:"index" json:"account_id"`
	Account         *Account `json:"account,omitempty" gorm:"foreignKey:AccountID"`
	Name            string   `gorm:"type:varchar(120);not null" json:"name"`
	Merchant        string   `gorm:"type:varchar(120);index" json:"merchant"`
	Category        string   `gorm:"type:varchar(80);index" json:"category"`
	Amount          Money    `gorm:"type:numeric(19,2);not null" json:"amount"`
	Currency        string   `gorm:"type:char(3);not null;default:INR" json:"currency"`
	BillingInterval string   `gorm:"type:varchar(16);not null;default:monthly" json:"billing_interval"`
	NextDueDate     string   `gorm:"type:date;index;not null" json:"next_due_date"`
	LastChargedDate string   `gorm:"type:varchar(10)" json:"last_charged_date"`
	Status          string   `gorm:"type:varchar(16);not null;default:active;index" json:"status"`
	ReminderDays    int      `gorm:"not null;default:3" json:"reminder_days"`
	CancelBeforeDue bool     `gorm:"not null;default:false" json:"cancel_before_due"`
	CancelOnDate    string   `gorm:"type:varchar(10)" json:"cancel_on_date"`
	AutoPay         bool     `gorm:"column:autopay;not null;default:false;index" json:"autopay"`
	PaymentMode     string   `gorm:"type:varchar(24);not null;default:Cash" json:"payment_mode"`
	TransactionTag  string   `gorm:"type:varchar(40);not null;default:Subscription" json:"transaction_tag"`
	PurposeType     string   `gorm:"type:varchar(40);not null;default:normal_spend" json:"purpose_type"`
	Notes           string   `gorm:"type:text" json:"notes"`
	// GoalID links an investment (an SIP, an RD) to a savings goal: every
	// instalment it records carries the goal, so it counts towards it. The
	// foreign key comes from runtime SQL (migrations/0092).
	GoalID *uint `gorm:"index" json:"goal_id"`
	// A loan EMI ends; a streaming plan does not. TotalInstalments is how many
	// payments the schedule has (0 = open-ended) and InstalmentsPaid how many
	// have been taken, counting the entry the user logged when they set it up.
	TotalInstalments int `gorm:"not null;default:0" json:"total_instalments"`
	InstalmentsPaid  int `gorm:"not null;default:0" json:"instalments_paid"`

	// Kind is what the recurring payment is: a subscription, a loan EMI, an
	// investment such as a SIP, or a bill such as rent or insurance. It decides
	// the form, the wording and how it is grouped — not how it is scheduled,
	// which is the same machinery for all four.
	Kind string `gorm:"type:varchar(16);not null;default:subscription;index" json:"kind"`

	// Loans only, all optional. Zero means "not given".
	LoanType             string  `gorm:"type:varchar(24)" json:"loan_type,omitempty"`
	Lender               string  `gorm:"type:varchar(120)" json:"lender,omitempty"`
	Principal            Money   `gorm:"type:numeric(19,2);not null;default:0" json:"principal"`
	AnnualRatePct        float64 `gorm:"not null;default:0" json:"annual_rate_pct"`
	ProcessingFee        Money   `gorm:"type:numeric(19,2);not null;default:0" json:"processing_fee"`
	ForeclosureChargePct float64 `gorm:"not null;default:0" json:"foreclosure_charge_pct"`
	// StartDate is the first payment of the schedule — the first EMI or the
	// first SIP instalment. Optional for every kind.
	StartDate string `gorm:"type:varchar(10)" json:"start_date,omitempty"`

	// Investments only, optional.
	Platform  string  `gorm:"type:varchar(120)" json:"platform,omitempty"`
	StepUpPct float64 `gorm:"not null;default:0" json:"step_up_pct"`
	// What was already put in before Finnri tracked it, as of a date (Money
	// tab audit I1). "Invested so far" is this plus the payments confirmed
	// since, never the amount times the dates.
	InvestedBefore   Money  `gorm:"type:numeric(19,2);not null;default:0" json:"invested_before"`
	InvestedBeforeOn string `gorm:"type:varchar(10);not null;default:''" json:"invested_before_on"`
	// The yearly return the user expects, for an estimate only. Null = not
	// given; the app pre-fills one by investment type. Never advice.
	ExpectedReturnPct *float64 `json:"expected_return_pct"`
	// The last month the user means to keep paying in; "" = no end.
	InvestUntil string `gorm:"type:varchar(10);not null;default:''" json:"invest_until"`

	// Loans only, optional: what the lender's app shows as left to repay,
	// and the day it showed it (audit N1). The outstanding is rolled forward
	// from here with the EMIs confirmed since.
	OutstandingAmount *Money `gorm:"type:numeric(19,2)" json:"outstanding_amount"`
	OutstandingOn     string `gorm:"type:varchar(10);not null;default:''" json:"outstanding_on"`
	// InstalmentsPaid when the lender's figure was entered, so every EMI
	// counted after it (by hand, logged or not, or by autopay) comes off it.
	OutstandingPaidBase int `gorm:"not null;default:0" json:"-"`
	// Investments: payments marked paid without being written to the
	// transactions. They are confirmed too, so "invested so far" counts them.
	UnloggedPaid     Money `gorm:"type:numeric(19,2);not null;default:0" json:"-"`
	UnloggedPayments int   `gorm:"not null;default:0" json:"-"`

	// Filled by the API from confirmed payments, never stored.
	ConfirmedPayments []ConfirmedPayment `gorm:"-" json:"-"`

	// IdempotencyKey is the create's Idempotency-Key, when the app sent one:
	// the same key from the same user answers with this row, not a second one.
	IdempotencyKey *string `gorm:"type:varchar(128)" json:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type SubscriptionOccurrence struct {
	ID             uint         `gorm:"primaryKey" json:"id"`
	UserID         uint         `gorm:"uniqueIndex:idx_subscription_occurrence_once;index;not null" json:"user_id"`
	SubscriptionID uint         `gorm:"uniqueIndex:idx_subscription_occurrence_once;index;not null" json:"subscription_id"`
	Subscription   Subscription `json:"subscription,omitempty" gorm:"foreignKey:SubscriptionID"`
	EntryID        uint         `gorm:"index;not null" json:"entry_id"`
	Entry          Entry        `json:"entry,omitempty" gorm:"foreignKey:EntryID"`
	DueDate        string       `gorm:"type:date;uniqueIndex:idx_subscription_occurrence_once;not null" json:"due_date"`
	Status         string       `gorm:"type:varchar(16);not null;default:pending;index" json:"status"`
	ConfirmedAt    *time.Time   `json:"confirmed_at,omitempty"`
	RevertedAt     *time.Time   `json:"reverted_at,omitempty"`
	NotificationID *uint        `gorm:"index" json:"notification_id,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
}

type SubscriptionReminder struct {
	ID             uint         `gorm:"primaryKey" json:"id"`
	UserID         uint         `gorm:"uniqueIndex:idx_subscription_reminder_once_due;index;not null" json:"user_id"`
	User           User         `json:"-" gorm:"foreignKey:UserID"`
	SubscriptionID uint         `gorm:"uniqueIndex:idx_subscription_reminder_once_due;index;not null" json:"subscription_id"`
	Subscription   Subscription `json:"-" gorm:"foreignKey:SubscriptionID"`
	DueDate        string       `gorm:"type:date;uniqueIndex:idx_subscription_reminder_once_due;not null" json:"due_date"`
	Kind           string       `gorm:"type:varchar(24);uniqueIndex:idx_subscription_reminder_once_due;not null" json:"kind"`
	NotificationID *uint        `gorm:"index" json:"notification_id"`
	Notification   Notification `json:"-" gorm:"foreignKey:NotificationID"`
	CreatedAt      time.Time    `json:"created_at"`
}

// See CalendarDay: a DATE column comes back as an RFC3339 timestamp, and
// these fields are published as calendar days.
func (subscription *Subscription) AfterFind(_ *gorm.DB) error {
	subscription.NextDueDate = CalendarDay(subscription.NextDueDate)
	return nil
}

func (occurrence *SubscriptionOccurrence) AfterFind(_ *gorm.DB) error {
	occurrence.DueDate = CalendarDay(occurrence.DueDate)
	return nil
}

func (reminder *SubscriptionReminder) AfterFind(_ *gorm.DB) error {
	reminder.DueDate = CalendarDay(reminder.DueDate)
	return nil
}

// ConfirmedPayment is one confirmed instalment of a recurring item: its due
// date and what the logged entry says was paid.
type ConfirmedPayment struct {
	DueDate string
	Amount  Money
}
