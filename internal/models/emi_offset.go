package models

import "time"

// EMIOffsetAgreement is two people agreeing to set their EMIs with each other
// against one another each month, so only the difference is due.
//
// One row for a pair of people, whichever of them asked: LowUserID is the
// smaller account id. It covers every accepted EMI between the two, including
// ones added later. Asking again after a "no" or an end reuses the row.
//
// Like the friend's-EMI models, neither of these is in AutoMigrate: schema.go
// creates the tables, with the foreign keys it states.
type EMIOffsetAgreement struct {
	ID          uint       `gorm:"primaryKey" json:"id"`
	LowUserID   uint       `gorm:"uniqueIndex:idx_emi_offset_agreements_pair;not null" json:"low_user_id"`
	HighUserID  uint       `gorm:"uniqueIndex:idx_emi_offset_agreements_pair;index;not null" json:"high_user_id"`
	RequestedBy uint       `gorm:"not null" json:"requested_by"`
	Status      string     `gorm:"type:varchar(16);not null;default:pending" json:"status"`
	RequestedAt time.Time  `gorm:"not null" json:"requested_at"`
	RespondedAt *time.Time `json:"responded_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func (EMIOffsetAgreement) TableName() string { return "emi_offset_agreements" }

// Other is the person on the other side from userID.
func (agreement EMIOffsetAgreement) Other(userID uint) uint {
	if agreement.LowUserID == userID {
		return agreement.HighUserID
	}
	return agreement.LowUserID
}

// Includes says whether userID is one of the two people.
func (agreement EMIOffsetAgreement) Includes(userID uint) bool {
	return userID != 0 && (agreement.LowUserID == userID || agreement.HighUserID == userID)
}

// EMIOffsetAgreement.Status values.
const (
	EMIOffsetPending  = "pending"
	EMIOffsetAccepted = "accepted"
	EMIOffsetDeclined = "declined"
	EMIOffsetEnded    = "ended"
)

// EMIOffsetAgreementStatuses builds the status CHECK in schema.go.
var EMIOffsetAgreementStatuses = []string{
	EMIOffsetPending, EMIOffsetAccepted, EMIOffsetDeclined, EMIOffsetEnded,
}

// EMIOffset is one adjustment: the same amount taken off one month of each
// person's EMI. Its two halves are ordinary confirmed settlements, one in each
// EMI's group, carrying this row's id (SplitSettlement.EMIOffsetID). They are
// written and removed together, or both people's balances would disagree.
type EMIOffset struct {
	ID          uint `gorm:"primaryKey" json:"id"`
	AgreementID uint `gorm:"index;not null" json:"agreement_id"`
	// The month the lower-id person pays, and the one the higher-id person
	// pays. Null once that month is deleted. The pair is unique, so the minute
	// job can never adjust the same two months twice.
	LowDueID  *uint `gorm:"uniqueIndex:idx_emi_offsets_dues" json:"low_due_id,omitempty"`
	HighDueID *uint `gorm:"uniqueIndex:idx_emi_offsets_dues;index" json:"high_due_id,omitempty"`
	// What each of those EMIs was called, for the line that explains the sum.
	LowTitle  string `gorm:"type:varchar(120);not null;default:''" json:"low_title"`
	HighTitle string `gorm:"type:varchar(120);not null;default:''" json:"high_title"`
	Amount    Money  `gorm:"type:numeric(19,2);not null" json:"amount"`
	// Set when it was taken back. UndoneBy is nil when Finnri undid it because
	// one of the EMIs went away; a person's own undo is not adjusted again.
	UndoneAt  *time.Time `json:"undone_at,omitempty"`
	UndoneBy  *uint      `json:"undone_by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

func (EMIOffset) TableName() string { return "emi_offsets" }
