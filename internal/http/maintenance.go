package http

import (
	"fmt"
	"log"
	"sync"
	"time"

	"finnri/internal/billing"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/monitoring"
	"gorm.io/gorm/clause"
)

var maintenanceState struct {
	sync.RWMutex
	LastRunAt *time.Time
	LastError string
}

type maintenanceResult struct {
	ExpiredCreditGrants     int
	AnonymousGuestRetention billing.AnonymousGuestRetentionResult
	// UploadSweepError is why the upload sweep failed or refused to act. It does
	// not fail the run: the jobs before it are done, and their counts are logged.
	UploadSweepError error
}

func startMaintenanceJobs(jobs *backgroundJobs, cfg *config.Config) {
	if cfg == nil || !cfg.MaintenanceJobsEnabled {
		return
	}
	interval := time.Duration(cfg.MaintenanceIntervalHours) * time.Hour
	if interval <= 0 {
		interval = 24 * time.Hour
	}

	jobs.start("maintenance", interval, func() {
		runMaintenanceAndLog(cfg)
	})
}

func runMaintenanceAndLog(cfg *config.Config) {
	result, err := runMaintenanceOnce(cfg)
	now := time.Now().UTC()
	maintenanceState.Lock()
	maintenanceState.LastRunAt = &now
	if err != nil {
		maintenanceState.LastError = err.Error()
		maintenanceState.Unlock()
		monitoring.ReportFailure("maintenance", err)
		return
	}
	maintenanceState.LastError = ""
	if result.UploadSweepError != nil {
		// Still shown on the admin page, without hiding the counts below.
		maintenanceState.LastError = fmt.Sprintf("sweep uploads: %v", result.UploadSweepError)
	}
	maintenanceState.Unlock()
	log.Printf(
		"maintenance jobs completed: expired_credit_grants=%d anonymous_guest_ai_usage=%d anonymous_guest_limit_events=%d anonymous_guest_daily_usage=%d anonymous_guest_keys=%d anonymous_guest_credit_ledger=%d anonymous_guest_credit_grants=%d",
		result.ExpiredCreditGrants,
		result.AnonymousGuestRetention.AIUsageEvents,
		result.AnonymousGuestRetention.AIUsageLimitEvents,
		result.AnonymousGuestRetention.DailyCreditUsage,
		result.AnonymousGuestRetention.GuestUsageKeys,
		result.AnonymousGuestRetention.CreditLedger,
		result.AnonymousGuestRetention.CreditGrants,
	)
}

func runMaintenanceOnce(cfg *config.Config) (maintenanceResult, error) {
	if cfg == nil {
		return maintenanceResult{}, fmt.Errorf("config is required")
	}
	retentionDays := cfg.AnonymousGuestRetentionDays
	if retentionDays <= 0 {
		retentionDays = int(billing.AnonymousGuestRetention / (24 * time.Hour))
	}

	service := billing.NewCreditService(database.DB)
	expired, err := service.ExpireCredits()
	if err != nil {
		return maintenanceResult{}, fmt.Errorf("expire credits: %w", err)
	}
	retention, err := service.PurgeAnonymousGuestUsage(time.Duration(retentionDays) * 24 * time.Hour)
	if err != nil {
		return maintenanceResult{}, fmt.Errorf("purge anonymous guest usage: %w", err)
	}
	if _, err := purgeOldProductEvents(time.Now().UTC()); err != nil {
		return maintenanceResult{}, fmt.Errorf("purge old product events: %w", err)
	}
	if err := database.DB.Where("created_at < ?", time.Now().UTC().Add(-productEventRetention)).
		Delete(&models.ProductInstall{}).Error; err != nil {
		return maintenanceResult{}, fmt.Errorf("purge old product installs: %w", err)
	}
	if err := rollupAdminDailyMetrics(time.Now().UTC().AddDate(0, 0, -1)); err != nil {
		return maintenanceResult{}, fmt.Errorf("roll up admin metrics: %w", err)
	}
	if err := recountDailyActiveUsersOnce(); err != nil {
		return maintenanceResult{}, fmt.Errorf("recount daily active users: %w", err)
	}
	// Last, so a problem with the files never holds up the work above. A sweep
	// that fails or refuses is logged and reported, and the run still counts.
	uploads, sweepErr := sweepUploads(uploadSweepOptionsFrom(cfg, time.Now().UTC()))
	log.Printf("upload_sweep mode=%s recorded=%d unused=%d unused_bytes=%d marked=%d trashed=%d deferred=%d purged=%d restored=%d in_trash=%d refusal=%q unrecognised_files=%d",
		cfg.UploadSweepMode, uploads.Recorded, uploads.Candidates, uploads.CandidateSize, uploads.Marked, uploads.Trashed,
		uploads.Deferred, uploads.Purged, uploads.Restored, uploads.InTrash, uploads.Refusal, uploads.Unrecorded)
	if sweepErr != nil {
		log.Printf("upload_sweep_failed mode=%s err=%v", cfg.UploadSweepMode, sweepErr)
	}
	return maintenanceResult{ExpiredCreditGrants: expired, AnonymousGuestRetention: retention, UploadSweepError: sweepErr}, nil
}

func rollupAdminDailyMetrics(day time.Time) error {
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	active := len(activeUserIDs(start, end, false))
	var events []models.AIUsageEvent
	if err := database.DB.Where("started_at >= ? AND started_at < ?", start, end).Find(&events).Error; err != nil {
		return err
	}
	row := models.AdminDailyMetric{MetricDate: start.Format("2006-01-02"), ActiveUsers: active}
	for _, event := range events {
		row.AIEvents++
		row.AICredits += event.FinalCredits
		if event.Status == "succeeded" {
			row.SuccessfulAIEvents++
		}
		cost := event.EstimatedCostUSDMicros
		if event.ActualCostUSDMicros != nil {
			cost = *event.ActualCostUSDMicros
		}
		row.AICostUSDMicros += cost
	}
	return database.DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "metric_date"}}, DoUpdates: clause.AssignmentColumns([]string{"active_users", "ai_events", "ai_credits", "ai_cost_usd_micros", "successful_ai_events", "updated_at"})}).Create(&row).Error
}

// Daily active users were first rolled up counting test accounts and admin
// console sign-ins. Recount every stored day once under today's definition so
// the series doesn't drop on the day the definition changed. Only
// active_users is rewritten: the AI columns must keep their original values,
// because old anonymous guest AI events have since been purged.
const recountDailyActiveUsersRepair = "admin_daily_metrics_real_active_users"

func recountDailyActiveUsersOnce() error {
	if !database.DB.Migrator().HasTable("schema_repairs") {
		return nil
	}
	var done int64
	if err := database.DB.Table("schema_repairs").Where("name = ?", recountDailyActiveUsersRepair).Count(&done).Error; err != nil {
		return err
	}
	if done > 0 {
		return nil
	}
	var rows []models.AdminDailyMetric
	if err := database.DB.Select("id, metric_date").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		day, err := time.Parse("2006-01-02", models.CalendarDay(row.MetricDate))
		if err != nil {
			return fmt.Errorf("metric date %q: %w", row.MetricDate, err)
		}
		active := len(activeUserIDs(day, day.AddDate(0, 0, 1), false))
		if err := database.DB.Model(&models.AdminDailyMetric{}).Where("id = ?", row.ID).Update("active_users", active).Error; err != nil {
			return err
		}
	}
	return database.DB.Exec("INSERT INTO schema_repairs (name) VALUES (?) ON CONFLICT DO NOTHING", recountDailyActiveUsersRepair).Error
}
