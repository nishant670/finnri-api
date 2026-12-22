package models

import "time"

// SplitReminderCycle is one stretch of time in which a friend has owed the
// user ₹100 or more (SPL-AUTOREMIND). OwedSince is the India date the job
// first saw the balance there; new expenses on top don't move it. The row is
// deleted when the balance drops under ₹100, which ends the cycle: money that
// builds up again later starts a new one with a new date.
type SplitReminderCycle struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	UserID    uint   `gorm:"uniqueIndex:idx_split_reminder_cycle_pair;not null" json:"user_id"`
	FriendID  uint   `gorm:"uniqueIndex:idx_split_reminder_cycle_pair;not null" json:"friend_id"`
	OwedSince string `gorm:"type:date;not null" json:"owed_since"`
	// The last time the user tapped Remind for this friend in this cycle. A
	// stage that falls within three days of it counts as already sent.
	ManualRemindedAt *time.Time `json:"manual_reminded_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func (SplitReminderCycle) TableName() string { return "split_reminder_cycles" }

// SplitReminderSend records that one stage of one cycle is done. The unique
// (cycle_id, stage) index is the delivery guarantee, as in emi_payer_reminders:
// the job can revisit a cycle every tick and still send each stage once.
type SplitReminderSend struct {
	ID             uint      `gorm:"primaryKey" json:"id"`
	CycleID        uint      `gorm:"uniqueIndex:idx_split_reminder_send_once;not null" json:"cycle_id"`
	Stage          string    `gorm:"type:varchar(16);uniqueIndex:idx_split_reminder_send_once;not null" json:"stage"`
	Channel        string    `gorm:"type:varchar(16);not null" json:"channel"`
	NotificationID *uint     `gorm:"index" json:"notification_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

func (SplitReminderSend) TableName() string { return "split_reminder_sends" }

// The three stages, as days after OwedSince. After the last, nothing more is
// sent in that cycle.
const (
	SplitReminderDay7  = "day_7"
	SplitReminderDay14 = "day_14"
	SplitReminderDay28 = "day_28"
)

// SplitReminderStages builds the stage CHECK in schema.go.
var SplitReminderStages = []string{SplitReminderDay7, SplitReminderDay14, SplitReminderDay28}

// Who a stage went to. "manual" is a stage the user covered themselves by
// tapping Remind shortly before it: recorded, never sent. "skipped" is a stage
// that came due while it could not go out (an "I've paid" waiting, reminders
// turned off on either side, or the person on an app build too old to open
// it): recorded, never sent, so it doesn't go out late in a burst.
const (
	SplitReminderToFriend = "friend"
	SplitReminderToOwner  = "owner"
	SplitReminderManual   = "manual"
	SplitReminderSkipped  = "skipped"
)

// SplitReminderChannels builds the channel CHECK in schema.go.
var SplitReminderChannels = []string{SplitReminderToFriend, SplitReminderToOwner, SplitReminderManual, SplitReminderSkipped}

// SplitReminderOptOut is a Finnri user saying "don't remind me about money I
// owe this person". Keyed by the two accounts rather than by a friend row, so
// it holds whichever rows either of them writes. The person owed is never told.
type SplitReminderOptOut struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	UserID     uint      `gorm:"uniqueIndex:idx_split_reminder_optout_pair;not null" json:"user_id"`
	FromUserID uint      `gorm:"uniqueIndex:idx_split_reminder_optout_pair;not null" json:"from_user_id"`
	CreatedAt  time.Time `json:"created_at"`
}

func (SplitReminderOptOut) TableName() string { return "split_reminder_optouts" }
