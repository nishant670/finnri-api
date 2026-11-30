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
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// The sweep removes stored files that nothing in the database mentions. A
// removed file cannot be brought back, so everything here leans towards keeping:
//
//   - it removes only when the mode is exactly "delete";
//   - it considers only files it has a record of, so a fresh, restored or wrong
//     database removes nothing it does not know about;
//   - it searches every text column of every table, not the four known to hold
//     files, so a place added later protects its files without being listed;
//   - one search that fails stops the whole run;
//   - a file must be older than the grace period, then be found unused again at
//     least uploadSweepConfirmAfter later;
//   - a run that finds none of the files on the volume in use refuses to remove
//     any, and no run removes more than its cap.
//
// The record alone is no protection against the wrong database: the backfill
// records whatever is on the volume. Before turning delete on, read a report run.
const (
	uploadSweepConfirmAfter = 7 * 24 * time.Hour
	// minUploadSweepGrace is the floor under UPLOAD_SWEEP_GRACE_DAYS. The app
	// can send an uploaded file's address up to seven days after uploading it.
	minUploadSweepGrace = 14 * 24 * time.Hour
	uploadStemLength    = 32
	// uploadSweepReportedNames is how many unused files a report run names.
	uploadSweepReportedNames = 50
)

var errUploadSweepNothingInUse = errors.New("upload sweep refused: no file on this volume is mentioned anywhere in the database")

type uploadSweepOptions struct {
	Mode       string
	Grace      time.Duration
	MaxDeletes int
	Now        time.Time
}

func uploadSweepOptionsFrom(cfg *config.Config, now time.Time) uploadSweepOptions {
	return uploadSweepOptions{
		Mode:       cfg.UploadSweepMode,
		Grace:      time.Duration(cfg.UploadSweepGraceDays) * 24 * time.Hour,
		MaxDeletes: cfg.UploadSweepMaxDeletes,
		Now:        now,
	}
}

type uploadSweepResult struct {
	// Recorded is how many older files this run added to the table.
	Recorded int
	// Candidates are recorded files past the grace period that nothing mentions.
	Candidates    int
	CandidateSize int64
	Marked        int
	Deleted       int
	// Unrecorded counts files on the volume the server did not name.
	Unrecorded int
}

// sweepUploads records any unrecorded files, then, unless the mode is off,
// counts the unused ones. Only the delete mode marks or removes anything.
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

	cutoff := options.Now.Add(-grace)
	var candidates []models.Upload
	inUse := 0
	for _, upload := range uploads {
		if mentioned[uploadStem(upload.Name)] {
			if onDisk[upload.Name] != nil {
				inUse++
			}
			if remove && upload.UnreferencedSince != nil {
				if err := setUnreferencedSince(upload.Name, nil); err != nil {
					return result, err
				}
			}
			continue
		}
		file := onDisk[upload.Name]
		if upload.CreatedAt.After(cutoff) || (file != nil && file.ModTime().After(cutoff)) {
			continue
		}
		candidates = append(candidates, upload)
		result.Candidates++
		result.CandidateSize += upload.SizeBytes
		// So a report run can be checked against the database before delete
		// is ever turned on.
		if !remove && result.Candidates <= uploadSweepReportedNames {
			log.Printf("upload_sweep_unused file=%s bytes=%d uploaded=%s", upload.Name, upload.SizeBytes, upload.CreatedAt.UTC().Format(time.RFC3339))
		}
	}
	if !remove || len(candidates) == 0 {
		return result, nil
	}
	if inUse == 0 {
		return result, errUploadSweepNothingInUse
	}

	for _, upload := range candidates {
		if upload.UnreferencedSince == nil {
			if err := setUnreferencedSince(upload.Name, &options.Now); err != nil {
				return result, err
			}
			result.Marked++
			continue
		}
		if options.Now.Sub(*upload.UnreferencedSince) < uploadSweepConfirmAfter || result.Deleted >= options.MaxDeletes {
			continue
		}
		// Asked again at the last moment, in case a record took it since the search.
		references, err := uploadReferences(upload.Name)
		if err != nil {
			return result, err
		}
		if len(references) > 0 {
			continue
		}
		name, ok := safeUploadName(upload.Name)
		if !ok {
			continue
		}
		if err := os.Remove(filepath.Join(uploadDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("upload_sweep_remove_failed file=%s err=%v", name, err)
			continue
		}
		log.Printf("upload_sweep_removed file=%s bytes=%d uploaded=%s", name, upload.SizeBytes, upload.CreatedAt.UTC().Format(time.RFC3339))
		forgetUpload(name)
		result.Deleted++
	}
	return result, nil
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
