package models

import "time"

// CreditRequest is a person asking the team for free AI credits, with how
// many they want and why. An admin gifts them (possibly a different amount)
// or declines with a fixed reply. A person has at most one pending request.
type CreditRequest struct {
	ID     uint `gorm:"primaryKey" json:"id"`
	UserID uint `gorm:"index;not null" json:"user_id"`
	User   User `json:"-" gorm:"foreignKey:UserID"`
	// Credits is what they asked for; CreditsGranted what an admin gave.
	Credits        int    `gorm:"not null" json:"credits"`
	Reason         string `gorm:"type:text;not null" json:"reason"`
	Status         string `gorm:"type:varchar(16);index;not null;default:pending" json:"status"`
	CreditsGranted int    `gorm:"not null;default:0" json:"credits_granted"`
	// Reply is the fixed text a declined request gets, shown to the person.
	Reply            string     `gorm:"type:text;not null;default:''" json:"reply"`
	GrantExpiresAt   *time.Time `json:"grant_expires_at,omitempty"`
	DecidedByAdminID *uint      `json:"decided_by_admin_id,omitempty"`
	DecidedAt        *time.Time `json:"decided_at,omitempty"`
	CreatedAt        time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

const (
	CreditRequestPending   = "pending"
	CreditRequestApproved  = "approved"
	CreditRequestDeclined  = "declined"
	CreditRequestCancelled = "cancelled"
)

// CreditRequestStatuses builds the status CHECK in schema.go.
var CreditRequestStatuses = []string{CreditRequestPending, CreditRequestApproved, CreditRequestDeclined, CreditRequestCancelled}
