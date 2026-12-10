package models

import "time"

// ProductInstall records the first steps for an app install. It deliberately
// has no user ID, device credential, or raw referrer.
type ProductInstall struct {
	ID                    string `gorm:"primaryKey;size:36"`
	OpenedAt              *time.Time
	OnboardingCompletedAt *time.Time
	SignedInAt            *time.Time
	UTMSource             string `gorm:"column:utm_source;size:32;not null;default:''"`
	UTMMedium             string `gorm:"column:utm_medium;size:32;not null;default:''"`
	UTMCampaign           string `gorm:"column:utm_campaign;size:32;not null;default:''"`
	CreatedAt             time.Time
}
