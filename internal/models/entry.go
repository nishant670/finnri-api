package models

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// Where an entry came from. A client may send manual, text, voice or receipt;
// the server itself writes recurring (autopay, and recurring payments the user
// logs or marks paid) and statement (rows imported from a card statement).
//
// EntrySources is also what the database's entries_source_check allows, so a
// source the server writes cannot be missing from it: when it was, every
// autopay entry and every statement import failed in PostgreSQL while the
// SQLite tests, which have no CHECK constraints, passed.
const (
	EntrySourceManual    = "manual"
	EntrySourceText      = "text"
	EntrySourceVoice     = "voice"
	EntrySourceReceipt   = "receipt"
	EntrySourceRecurring = "recurring"
	EntrySourceStatement = "statement"
)

var EntrySources = []string{
	EntrySourceManual, EntrySourceText, EntrySourceVoice, EntrySourceReceipt,
	EntrySourceRecurring, EntrySourceStatement,
}

type Entry struct {
	ID          uint        `gorm:"primaryKey" json:"id"`
	Title       string      `json:"title"`
	Type        string      `json:"type"`
	Amount      Money       `gorm:"type:numeric(19,2);not null" json:"amount"`
	Currency    string      `gorm:"type:char(3);not null;default:INR" json:"currency"`
	Source      string      `gorm:"type:varchar(16);not null;default:manual" json:"source"`
	Mode        string      `json:"mode"`
	CardNetwork string      `json:"card_network"`
	Category    string      `json:"category"`
	Merchant    string      `json:"merchant"`
	PurposeType string      `json:"purpose_type"`
	Tag         string      `json:"tag"`
	Tags        StringArray `gorm:"type:jsonb" json:"tags"`
	Notes       string      `json:"notes"`
	// Date stays a YYYY-MM-DD string in JSON while PostgreSQL stores and
	// compares it as a real DATE. Writers validate the API form before save.
	Date             string     `gorm:"type:date;not null" json:"date"`
	Time             string     `json:"time"`
	SourceText       string     `json:"source_text"`
	Attachment       string     `json:"attachment"`
	RefundableAmount *Money     `gorm:"type:numeric(19,2)" json:"refundable_amount,omitempty"`
	RefundExpectedOn *string    `gorm:"type:text" json:"refund_expected_on,omitempty"`
	RefundReminderAt *time.Time `gorm:"index" json:"refund_reminder_at,omitempty"`
	RefundStatus     *string    `gorm:"type:varchar(16);index" json:"refund_status,omitempty"`
	// When the refund was marked received or written off.
	RefundResolvedAt *time.Time `json:"refund_resolved_at,omitempty"`
	// On a refundable expense: the income entry that recorded the money
	// coming back. On that income entry: the expense it refunds. Plain ids on
	// purpose — a GORM relation would add a NO ACTION key; the ON DELETE SET
	// NULL keys come from runtime SQL (migrations/0087).
	RefundEntryID   *uint `json:"refund_entry_id,omitempty"`
	RefundOfEntryID *uint `json:"refund_of_entry_id,omitempty"`
	// How a shared refund cut the friends' shares of the expense's split, so
	// the screen can say so and an undo can put them back.
	RefundSplit    *RefundSplitAdjustment `gorm:"type:jsonb" json:"refund_split,omitempty"`
	IdempotencyKey *string                `gorm:"type:varchar(128);uniqueIndex:idx_entries_user_idempotency" json:"-"`
	AccountID      *uint                  `gorm:"index" json:"account_id"`
	Account        *Account               `json:"account,omitempty" gorm:"foreignKey:AccountID"`
	// The occasion this expense was for, if any. No GORM relation on purpose:
	// the events table and this foreign key come from runtime SQL, which runs
	// after AutoMigrate. See migrations/0064_create_events.sql.
	EventID *uint `gorm:"index" json:"event_id"`
	// The savings goal this set-aside (or investment) counts towards, if any.
	// Like EventID, the foreign key comes from runtime SQL (migrations/0092).
	GoalID *uint `gorm:"index" json:"goal_id"`

	UserID uint `gorm:"uniqueIndex:idx_entries_user_idempotency" json:"user_id"`
	User   User `json:"-" gorm:"foreignKey:UserID"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// See CalendarDay. Both dialects hand a DATE back as an RFC3339 timestamp, so
// the JSON contract is only YYYY-MM-DD because this puts it back.
func (entry *Entry) AfterFind(_ *gorm.DB) error {
	entry.Date = CalendarDay(entry.Date)
	return nil
}

type StringArray []string

func (sa StringArray) Value() (driver.Value, error) {
	if len(sa) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(sa)
}

func (sa *StringArray) Scan(value interface{}) error {
	if value == nil {
		*sa = nil
		return nil
	}
	var data []byte
	switch v := value.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		return fmt.Errorf("unsupported type for StringArray: %T", value)
	}
	if len(data) == 0 {
		*sa = nil
		return nil
	}
	return json.Unmarshal(data, sa)
}

// RefundSplitAdjustment records a received refund shared with the people an
// expense was split with: each friend's share fell by their part of it.
type RefundSplitAdjustment struct {
	BillID uint                  `json:"bill_id"`
	Amount Money                 `json:"amount"`
	Shares []RefundSplitShareCut `json:"shares"`
}

type RefundSplitShareCut struct {
	FriendID uint  `json:"friend_id"`
	Before   Money `json:"before"`
	After    Money `json:"after"`
}

func (adjustment RefundSplitAdjustment) Value() (driver.Value, error) {
	return json.Marshal(adjustment)
}

func (adjustment *RefundSplitAdjustment) Scan(value interface{}) error {
	var data []byte
	switch v := value.(type) {
	case nil:
		return nil
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		return fmt.Errorf("unsupported type for RefundSplitAdjustment: %T", value)
	}
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, adjustment)
}
