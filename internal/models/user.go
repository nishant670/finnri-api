package models

import (
	"encoding/json"
	"finnri/internal/identity"
	"strings"
	"time"

	"gorm.io/gorm"
)

type User struct {
	ID              uint    `gorm:"primaryKey" json:"id"`
	UUID            string  `gorm:"uniqueIndex" json:"uuid"`            // Public ID for API tokens check
	Email           *string `gorm:"uniqueIndex" json:"email,omitempty"` // Nullable unique email
	Phone           *string `gorm:"uniqueIndex" json:"phone,omitempty"` // Nullable unique phone
	PhoneNormalized string  `gorm:"type:varchar(10);index" json:"-"`    // India-first identity comparison key
	GoogleSubject   *string `gorm:"uniqueIndex" json:"-"`               // Stable Google account subject
	// DeviceID names the install a guest lives on: credits and the free trial
	// are counted against it. It is an identifier, not a credential, and it is
	// no longer sent to clients — see GuestSecretHash.
	DeviceID *string `gorm:"index" json:"-"`
	// GuestSecretHash is the SHA-256 of the random secret a guest's install
	// proves itself with. The device id used to do this job by itself: anyone
	// who read it — from a backup, a dump, a support screenshot — could open
	// that guest's records at any later time, and it was stored here in the
	// clear. Empty for accounts, and for guests whose app has not sent a
	// secret yet.
	GuestSecretHash   string `gorm:"type:char(64);not null;default:'';index" json:"-"`
	PinHash           string `json:"-"`                                       // Bcrypt hash, hidden from JSON
	BiometricsEnabled bool   `gorm:"default:false" json:"biometrics_enabled"` // User preference
	IsGuest           bool   `gorm:"default:false" json:"is_guest"`
	Username          string `gorm:"uniqueIndex" json:"username"` // Unique username
	// DisplayName is the name exactly as the person typed it when Username had
	// to differ to stay unique: a guest who joins a split group as "Rahul"
	// when other accounts already hold "Rahul" … "Rahul 6" is stored as
	// `Rahul 7` with DisplayName "Rahul" (BUG-2). Empty when Username is the
	// name itself. Clients never see it as its own field: MarshalJSON puts it
	// in `username`, and ShownName is what the API's own copy uses.
	DisplayName  string `gorm:"type:varchar(64);not null;default:''" json:"-"`
	ProfileImage string `json:"profile_image"`
	// UPIID is where friends pay this person back (B5): a share link's
	// "Pay by UPI" button carries it. Optional; empty when not set.
	UPIID string `gorm:"column:upi_id;type:varchar(64);not null;default:''" json:"upi_id"`
	// FirstWeekOff turns off the first-week cards and pushes (B3), from the
	// switch in Profile. False until the person turns it off.
	FirstWeekOff        bool       `gorm:"not null;default:false" json:"first_week_off"`
	FailedLoginAttempts int        `gorm:"default:0" json:"-"`
	LoginLockedUntil    *time.Time `gorm:"index" json:"-"`
	ConvertedAt         *time.Time `gorm:"index" json:"converted_at,omitempty"`
	LastActiveAt        *time.Time `gorm:"index" json:"last_active_at,omitempty"`
	// IsTest marks an account that is not a real customer: Google Play's
	// pre-launch robots, the team's own accounts, or one an admin flagged. It
	// only changes what the admin console counts; the account works as usual.
	IsTest       bool       `gorm:"not null;default:false;index" json:"-"`
	TestReason   string     `gorm:"type:varchar(16);not null;default:''" json:"-"`
	TestMarkedAt *time.Time `json:"-"` // when the flag was last set or cleared
	// SignupPlatform is where the account was made: android, ios or web.
	// Empty for accounts made before it was recorded (2026-11).
	SignupPlatform string    `gorm:"type:varchar(16);not null;default:''" json:"-"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	HasPin         bool      `gorm:"-" json:"has_pin"`
}

// AfterFind undoes CHAR padding. guest_secret_hash is char(64), and Postgres
// hands an empty one back as 64 spaces, which reads as "this guest already has
// a secret" and locked every guest from before secrets out of its own records.
func (user *User) AfterFind(_ *gorm.DB) error {
	user.GuestSecretHash = strings.TrimRight(user.GuestSecretHash, " ")
	return nil
}

func (user *User) BeforeSave(_ *gorm.DB) error {
	if user.Phone == nil {
		user.PhoneNormalized = ""
	} else {
		user.PhoneNormalized = identity.NormalizePhone(*user.Phone)
	}
	return nil
}

// Why an account is left out of the admin console's real-user numbers.
const (
	UserTestReasonTestLab  = "test_lab" // Google Play pre-launch report devices
	UserTestReasonInternal = "internal" // the team, family, and their own testing
	UserTestReasonManual   = "manual"   // flagged by an admin for another reason
)

// UserTestReasons is the allowed list; schema.go builds its CHECK from it.
var UserTestReasons = []string{UserTestReasonTestLab, UserTestReasonInternal, UserTestReasonManual}

// ShownName is the name to show for this account: the one typed, when the
// unique Username had to carry a counter, or else the Username itself.
func (u User) ShownName() string {
	if name := strings.TrimSpace(u.DisplayName); name != "" {
		return name
	}
	return strings.TrimSpace(u.Username)
}

// MarshalJSON sends ShownName as `username`, so every client (the app, the
// web dashboard, builds already in people's hands) shows the typed name with
// no change of its own. The unique key never leaves the server, except where
// the admin console reads Username directly.
func (u User) MarshalJSON() ([]byte, error) {
	type plain User
	out := plain(u)
	if shown := u.ShownName(); shown != "" {
		out.Username = shown
	}
	return json.Marshal(out)
}
