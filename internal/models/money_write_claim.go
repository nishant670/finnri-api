package models

// MoneyWriteClaim keeps an operation's key after the resulting row is deleted.
// It stores only a digest of the request, never payment notes or attachments.
type MoneyWriteClaim struct {
	UserID     uint   `gorm:"primaryKey;autoIncrement:false"`
	Operation  string `gorm:"primaryKey;size:32"`
	Key        string `gorm:"primaryKey;size:128"`
	Digest     string `gorm:"type:char(64);not null"`
	ResourceID uint   `gorm:"not null;default:0"`
}
