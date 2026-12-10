package http

// The sweep removes files, and on PostgreSQL it finds the columns to search with
// different SQL from the SQLite the other tests use. These tests prove it, the
// backfill, the per-account limit and the lookup indexes against the real
// migration. They are skipped without a server:
//
//	TEST_POSTGRES_DSN='postgres://user@127.0.0.1:5432/postgres?sslmode=disable' \
//		go test ./internal/http -run Postgres
//
// Each creates its own database there and drops it afterwards.

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

func usePostgresUploadDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set TEST_POSTGRES_DSN to run the PostgreSQL upload tests")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	quiet := func() *gorm.Config { return &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)} }
	admin, err := gorm.Open(postgres.Open(dsn), quiet())
	if err != nil {
		t.Fatalf("connect to test PostgreSQL: %v", err)
	}
	name := fmt.Sprintf("finnri_upload_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)").Error; err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
		if handle, err := admin.DB(); err == nil {
			_ = handle.Close()
		}
	})

	parsed.Path = "/" + name
	db, err := gorm.Open(postgres.Open(parsed.String()), quiet())
	if err != nil {
		t.Fatalf("connect to %s: %v", name, err)
	}
	handle, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	handle.SetMaxOpenConns(20)
	previous := database.DB
	database.DB = db
	t.Cleanup(func() {
		_ = handle.Close()
		database.DB = previous
	})
	// Twice: a deploy runs the migration over what the last one left.
	for run := 1; run <= 2; run++ {
		if err := database.Migrate(); err != nil {
			t.Fatalf("migration run %d: %v", run, err)
		}
	}
	return db
}

func postgresUser(t *testing.T, label string) models.User {
	t.Helper()
	user := models.User{UUID: label + "-uuid", Username: label}
	mustCreate(t, &user)
	return user
}

func TestPostgresBackfillAndSweepKeepEveryMentionedFile(t *testing.T) {
	db := usePostgresUploadDatabase(t)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	owner, other := postgresUser(t, "owner"), postgresUser(t, "other")
	exec := func(statement string, values ...any) {
		t.Helper()
		if err := db.Exec(statement, values...).Error; err != nil {
			t.Fatal(err)
		}
	}
	entry := func(user uint, attachment, notes string) {
		mustCreate(t, &models.Entry{
			UserID: user, Title: "e", Type: "expense", Amount: 100, Currency: "INR", Source: "manual",
			Mode: "Cash", Category: "Food & Drinks", Date: "2026-11-01", Attachment: attachment, Notes: notes,
		})
	}

	kept := map[string]string{}
	hold := func(label string, record func(url string)) {
		file := oldFile(t, 90*day)
		kept[label] = file
		record(file)
	}
	hold("entry", func(u string) { entry(owner.ID, u, "") })
	hold("split bill", func(u string) {
		mustCreate(t, &models.SplitBill{UserID: other.ID, Title: "b", TotalAmount: 100, Currency: "INR", Date: "2026-11-01", Attachment: u})
	})
	hold("group photo", func(u string) {
		mustCreate(t, &models.SplitGroup{UserID: owner.ID, Name: "g", Kind: "trip", PhotoURL: u})
	})
	hold("feedback, in jsonb", func(u string) {
		mustCreate(t, &models.Feedback{UserID: other.ID, Type: "bug", Title: "t", Message: "m", Impact: "high",
			Attachments: models.StringArray{"/uploads/another.png", u}})
	})
	hold("profile picture", func(u string) { exec("UPDATE users SET profile_image = ? WHERE id = ?", u, owner.ID) })
	hold("a note", func(u string) { entry(owner.ID, "", "the bill is at "+u) })
	hold("capital spelling", func(u string) { entry(owner.ID, "/uploads/"+strings.ToUpper(filepath.Base(u)), "") })
	hold("encoded spelling", func(u string) {
		name := filepath.Base(u)
		entry(owner.ID, "/uploads/%"+hexByte(name[0])+name[1:], "")
	})
	hold("the audit log's jsonb", func(u string) {
		exec(`INSERT INTO admin_audit_log (actor, action, payload) VALUES ('test', 'a', jsonb_build_object('file', ?::text))`, u)
	})
	hold("a table added later, in a text array", func(u string) {
		exec(`CREATE TABLE later_feature (files TEXT[])`)
		exec(`INSERT INTO later_feature VALUES (ARRAY['x', ?])`, u)
	})
	hold("another schema", func(u string) {
		exec(`CREATE SCHEMA archive`)
		exec(`CREATE TABLE archive."Old Rows" ("File Name" VARCHAR(500))`)
		exec(`INSERT INTO archive."Old Rows" VALUES (?)`, u)
	})
	orphan := oldFile(t, 90*day)
	young := oldFile(t, 5*day)

	total := len(kept) + 2
	if recorded, err := backfillUploadRecords(); err != nil || recorded != total {
		t.Fatalf("recorded %d, %v; want %d", recorded, err, total)
	}
	if recorded, err := backfillUploadRecords(); err != nil || recorded != 0 {
		t.Fatalf("second backfill recorded %d, %v", recorded, err)
	}
	for label, want := range map[string]struct {
		scope string
		owner uint
	}{
		"entry":              {uploadScopeEntry, owner.ID},
		"split bill":         {uploadScopeSplitBill, other.ID},
		"group photo":        {uploadScopeGroupPhoto, owner.ID},
		"feedback, in jsonb": {uploadScopeFeedback, other.ID},
	} {
		row, found := uploadRow(t, kept[label])
		if !found || row.Scope != want.scope || row.UserID == nil || *row.UserID != want.owner {
			t.Errorf("%s: found=%v scope=%q owner=%v", label, found, row.Scope, row.UserID)
		}
		if !userCanReadUpload(want.owner, filepath.Base(kept[label])) && label != "feedback, in jsonb" {
			t.Errorf("%s: its owner cannot read it", label)
		}
	}

	report := sweep(t, uploadSweepOptions{Mode: config.UploadSweepReport, Grace: 30 * day, MaxDeletes: 100, Now: time.Now().UTC()})
	if report.Candidates != 1 || report.Marked != 0 || report.Trashed != 0 || report.Purged != 0 {
		t.Fatalf("report: %+v", report)
	}
	// The report is on the rows, the whole of it, not only in the log.
	var unused []string
	if err := db.Model(&models.Upload{}).Where("sweep_verdict = ? AND sweep_checked_at IS NOT NULL", uploadVerdictUnused).
		Pluck("name", &unused).Error; err != nil {
		t.Fatal(err)
	}
	if len(unused) != 1 || unused[0] != filepath.Base(orphan) {
		t.Fatalf("report verdicts name %v as unused, want only the orphan", unused)
	}
	result := sweepTwice(t)
	if result.Trashed != 1 {
		t.Fatalf("%+v", result)
	}
	if fileExists(orphan) || !inTrash(orphan) {
		t.Fatal("the orphan was not moved to the trash")
	}
	// A second run the same day is under the same cap, counted from the rows.
	again := deleting(time.Now().UTC().Add(uploadSweepConfirmAfter + 2*time.Hour))
	again.MaxDeletes = 1
	second := oldFile(t, 90*day)
	if _, err := backfillUploadRecords(); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.Upload{}).Where("name = ?", filepath.Base(second)).
		Update("unreferenced_since", time.Now().UTC().Add(-uploadSweepConfirmAfter)).Error; err != nil {
		t.Fatal(err)
	}
	if capped := sweep(t, again); capped.Trashed != 0 || capped.Deferred != 1 {
		t.Fatalf("the cap did not hold on PostgreSQL: %+v", capped)
	}
	// Named again, it comes back; left alone for a month, it is unlinked.
	entry(owner.ID, orphan, "")
	if restored := sweep(t, deleting(time.Now().UTC().Add(uploadSweepConfirmAfter+3*time.Hour))); restored.Restored != 1 || !fileExists(orphan) {
		t.Fatalf("a named file stayed in the trash: %+v", restored)
	}
	if !fileExists(young) {
		t.Fatal("the young file was removed")
	}
	for label, file := range kept {
		if !fileExists(file) {
			t.Errorf("%s: a mentioned file was removed", label)
		}
	}
}

func TestPostgresParallelUploadsStayWithinTheLimit(t *testing.T) {
	db := usePostgresUploadDatabase(t)
	user := postgresUser(t, "busy")
	cfg := &config.Config{UploadDailyQuotaFiles: 5, UploadQuotaMB: 500}

	var wg sync.WaitGroup
	var lock sync.Mutex
	accepted := 0
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := reserveUpload(cfg, &models.Upload{Name: fmt.Sprintf("%032x.png", i), UserID: &user.ID, SizeBytes: 10, CreatedAt: time.Now().UTC()})
			switch {
			case err == nil:
				lock.Lock()
				accepted++
				lock.Unlock()
			case !errors.Is(err, errUploadDailyLimit):
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var rows int64
	if err := db.Model(&models.Upload{}).Where("user_id = ?", user.ID).Count(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if accepted > 5 || rows != int64(accepted) {
		t.Fatalf("accepted %d with %d rows, limit 5", accepted, rows)
	}
}

// The reference lookups are LIKE '%name%', which only the trigram indexes serve.
func TestPostgresReferenceLookupsUseTheTrigramIndexes(t *testing.T) {
	db := usePostgresUploadDatabase(t)
	pattern := "%" + strings.Repeat("ab", 16) + ".png%"
	for index, query := range map[string]string{
		"idx_entries_attachment_trgm":     `SELECT user_id FROM entries WHERE attachment LIKE ?`,
		"idx_split_bills_attachment_trgm": `SELECT user_id FROM split_bills WHERE attachment LIKE ?`,
		"idx_split_groups_photo_url_trgm": `SELECT user_id FROM split_groups WHERE photo_url LIKE ?`,
		"idx_feedbacks_attachments_trgm":  `SELECT user_id FROM feedbacks WHERE CAST(attachments AS TEXT) LIKE ?`,
	} {
		err := db.Transaction(func(tx *gorm.DB) error {
			// The test tables are empty, so a scan would always be cheaper.
			if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
				return err
			}
			var plan []string
			if err := tx.Raw("EXPLAIN "+query, pattern).Scan(&plan).Error; err != nil {
				return err
			}
			if !strings.Contains(strings.Join(plan, "\n"), index) {
				t.Errorf("%s not used:\n%s", index, strings.Join(plan, "\n"))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// A database that will not give pg_trgm must still deploy, without the indexes,
// and say so in the deploy log. The warning PostgreSQL raises never got there:
// the driver drops it.
func TestPostgresDeploysAndSaysSoWithoutTheTrigramExtension(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set TEST_POSTGRES_DSN to run the PostgreSQL upload tests")
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	quiet := func() *gorm.Config { return &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)} }
	admin, err := gorm.Open(postgres.Open(dsn), quiet())
	if err != nil {
		t.Fatalf("connect to test PostgreSQL: %v", err)
	}
	name := fmt.Sprintf("finnri_noext_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	// A role that may create tables but not extensions: creating a trusted
	// extension needs CREATE on the database, which it is not given.
	for _, statement := range []string{
		"CREATE ROLE " + name + " LOGIN",
		"CREATE DATABASE " + name,
	} {
		if err := admin.Exec(statement).Error; err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	t.Cleanup(func() {
		for _, statement := range []string{"DROP DATABASE " + name + " WITH (FORCE)", "DROP ROLE " + name} {
			if err := admin.Exec(statement).Error; err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
		if handle, err := admin.DB(); err == nil {
			_ = handle.Close()
		}
	})

	inDatabase := *parsed
	inDatabase.Path = "/" + name
	setup, err := gorm.Open(postgres.Open(inDatabase.String()), quiet())
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Exec("GRANT ALL ON SCHEMA public TO " + name).Error; err != nil {
		t.Fatal(err)
	}
	if handle, err := setup.DB(); err == nil {
		_ = handle.Close()
	}

	asRole := inDatabase
	asRole.User = url.User(name)
	db, err := gorm.Open(postgres.Open(asRole.String()), quiet())
	if err != nil {
		t.Skipf("the test server does not let a new role sign in without a password: %v", err)
	}
	handle, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	previous := database.DB
	database.DB = db
	var deployLog bytes.Buffer
	log.SetOutput(&deployLog)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		_ = handle.Close()
		database.DB = previous
	})

	for run := 1; run <= 2; run++ {
		if err := database.Migrate(); err != nil {
			t.Fatalf("migration run %d without pg_trgm: %v", run, err)
		}
	}
	if !strings.Contains(deployLog.String(), "pg_trgm_unavailable") {
		t.Fatalf("the deploy log does not say the extension is missing:\n%s", deployLog.String())
	}
	var indexes int64
	if err := db.Raw("SELECT COUNT(*) FROM pg_indexes WHERE indexname LIKE '%_trgm'").Scan(&indexes).Error; err != nil {
		t.Fatal(err)
	}
	if indexes != 0 {
		t.Fatalf("setup: %d trigram indexes exist, so the extension was there after all", indexes)
	}
	// Slower, still right.
	owner := postgresUser(t, "owner")
	file := strings.Repeat("ab", 16) + ".png"
	mustCreate(t, &models.Entry{
		UserID: owner.ID, Title: "e", Type: "expense", Amount: 100, Currency: "INR", Source: "manual",
		Mode: "Cash", Category: "Food & Drinks", Date: "2026-11-01", Attachment: "/uploads/" + file,
	})
	if owners, err := uploadReferenceOwners(file); err != nil || len(owners) != 1 || owners[0] != owner.ID {
		t.Fatalf("lookup without the index: %v %v", owners, err)
	}
}
