package models

import "time"

// Upload is one file stored by POST /v1/upload.
//
// The row says who put the file there and how big it is. It does not say who may
// read it or whether it is still wanted: the records naming a file decide that.
// Scope and ReferencedAt are hints about its first use and are never grounds for
// removing anything.
type Upload struct {
	Name string `gorm:"primaryKey;type:varchar(64)" json:"-"`
	// UserID is nil when the owner is unknown (an older file no record names) or
	// has deleted their account. No foreign key: a row outlives its user.
	UserID    *uint     `json:"-"`
	Scope     string    `gorm:"type:varchar(16);not null;default:''" json:"-"`
	SizeBytes int64     `gorm:"not null;default:0" json:"-"`
	CreatedAt time.Time `gorm:"not null;index" json:"-"`
	// ReferencedAt is when a record first took the file, when that is known.
	ReferencedAt *time.Time `json:"-"`
	// UnreferencedSince is when a deleting sweep first found nothing naming the
	// file. Cleared if something names it again.
	UnreferencedSince *time.Time `json:"-"`
	// TrashedAt is when a deleting sweep moved the file to uploads/.trash. It is
	// unlinked 30 days later; until then a sweep that finds it named puts it
	// back. A trashed file does not count against its owner.
	TrashedAt *time.Time `json:"-"`
	// SweepVerdict is what the last sweep found, in report mode as well as
	// delete: in_use, recent (unused but inside the grace period) or unused.
	// SweepCheckedAt is when. See migrations/0092_add_upload_sweep_quarantine.sql.
	SweepVerdict   string     `gorm:"type:varchar(16);not null;default:''" json:"-"`
	SweepCheckedAt *time.Time `json:"-"`
}
