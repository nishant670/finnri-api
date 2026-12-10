package http

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

const (
	installEventLimitRPS   = 1
	installEventLimitBurst = 12
	installEventMaxBytes   = 2048
)

var (
	installIDPattern    = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	campaignCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

func installCampaignCode(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if campaignCodePattern.MatchString(raw) {
		return raw
	}
	return ""
}

func (s *Server) recordInstallEvent(c *gin.Context) {
	var input struct {
		ID       string `json:"install_id"`
		Event    string `json:"event"`
		Source   string `json:"utm_source"`
		Medium   string `json:"utm_medium"`
		Campaign string `json:"utm_campaign"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if !installIDPattern.MatchString(input.ID) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_install_id"})
		return
	}

	now := time.Now().UTC()
	install := models.ProductInstall{
		ID: input.ID, UTMSource: installCampaignCode(input.Source),
		UTMMedium: installCampaignCode(input.Medium), UTMCampaign: installCampaignCode(input.Campaign),
	}
	switch input.Event {
	case "app_opened":
		install.OpenedAt = &now
	case "onboarding_completed":
		install.OnboardingCompletedAt = &now
	default:
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_install_event"})
		return
	}
	if err := upsertProductInstall(database.DB.WithContext(c.Request.Context()), install); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_record_install_event"}, "failed_record_install_event", err)
		return
	}
	c.Status(http.StatusNoContent)
}

func upsertProductInstall(db *gorm.DB, install models.ProductInstall) error {
	updates := make(map[string]interface{}, 6)
	for _, key := range []string{"opened_at", "onboarding_completed_at", "signed_in_at"} {
		updates[key] = gorm.Expr("COALESCE(product_installs." + key + ", excluded." + key + ")")
	}
	for _, key := range []string{"utm_source", "utm_medium", "utm_campaign"} {
		updates[key] = gorm.Expr("COALESCE(NULLIF(product_installs." + key + ", ''), excluded." + key + ")")
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.Assignments(updates),
	}).Create(&install).Error
}

type InstallFunnelCounts struct {
	Opened              int64 `json:"opened"`
	OnboardingCompleted int64 `json:"onboarding_completed"`
	SignedIn            int64 `json:"signed_in"`
}

type installFunnelSource struct {
	Source string `json:"source"`
	InstallFunnelCounts
}

type installFunnel struct {
	InstallFunnelCounts
	Sources []installFunnelSource `json:"sources"`
}

func loadInstallFunnel(start, end time.Time) (installFunnel, error) {
	result := installFunnel{Sources: []installFunnelSource{}}
	if err := database.DB.Model(&models.ProductInstall{}).
		Where("opened_at >= ? AND opened_at < ?", start, end).
		Select(`utm_source AS source, COUNT(*) AS opened,
			COUNT(onboarding_completed_at) AS onboarding_completed,
			COUNT(signed_in_at) AS signed_in`).
		Group("utm_source").Order("opened DESC, source ASC").Scan(&result.Sources).Error; err != nil {
		return installFunnel{}, err
	}
	for _, row := range result.Sources {
		result.Opened += row.Opened
		result.OnboardingCompleted += row.OnboardingCompleted
		result.SignedIn += row.SignedIn
	}
	return result, nil
}
