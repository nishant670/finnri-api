package http

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// The sweep sets aside stored files that nothing in the database mentions, and
// unlinks them a month later. An unlinked file cannot be brought back, so
// everything here leans towards keeping:
//
//   - it touches files only when the mode is exactly "delete";
//   - it considers only files it has a record of, so a fresh, restored or wrong
//     database removes nothing it does not know about;
//   - it searches every text column of every table, not the four known to hold
//     files, so a place added later protects its files without being listed;
//   - one search that fails stops the whole run;
//   - a file must be older than the grace period, by its record and by the file
//     itself, then be found unused again at least uploadSweepConfirmAfter later;
//   - a run that finds none of the files on the volume in use, or more than a
//     set share of the recorded files unused, refuses to act at all;
//   - no more than the cap is set aside in any 24 hours, restarts included;
//   - the file is not deleted but moved to uploads/.trash. A later run that
//     finds it named puts it back; only uploadTrashKeep after the move, and only
//     if still unnamed, is it unlinked.
//
// A report run never moves a file out of uploads/ and never unlinks one; the one
// thing it does on the volume is put back a trashed file that something names.
// It records its verdict on every row, so what it found can be read from the
// table, and it clears every mark: after a spell in report mode a deleting sweep
// starts its confirming wait again.
//
// The record alone is no protection against the wrong database: the backfill
// records whatever is on the volume. Before turning delete on, read a report run.
const (
	uploadSweepConfirmAfter = 7 * 24 * time.Hour
	// uploadTrashKeep is how long a file stays in uploads/.trash before it is
	// unlinked.
	uploadTrashKeep = 30 * 24 * time.Hour
	// uploadSweepCapWindow is the stretch the cap on removals is counted over.
	uploadSweepCapWindow = 24 * time.Hour
	// defaultUploadSweepMaxShare is the share guard when none is configured.
	defaultUploadSweepMaxShare = 20
	// minUploadSweepGrace is the floor under UPLOAD_SWEEP_GRACE_DAYS. The app
	// can send an uploaded file's address up to seven days after uploading it.
	minUploadSweepGrace = 14 * 24 * time.Hour
	uploadStemLength    = 32
	// uploadSweepReportedNames is how many unused files a report run names in
	// the log. The whole list is in the table: sweep_verdict = 'unused'.
	uploadSweepReportedNames = 50

	uploadVerdictInUse  = "in_use"
	uploadVerdictRecent = "recent"
	uploadVerdictUnused = "unused"
)

// uploadTrashDir is on the same volume as the files, so a move into it is a
// rename. Its name starts with a dot: nothing that lists, serves, records or
// attaches uploads looks inside.
var uploadTrashDir = filepath.Join(uploadDir, ".trash")

var (
	errUploadSweepNothingInUse = errors.New("upload sweep refused: no file on this volume is mentioned anywhere in the database")
	errUploadSweepTooMany      = errors.New("upload sweep refused: too large a share of the recorded files look unused")
)

type uploadSweepOptions struct {
	Mode  string
	Grace time.Duration
	// MaxDeletes is the most files set aside in any uploadSweepCapWindow.
	MaxDeletes int
	// MaxSharePercent refuses a deleting run that finds more than this share of
	// the recorded files unused. Zero or less means the default; 100 or more
	// turns the check off.
	MaxSharePercent int
	Now             time.Time
}

func uploadSweepOptionsFrom(cfg *config.Config, now time.Time) uploadSweepOptions {
	return uploadSweepOptions{
		Mode:            cfg.UploadSweepMode,
		Grace:           time.Duration(cfg.UploadSweepGraceDays) * 24 * time.Hour,
		MaxDeletes:      cfg.UploadSweepMaxDeletes,
		MaxSharePercent: cfg.UploadSweepMaxSharePercent,
		Now:             now,
	}
}

type uploadSweepResult struct {
	// Recorded is how many older files this run added to the table.
	Recorded int
	// Candidates are recorded files past the grace period that nothing mentions.
	Candidates    int
	CandidateSize int64
	Marked        int
	// Trashed is how many files this run moved to uploads/.trash.
	Trashed int
	// Deferred are files ready to go that the 24-hour cap held back.
	Deferred int
	// Purged is how many files this run unlinked from uploads/.trash.
	Purged int
	// Restored is how many files this run moved back out of uploads/.trash.
	Restored int
	// InTrash is how many files are waiting in uploads/.trash after this run.
	InTrash int
	// Refusal says why a deleting run would not act: "nothing_in_use",
	// "share" or empty. A report run fills it in too.
	Refusal string
	// Unrecorded counts files on the volume the server did not name.
	Unrecorded int
}

// sweepUploads records any unrecorded files, then, unless the mode is off,
// records what it finds for each one and puts back any trashed file that is
// named. Only the delete mode marks a file, moves one to the trash or unlinks
// one.
func sweepUploads(options uploadSweepOptions) (uploadSweepResult, error) {
	var result uploadSweepResult
	recorded, err := backfillUploadRecords()
	result.Recorded = recorded
	if err != nil {
		return result, fmt.Errorf("record uploads: %w", err)
	}
	if options.Mode == config.UploadSweepOff {
		return result, nil
	}
	remove := options.Mode == config.UploadSweepDelete
	grace := max(options.Grace, minUploadSweepGrace)
	now := options.Now

	files, others, err := storedUploadFiles()
	if err != nil {
		return result, err
	}
	result.Unrecorded = others
	onDisk := make(map[string]fs.FileInfo, len(files))
	for _, file := range files {
		onDisk[file.Name()] = file
	}

	// Read the records before searching: a file uploaded during the search is
	// then not in this run at all.
	var uploads []models.Upload
	if err := database.DB.Order("created_at, name").Find(&uploads).Error; err != nil {
		return result, err
	}
	mentioned, err := mentionedUploads(database.DB, uploads)
	if err != nil {
		return result, fmt.Errorf("search for references: %w", err)
	}

	cutoff := now.Add(-grace)
	verdicts := map[string][]string{}
	var candidates, trashed []models.Upload
	var unmark, untrash []string
	inUse, live := 0, 0
	for _, upload := range uploads {
		if mentioned[uploadStem(upload.Name)] {
			present := onDisk[upload.Name] != nil
			// Something names a file that was set aside, or the database is an
			// older one from before it was: put it back.
			if !present {
				restored, err := restoreTrashedUpload(upload.Name)
				if err != nil {
					return result, err
				}
				if restored {
					log.Printf("upload_sweep_restored file=%s bytes=%d", upload.Name, upload.SizeBytes)
					result.Restored++
					present = true
				}
			}
			if present {
				inUse++
				// Back where it belongs by some other road, a restored volume say.
				if upload.TrashedAt != nil {
					untrash = append(untrash, upload.Name)
				}
			}
			if upload.UnreferencedSince != nil {
				unmark = append(unmark, upload.Name)
			}
			verdicts[uploadVerdictInUse] = append(verdicts[uploadVerdictInUse], upload.Name)
			live++
			continue
		}
		if upload.TrashedAt != nil {
			trashed = append(trashed, upload)
			verdicts[uploadVerdictUnused] = append(verdicts[uploadVerdictUnused], upload.Name)
			continue
		}
		live++
		file := onDisk[upload.Name]
		if upload.CreatedAt.After(cutoff) || (file != nil && file.ModTime().After(cutoff)) {
			if upload.UnreferencedSince != nil {
				unmark = append(unmark, upload.Name)
			}
			verdicts[uploadVerdictRecent] = append(verdicts[uploadVerdictRecent], upload.Name)
			continue
		}
		// A report run keeps no marks, so a return to delete waits afresh.
		if !remove && upload.UnreferencedSince != nil {
			unmark = append(unmark, upload.Name)
		}
		candidates = append(candidates, upload)
		verdicts[uploadVerdictUnused] = append(verdicts[uploadVerdictUnused], upload.Name)
		result.Candidates++
		result.CandidateSize += upload.SizeBytes
		if !remove && result.Candidates <= uploadSweepReportedNames {
			log.Printf("upload_sweep_unused file=%s bytes=%d uploaded=%s", upload.Name, upload.SizeBytes, upload.CreatedAt.UTC().Format(time.RFC3339))
		}
	}
	result.InTrash = len(trashed)

	// Nothing below loses anything, so it is done whatever the guards say.
	if err := updateUploads(unmark, map[string]any{"unreferenced_since": nil}); err != nil {
		return result, err
	}
	if err := updateUploads(untrash, map[string]any{"trashed_at": nil}); err != nil {
		return result, err
	}
	for verdict, names := range verdicts {
		if err := updateUploads(names, map[string]any{"sweep_verdict": verdict, "sweep_checked_at": now}); err != nil {
			return result, err
		}
	}

	maxShare := options.MaxSharePercent
	if maxShare <= 0 {
		maxShare = defaultUploadSweepMaxShare
	}
	var refusal error
	switch {
	case len(candidates)+len(trashed) == 0:
	case inUse == 0:
		result.Refusal, refusal = "nothing_in_use", errUploadSweepNothingInUse
	case len(candidates)*100 > live*maxShare:
		result.Refusal = "share"
		refusal = fmt.Errorf("%w: %d of %d, limit %d%% (UPLOAD_SWEEP_MAX_SHARE_PERCENT)", errUploadSweepTooMany, len(candidates), live, maxShare)
	}
	if !remove || len(candidates)+len(trashed) == 0 {
		return result, nil
	}
	if refusal != nil {
		return result, refusal
	}

	// What was set aside in the last 24 hours is on the rows, so a server that
	// restarts ten times in a day still stops at the cap.
	var recent int64
	if err := database.DB.Model(&models.Upload{}).
		Where("trashed_at > ?", now.Add(-uploadSweepCapWindow)).Count(&recent).Error; err != nil {
		return result, err
	}
	allowance := options.MaxDeletes - int(recent)

	for _, upload := range candidates {
		if upload.UnreferencedSince == nil {
			if err := setUnreferencedSince(upload.Name, &now); err != nil {
				return result, err
			}
			result.Marked++
			continue
		}
		if now.Sub(*upload.UnreferencedSince) < uploadSweepConfirmAfter {
			continue
		}
		if allowance <= 0 {
			result.Deferred++
			continue
		}
		name, ok := safeUploadName(upload.Name)
		if !ok {
			continue
		}
		// Asked again at the last moment, in case a record took it since the search.
		references, err := uploadReferences(name)
		if err != nil {
			return result, err
		}
		if len(references) > 0 {
			if err := setUnreferencedSince(name, nil); err != nil {
				return result, err
			}
			continue
		}
		moved, err := trashUpload(name, now)
		if err != nil {
			log.Printf("upload_sweep_trash_failed file=%s err=%v", name, err)
			continue
		}
		if !moved {
			// No such file, here or in the trash: only the record was left.
			forgetUpload(name)
			continue
		}
		log.Printf("upload_sweep_trashed file=%s bytes=%d uploaded=%s unlink_after=%s", name, upload.SizeBytes,
			upload.CreatedAt.UTC().Format(time.RFC3339), now.Add(uploadTrashKeep).UTC().Format(time.RFC3339))
		result.Trashed++
		result.InTrash++
		allowance--
	}
	if result.Marked > 0 {
		// The line to alert on: these go in uploadSweepConfirmAfter unless
		// something names them first.
		log.Printf("upload_sweep_marked files=%d trash_after=%s", result.Marked, now.Add(uploadSweepConfirmAfter).UTC().Format(time.RFC3339))
	}

	for _, upload := range trashed {
		if now.Sub(*upload.TrashedAt) < uploadTrashKeep || result.Purged >= options.MaxDeletes {
			continue
		}
		name, ok := safeUploadName(upload.Name)
		if !ok {
			continue
		}
		references, err := uploadReferences(name)
		if err != nil {
			return result, err
		}
		if len(references) > 0 {
			// The next run's search will find it and put it back.
			continue
		}
		if err := os.Remove(filepath.Join(uploadTrashDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("upload_sweep_purge_failed file=%s err=%v", name, err)
			continue
		}
		log.Printf("upload_sweep_purged file=%s bytes=%d uploaded=%s trashed=%s", name, upload.SizeBytes,
			upload.CreatedAt.UTC().Format(time.RFC3339), upload.TrashedAt.UTC().Format(time.RFC3339))
		forgetUpload(name)
		result.Purged++
		result.InTrash--
	}
	return result, nil
}

// trashUpload moves a file into uploads/.trash and notes when on its row. It
// reports false when there is no such file in either place. A file already in
// the trash, as after an older database is restored, is noted and left there.
func trashUpload(name string, now time.Time) (bool, error) {
	if err := os.MkdirAll(uploadTrashDir, 0o700); err != nil {
		return false, err
	}
	from, to := filepath.Join(uploadDir, name), filepath.Join(uploadTrashDir, name)
	renamed := true
	if err := os.Rename(from, to); errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(to); errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		} else if statErr != nil {
			return false, statErr
		}
		renamed = false
	} else if err != nil {
		return false, err
	}
	if err := database.DB.Model(&models.Upload{}).Where("name = ?", name).
		Updates(map[string]any{"trashed_at": now, "unreferenced_since": nil}).Error; err != nil {
		// Without the note the file would sit in the trash unaccounted for.
		if renamed {
			if undo := os.Rename(to, from); undo != nil {
				log.Printf("upload_sweep_untrash_failed file=%s err=%v", name, undo)
			}
		}
		return false, err
	}
	return true, nil
}

// restoreTrashedUpload moves a file back out of uploads/.trash and clears the
// note on its row. It reports false when the trash does not hold it.
func restoreTrashedUpload(name string) (bool, error) {
	name, ok := safeUploadName(name)
	if !ok {
		return false, nil
	}
	from, to := filepath.Join(uploadTrashDir, name), filepath.Join(uploadDir, name)
	if err := os.Rename(from, to); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, database.DB.Model(&models.Upload{}).Where("name = ?", name).
		Updates(map[string]any{"trashed_at": nil, "unreferenced_since": nil}).Error
}

// updateUploads sets the same values on many rows, a few hundred at a time.
func updateUploads(names []string, values map[string]any) error {
	for chunk := range slices.Chunk(names, 500) {
		if err := database.DB.Model(&models.Upload{}).Where("name IN ?", chunk).Updates(values).Error; err != nil {
			return err
		}
	}
	return nil
}

func setUnreferencedSince(name string, since *time.Time) error {
	return database.DB.Model(&models.Upload{}).Where("name = ?", name).Update("unreferenced_since", since).Error
}

func uploadStem(name string) string {
	if len(name) < uploadStemLength {
		return name
	}
	return name[:uploadStemLength]
}

type uploadSearchColumn struct{ Schema, Table, Column string }

// uploadSearchColumns lists every column that could hold a file's name, in every
// table but the record of uploads itself. A variable so a test can break it.
var uploadSearchColumns = func(db *gorm.DB) ([]uploadSearchColumn, error) {
	var columns []uploadSearchColumn
	if db.Dialector.Name() == "postgres" {
		err := db.Raw(`SELECT c.table_schema AS schema, c.table_name AS "table", c.column_name AS "column"
			FROM information_schema.columns c
			JOIN information_schema.tables t
				ON t.table_schema = c.table_schema AND t.table_name = c.table_name
			WHERE t.table_type = 'BASE TABLE'
				AND c.table_schema NOT IN ('pg_catalog', 'information_schema')
				AND c.data_type IN ('text', 'character varying', 'character', 'json', 'jsonb', 'xml', 'ARRAY', 'USER-DEFINED')
				AND c.table_name <> 'uploads'`).Scan(&columns).Error
		return columns, err
	}
	// SQLite, used by tests.
	var tables []string
	if err := db.Raw("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> 'uploads'").
		Scan(&tables).Error; err != nil {
		return nil, err
	}
	for _, table := range tables {
		var names []string
		if err := db.Raw("SELECT name FROM pragma_table_info(?)", table).Scan(&names).Error; err != nil {
			return nil, err
		}
		for _, name := range names {
			columns = append(columns, uploadSearchColumn{Table: table, Column: name})
		}
	}
	return columns, nil
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// mentionedUploads reports which of these uploads have their name anywhere in
// the database. It matches the 32 characters without the extension, in any case
// and with any URL escaping: too wide a match keeps a file, too narrow loses it.
func mentionedUploads(db *gorm.DB, uploads []models.Upload) (map[string]bool, error) {
	mentioned := make(map[string]bool, len(uploads))
	wanted := make(map[string]bool, len(uploads))
	for _, upload := range uploads {
		wanted[uploadStem(upload.Name)] = true
	}
	if len(wanted) == 0 {
		return mentioned, nil
	}
	columns, err := uploadSearchColumns(db)
	if err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, errors.New("no columns to search")
	}
	for _, column := range columns {
		table := quoteIdentifier(column.Table)
		if column.Schema != "" {
			table = quoteIdentifier(column.Schema) + "." + table
		}
		text := "CAST(" + quoteIdentifier(column.Column) + " AS TEXT)"
		query := fmt.Sprintf("SELECT %s FROM %s WHERE LENGTH(%s) >= %d", text, table, text, uploadStemLength)
		if err := scanColumn(db, query, func(value string) {
			eachUploadStem(value, func(stem string) {
				if wanted[stem] {
					mentioned[stem] = true
				}
			})
		}); err != nil {
			return nil, fmt.Errorf("%s.%s: %w", column.Table, column.Column, err)
		}
	}
	return mentioned, nil
}

func scanColumn(db *gorm.DB, query string, visit func(string)) error {
	rows, err := db.Raw(query).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			return err
		}
		visit(value.String)
	}
	return rows.Err()
}

var (
	hexRunPattern        = regexp.MustCompile(`[0-9a-f]{32,}`)
	percentEscapePattern = regexp.MustCompile(`%[0-9a-fA-F]{2}`)
)

// eachUploadStem visits every 32-character stretch of hex in the value, read
// both as written and with URL escapes decoded.
func eachUploadStem(value string, visit func(string)) {
	readings := []string{value}
	if strings.Contains(value, "%") {
		readings = append(readings, percentEscapePattern.ReplaceAllStringFunc(value, func(escape string) string {
			code, err := strconv.ParseUint(escape[1:], 16, 8)
			if err != nil {
				return escape
			}
			return string([]byte{byte(code)})
		}))
	}
	for _, reading := range readings {
		for _, run := range hexRunPattern.FindAllString(strings.ToLower(reading), -1) {
			for start := 0; start+uploadStemLength <= len(run); start++ {
				visit(run[start : start+uploadStemLength])
			}
		}
	}
}
