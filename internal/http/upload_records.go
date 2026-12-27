package http

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm/clause"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// What a record that takes a file says about it. A hint only.
const (
	uploadScopeEntry      = "entry"
	uploadScopeSplitBill  = "split_bill"
	uploadScopeGroupPhoto = "group_photo"
	uploadScopeFeedback   = "feedback"
	uploadScopeEMILetter  = "emi_letter"
)

// ownerlessUploadWindow is how long a file with no known owner and no record may
// still be attached. The app keeps an unconfirmed save, with the address of the
// file it uploaded, for up to seven days; one made before uploads were recorded
// has no owner to match.
const ownerlessUploadWindow = 8 * 24 * time.Hour

var (
	errUploadStorageFull = errors.New("upload_storage_full")
	errUploadDailyLimit  = errors.New("upload_daily_limit")
)

// reserveUpload records a file before it is written and refuses it if that takes
// its owner past a limit. Counting with the new row already in means two uploads
// arriving together cannot both take the last place; at the very edge both may
// be refused. A zero limit is no limit.
func reserveUpload(cfg *config.Config, upload *models.Upload) error {
	if err := database.DB.Create(upload).Error; err != nil {
		return err
	}
	if upload.UserID == nil {
		return nil
	}
	err := checkUploadQuota(cfg, *upload.UserID, upload.CreatedAt)
	if err != nil {
		forgetUpload(upload.Name)
	}
	return err
}

func checkUploadQuota(cfg *config.Config, userID uint, now time.Time) error {
	for _, limit := range []struct {
		files, megabytes int64
		since            time.Time
		refusal          error
	}{
		{cfg.UploadQuotaFiles, cfg.UploadQuotaMB, time.Time{}, errUploadStorageFull},
		{cfg.UploadDailyQuotaFiles, cfg.UploadDailyQuotaMB, now.Add(-24 * time.Hour), errUploadDailyLimit},
	} {
		if limit.files <= 0 && limit.megabytes <= 0 {
			continue
		}
		// A file a sweep has set aside no longer counts against its owner.
		query := database.DB.Model(&models.Upload{}).
			Select("COUNT(*) AS files, COALESCE(SUM(size_bytes), 0) AS bytes").
			Where("user_id = ? AND trashed_at IS NULL", userID)
		if !limit.since.IsZero() {
			query = query.Where("created_at > ?", limit.since)
		}
		var used struct{ Files, Bytes int64 }
		if err := query.Scan(&used).Error; err != nil {
			return err
		}
		if (limit.files > 0 && used.Files > limit.files) ||
			(limit.megabytes > 0 && used.Bytes > limit.megabytes<<20) {
			return limit.refusal
		}
	}
	return nil
}

func findUpload(name string) (models.Upload, bool, error) {
	var rows []models.Upload
	if err := database.DB.Where("name = ?", name).Limit(1).Find(&rows).Error; err != nil {
		return models.Upload{}, false, err
	}
	if len(rows) == 0 {
		return models.Upload{}, false, nil
	}
	return rows[0], true, nil
}

// forgetUpload drops the record of a file that is gone. A record left behind
// only counts against its owner until a sweep clears it.
func forgetUpload(name string) {
	if err := database.DB.Where("name = ?", name).Delete(&models.Upload{}).Error; err != nil {
		log.Printf("failed_forget_upload file=%s err=%v", name, err)
	}
}

// markUploadUsed notes what first took these files.
func markUploadUsed(scope string, values ...string) {
	for _, value := range values {
		path, ok := localUploadPathFromAttachment(value)
		if !ok {
			continue
		}
		name := filepath.Base(path)
		if err := database.DB.Model(&models.Upload{}).
			Where("name = ? AND referenced_at IS NULL", name).
			Updates(map[string]any{"scope": scope, "referenced_at": time.Now().UTC()}).Error; err != nil {
			log.Printf("failed_mark_upload file=%s err=%v", name, err)
		}
	}
}

// storedUploadFiles lists what is on the volume: the files this server named,
// and a count of anything else, which is never recorded or removed.
func storedUploadFiles() (named []fs.FileInfo, others int, err error) {
	entries, err := os.ReadDir(uploadDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if _, ok := safeUploadName(entry.Name()); !ok {
			others++
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		named = append(named, info)
	}
	return named, others, nil
}

// backfillUploadRecords records the files that were stored before the table
// existed. The owner is whoever's record names the file; with none it stays
// unknown. Each is dated by the file, and a second run finds nothing to do.
//
// It runs in the server rather than in the migration step, which does not see
// the volume the files are on. It reads the volume and writes only rows.
func backfillUploadRecords() (int, error) {
	files, _, err := storedUploadFiles()
	if err != nil {
		return 0, err
	}
	var known []string
	if err := database.DB.Model(&models.Upload{}).Pluck("name", &known).Error; err != nil {
		return 0, err
	}
	recordedAlready := make(map[string]bool, len(known))
	for _, name := range known {
		recordedAlready[name] = true
	}

	recorded := 0
	for _, file := range files {
		if recordedAlready[file.Name()] {
			continue
		}
		references, err := uploadReferences(file.Name())
		if err != nil {
			return recorded, err
		}
		upload := models.Upload{Name: file.Name(), SizeBytes: file.Size(), CreatedAt: file.ModTime().UTC()}
		if len(references) > 0 {
			// The first is the oldest kind of claim: see uploadReferences.
			upload.UserID, upload.Scope = &references[0].UserID, references[0].Scope
		}
		result := database.DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&upload)
		if result.Error != nil {
			return recorded, result.Error
		}
		recorded += int(result.RowsAffected)
	}
	return recorded, nil
}
