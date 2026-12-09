package models

import "time"

// SplitShareLink is a private link to one friend's balance (B5, "get your
// money back"). A friend opens it on finnri.app without an account and sees
// what they owe the link's owner, the shared expenses behind it, a Pay by UPI
// button and an "I've paid" button.
//
// The token is stored as is, like split group invites: the owner can send the
// same link again from Remind, which a hash could not give back. What it
// unlocks is one balance between two people, and it stops working once
// revoked, expired, or the balance is settled.
type SplitShareLink struct {
	ID        uint       `gorm:"primaryKey" json:"id"`
	UserID    uint       `gorm:"index;not null" json:"user_id"`
	FriendID  uint       `gorm:"index;not null" json:"friend_id"`
	Token     string     `gorm:"type:varchar(64);uniqueIndex;not null" json:"token"`
	ExpiresAt time.Time  `gorm:"not null" json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// SplitPaymentClaim is a friend saying, from a share link, that they paid.
//
// It is not a settlement. A settlement moves both ledgers the moment it is
// written, and this claim comes from someone without an account: nothing
// counts until the owner records it (which writes a confirmed settlement) or
// dismisses it.
type SplitPaymentClaim struct {
	ID           uint         `gorm:"primaryKey" json:"id"`
	UserID       uint         `gorm:"index;not null" json:"user_id"`
	FriendID     uint         `gorm:"index;not null" json:"friend_id"`
	ShareLinkID  uint         `gorm:"index;not null" json:"share_link_id"`
	Amount       Money        `gorm:"type:numeric(19,2);not null" json:"amount"`
	Status       string       `gorm:"type:varchar(16);not null;default:pending" json:"status"`
	SettlementID *uint        `json:"settlement_id,omitempty"`
	RespondedAt  *time.Time   `json:"responded_at,omitempty"`
	Friend       *SplitFriend `gorm:"-" json:"friend,omitempty"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

// SplitPaymentClaim.Status values.
const (
	SplitPaymentClaimPending   = "pending"
	SplitPaymentClaimRecorded  = "recorded"
	SplitPaymentClaimDismissed = "dismissed"
)

// SplitPaymentClaimStatuses builds the status CHECK in schema.go.
var SplitPaymentClaimStatuses = []string{SplitPaymentClaimPending, SplitPaymentClaimRecorded, SplitPaymentClaimDismissed}
