package models

import "time"

// FirstWeekStep is one moment of a new account's first week (B3,
// finnri/docs/first-week/PLAN_2026-12-09.md): day 1 "log 3", day 3 "your
// first leak", day 7 "your first week". The row is the claim on sending its
// push, unique per user and step, so a job tick or a retry never sends twice.
// Kind and Figure record what was said, for the Home card that follows.
type FirstWeekStep struct {
	ID     uint   `gorm:"primaryKey" json:"id"`
	UserID uint   `gorm:"not null" json:"user_id"`
	Step   string `gorm:"type:varchar(8);not null" json:"step"`
	// Kind is what the step said: for day 3 the leak it found ("owed",
	// "subscription", "category") or "nudge"; "skipped" when nothing was sent.
	Kind      string    `gorm:"type:varchar(16);not null;default:''" json:"kind"`
	Title     string    `gorm:"type:text;not null;default:''" json:"title"`
	Body      string    `gorm:"type:text;not null;default:''" json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// FirstWeekStep.Step values.
const (
	FirstWeekDay1 = "day1"
	FirstWeekDay3 = "day3"
	FirstWeekDay7 = "day7"
)

// FirstWeekSteps builds the step CHECK in schema.go.
var FirstWeekSteps = []string{FirstWeekDay1, FirstWeekDay3, FirstWeekDay7}
