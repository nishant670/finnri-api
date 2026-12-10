package models

import (
	"time"

	"gorm.io/gorm"
)

// MoneyCheckDecision is what the user said about one money-check finding:
// fixed, dismissed ("Both are real", "Not this month") or snoozed until a
// day. Keys are built so a new problem gets a new key (a second Netflix rise
// carries the new amount), so a decision never hides something new.
//
// Month and Finding keep the finding as it stood when decided (JSON, the
// API's finding shape), so "Done this month" can still show a duplicate after
// the fix deleted one of its entries. Both are optional.
//
// The table comes from runtime SQL (migrations/0093), not AutoMigrate, so the
// user key cascades rather than being GORM's NO ACTION.
type MoneyCheckDecision struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	UserID      uint      `gorm:"uniqueIndex:idx_money_check_decisions_user_key;not null" json:"user_id"`
	FindingKey  string    `gorm:"type:varchar(255);uniqueIndex:idx_money_check_decisions_user_key;not null" json:"finding_key"`
	Decision    string    `gorm:"type:varchar(16);not null" json:"decision"`
	SnoozeUntil *string   `gorm:"type:date" json:"snooze_until,omitempty"`
	Month       string    `gorm:"type:varchar(7);not null;default:''" json:"month"`
	Finding     *string   `gorm:"type:jsonb" json:"-"`
	DecidedAt   time.Time `gorm:"not null" json:"decided_at"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const (
	MoneyCheckDecisionDismissed = "dismissed"
	MoneyCheckDecisionFixed     = "fixed"
	MoneyCheckDecisionSnoozed   = "snoozed"
)

// MoneyCheckDecisions builds the CHECK constraint in schema.go.
var MoneyCheckDecisions = []string{MoneyCheckDecisionDismissed, MoneyCheckDecisionFixed, MoneyCheckDecisionSnoozed}

// See CalendarDay: a DATE comes back as a timestamp in both dialects.
func (decision *MoneyCheckDecision) AfterFind(_ *gorm.DB) error {
	if decision.SnoozeUntil != nil {
		day := CalendarDay(*decision.SnoozeUntil)
		decision.SnoozeUntil = &day
	}
	return nil
}
