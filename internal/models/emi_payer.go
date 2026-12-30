package models

import (
	"time"

	"gorm.io/gorm"
)

// EMIPlanPayer says a friend is paying back a card EMI plan: who, how much a
// month, by which day, and whether they have agreed.
//
// The debt itself lives in an ordinary two-person split group (GroupID) that
// holds only this plan, so sharing, settle-up and Confirm / Deny are the ones
// splits already have. This row is the link between the plan and that group.
//
// None of these three models carries an association struct. The tables are
// created by schema.go's own SQL, with the foreign keys it states; a GORM
// association would only add a second, differently named constraint.
type EMIPlanPayer struct {
	ID uint `gorm:"primaryKey" json:"id"`
	// One payer per plan.
	PlanID uint `gorm:"uniqueIndex:idx_emi_plan_payers_plan;not null" json:"plan_id"`
	// The plan's owner, whose card it is.
	UserID uint `gorm:"index;not null" json:"user_id"`
	// The owner's friend row for the person paying.
	FriendID uint `gorm:"index;not null" json:"friend_id"`
	GroupID  uint `gorm:"index;not null" json:"group_id"`
	// The payer's own Finnri account, once known. Nil while they are not on
	// Finnri: the owner still gets the record, and the nudge suggestion.
	CounterpartyUserID *uint `gorm:"index" json:"counterparty_user_id,omitempty"`

	MonthlyAmount Money `gorm:"type:numeric(19,2);not null" json:"monthly_amount"`
	// A one-off amount added to the first month, for a processing fee.
	FirstMonthExtra Money `gorm:"type:numeric(19,2);not null;default:0" json:"first_month_extra"`
	PayByDay        int   `gorm:"not null" json:"pay_by_day"`
	// The friend pays what the card bills each month, to the paisa, instead of
	// MonthlyAmount every month. MonthlyAmount is then the plan's own EMI, for
	// copy that says "about ₹X a month".
	FollowCard bool `gorm:"not null;default:false" json:"follow_card"`

	Status string `gorm:"type:varchar(16);not null;default:pending;index" json:"status"`
	// When the request reached the payer, and when the one follow-up went.
	RequestedAt       *time.Time `json:"requested_at,omitempty"`
	RequestRemindedAt *time.Time `json:"request_reminded_at,omitempty"`
	RespondedAt       *time.Time `json:"responded_at,omitempty"`
	// The payer's own switch: no more reminders for this plan.
	RemindersMuted bool `gorm:"not null;default:false" json:"reminders_muted"`
	// When the payer last opened the EMI screen; half of the "seen" check.
	LastViewedAt *time.Time `json:"last_viewed_at,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (EMIPlanPayer) TableName() string { return "emi_plan_payers" }

// EMIPlanPayer.Status values.
const (
	// Added by the owner; the friend has not answered. Dues build up for the
	// owner's record, but no monthly reminder goes out.
	EMIPayerPending = "pending"
	// The friend agreed. Reminders run.
	EMIPayerAccepted = "accepted"
	// The friend said it is not theirs. Nothing is sent to them again.
	EMIPayerDeclined = "declined"
	// The friend left the plan's group. Reminders stop.
	EMIPayerStopped = "stopped"
	// The owner removed the payer. Past months stay; future ones are the
	// owner's own spending again.
	EMIPayerEnded = "ended"
)

// EMIPayerStatuses builds the status CHECK in schema.go.
var EMIPayerStatuses = []string{
	EMIPayerPending, EMIPayerAccepted, EMIPayerDeclined, EMIPayerStopped, EMIPayerEnded,
}

// EMIPayerDue is one month of what the friend pays.
//
// The row exists from the day the payer is added, so the reminder three days
// before the pay-by date has something to hang on. SplitBillID is nil until the
// card bills the instalment: only then is the amount money the friend owes.
type EMIPayerDue struct {
	ID      uint `gorm:"primaryKey" json:"id"`
	PayerID uint `gorm:"index;not null" json:"payer_id"`
	// Nil once the card no longer bills this month: the owner closed the plan
	// early and the friend still pays (see forecloseEMIPlan).
	InstallmentID *uint `gorm:"uniqueIndex:idx_emi_payer_dues_installment" json:"installment_id,omitempty"`
	Seq           int   `gorm:"not null" json:"seq"`
	// The last month this amount covers, when it covers more than one: the
	// rest of the EMI asked for at once.
	LastSeq *int `json:"last_seq,omitempty"`
	// The day a month with no instalment becomes money owed.
	BillOn      *string `gorm:"type:date" json:"bill_on,omitempty"`
	PayBy       string  `gorm:"type:date;not null" json:"pay_by"`
	Amount      Money   `gorm:"type:numeric(19,2);not null" json:"amount"`
	SplitBillID *uint   `gorm:"index" json:"split_bill_id,omitempty"`
	// When the owner last sent their own nudge (WhatsApp or share sheet).
	NudgedAt  *time.Time `json:"nudged_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

func (EMIPayerDue) TableName() string { return "emi_payer_dues" }

// See CalendarDay: a DATE column comes back as an RFC3339 timestamp.
func (due *EMIPayerDue) AfterFind(_ *gorm.DB) error {
	due.PayBy = CalendarDay(due.PayBy)
	if due.BillOn != nil {
		day := CalendarDay(*due.BillOn)
		due.BillOn = &day
	}
	return nil
}

// EMIPayerReminder records that one stage of one due has been sent. The unique
// (due_id, stage) index is the delivery guarantee: the ticker relies on the
// second insert failing, not on knowing whether it already ran.
type EMIPayerReminder struct {
	ID             uint      `gorm:"primaryKey" json:"id"`
	DueID          uint      `gorm:"uniqueIndex:idx_emi_payer_reminder_once;not null" json:"due_id"`
	Stage          string    `gorm:"type:varchar(24);uniqueIndex:idx_emi_payer_reminder_once;not null" json:"stage"`
	NotificationID *uint     `gorm:"index" json:"notification_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

func (EMIPayerReminder) TableName() string { return "emi_payer_reminders" }

// Reminder stages for one due. The seven payer stages are the whole cap on
// what one instalment can send its payer; the last is the single suggestion to
// the owner to nudge on WhatsApp.
const (
	EMIReminderDueSoon        = "due_soon"
	EMIReminderDue            = "due"
	EMIReminderOverdue1       = "overdue_1"
	EMIReminderOverdue2       = "overdue_2"
	EMIReminderOverdue3       = "overdue_3"
	EMIReminderOverdue4       = "overdue_4"
	EMIReminderOverdue5       = "overdue_5"
	EMIReminderNudgeSuggested = "nudge_suggested"
)

// EMIPayerReminderStages builds the stage CHECK in schema.go.
var EMIPayerReminderStages = []string{
	EMIReminderDueSoon, EMIReminderDue,
	EMIReminderOverdue1, EMIReminderOverdue2, EMIReminderOverdue3, EMIReminderOverdue4, EMIReminderOverdue5,
	EMIReminderNudgeSuggested,
}
