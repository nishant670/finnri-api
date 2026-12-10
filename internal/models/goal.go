package models

import (
	"time"

	"gorm.io/gorm"
)

// Goal is something the user is saving towards: a name, a target in rupees,
// and either a month to reach it by or an amount to put aside each month.
//
// Finnri never holds or moves money, so a goal is earmark-and-watch. Its
// progress counts only money the user logged as set aside for it (entries
// with purpose "savings" and this goal) and instalments of an investment
// linked to it, plus the amount they said they already had. Money that was
// merely not spent never counts.
//
// The table and the foreign keys pointing at it come from runtime SQL (see
// migrations/0092_add_savings_goals.sql), not AutoMigrate, so that deleting a
// goal sets entries.goal_id and subscriptions.goal_id to NULL instead of
// being blocked by a NO ACTION key.
type Goal struct {
	ID     uint   `gorm:"primaryKey" json:"id"`
	UserID uint   `gorm:"index;not null" json:"user_id"`
	Name   string `gorm:"type:varchar(60);not null" json:"name"`
	Emoji  string `gorm:"type:varchar(16);not null;default:''" json:"emoji"`
	Kind   string `gorm:"type:varchar(16);not null;default:other" json:"kind"`
	// TargetAmount is what the user wants to have put aside in all.
	TargetAmount Money `gorm:"type:numeric(19,2);not null" json:"target_amount"`
	// TargetDate is the last day of the month the user wants to get there by.
	// A goal has a date, a monthly amount, or both.
	TargetDate     *string `gorm:"type:date" json:"target_date"`
	MonthlyAmount  *Money  `gorm:"type:numeric(19,2)" json:"monthly_amount"`
	StartingAmount Money   `gorm:"type:numeric(19,2);not null;default:0" json:"starting_amount"`
	Status         string  `gorm:"type:varchar(16);not null;default:active" json:"status"`
	// At most one goal per user is pinned; it is the one Home shows.
	Pinned     bool       `gorm:"not null;default:false" json:"pinned"`
	AchievedAt *time.Time `json:"achieved_at"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

const (
	GoalStatusActive   = "active"
	GoalStatusPaused   = "paused"
	GoalStatusAchieved = "achieved"
	GoalStatusArchived = "archived"
)

// GoalKinds and GoalStatuses build the CHECK constraints in schema.go.
var (
	GoalKinds    = []string{"trip", "emergency", "gadget", "vehicle", "home", "education", "wedding", "other"}
	GoalStatuses = []string{GoalStatusActive, GoalStatusPaused, GoalStatusAchieved, GoalStatusArchived}
)

// See Entry.AfterFind: a DATE comes back as a timestamp in both dialects.
func (goal *Goal) AfterFind(_ *gorm.DB) error {
	if goal.TargetDate != nil {
		day := CalendarDay(*goal.TargetDate)
		goal.TargetDate = &day
	}
	return nil
}
