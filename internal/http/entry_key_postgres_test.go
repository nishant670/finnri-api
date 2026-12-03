package http

// What SQLite cannot show: its test handle has one connection, so two creates
// of one key never overlap there. Skipped without a PostgreSQL:
//
//	TEST_POSTGRES_DSN='postgres://user@127.0.0.1:5432/postgres?sslmode=disable' \
//		go test ./internal/http -run PostgresEntryKey
//
// The test makes its own database on that server and drops it afterwards.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"finnri/internal/database"
	"finnri/internal/models"
)

func usePostgresEntryKeyDB(t *testing.T) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("set TEST_POSTGRES_DSN to run the PostgreSQL entry key tests")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	quiet := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}
	admin, err := gorm.Open(postgres.Open(dsn), quiet)
	if err != nil {
		t.Fatalf("connect to test PostgreSQL: %v", err)
	}
	adminSQL, _ := admin.DB()
	name := fmt.Sprintf("finnri_entry_key_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Fatalf("create test database: %v", err)
	}
	parsed.Path = "/" + name
	db, err := gorm.Open(postgres.Open(parsed.String()), quiet)
	if err != nil {
		t.Fatalf("connect to %s: %v", name, err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(40)
	previous := database.DB
	database.DB = db
	t.Cleanup(func() {
		database.DB = previous
		_ = sqlDB.Close()
		if err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)").Error; err != nil {
			t.Errorf("drop test database %s: %v", name, err)
		}
		_ = adminSQL.Close()
	})
	if err := database.Migrate(); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
}

func TestPostgresEntryKeyParallelCreatesAndDeletedResends(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	owner := performJSONRequest[AuthResponse](
		t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": "pg-entry-key"}, http.StatusOK,
	)
	count := func() int64 {
		var n int64
		database.DB.Model(&models.Entry{}).Where("user_id = ?", owner.User.ID).Count(&n)
		return n
	}
	parallel := func(n int, send func() (int, string)) ([]int, []string) {
		codes, bodies := make([]int, n), make([]string, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i], bodies[i] = send()
			}()
		}
		wg.Wait()
		return codes, bodies
	}
	const key = "pg-day-total-1"

	codes, bodies := parallel(20, func() (int, string) {
		r := postWithKey(router, owner.Token, key)
		return r.Code, r.Body.String()
	})
	ids := map[uint]bool{}
	for i, code := range codes {
		if code != http.StatusCreated && code != http.StatusOK {
			t.Fatalf("parallel create %d returned %d: %s", i, code, bodies[i])
		}
		var entry models.Entry
		if err := json.Unmarshal([]byte(bodies[i]), &entry); err != nil {
			t.Fatal(err)
		}
		ids[entry.ID] = true
	}
	if len(ids) != 1 || count() != 1 {
		t.Fatalf("20 parallel sends of one key gave %d ids and %d entries, want 1 and 1", len(ids), count())
	}

	var id uint
	for got := range ids {
		id = got
	}
	performJSONRequest[map[string]any](
		t, router, http.MethodDelete, "/v1/entries/"+strconv.FormatUint(uint64(id), 10), owner.Token, nil, http.StatusOK,
	)
	codes, bodies = parallel(10, func() (int, string) {
		r := postWithKey(router, owner.Token, key)
		return r.Code, r.Body.String()
	})
	for i, code := range codes {
		if code != http.StatusConflict || !strings.Contains(bodies[i], "entry_deleted") {
			t.Fatalf("parallel resend %d after delete returned %d: %s", i, code, bodies[i])
		}
	}
	if count() != 0 {
		t.Fatalf("resends after delete wrote %d entries", count())
	}

	// A create and a cancel racing on a fresh key: exactly one wins.
	for round := range 10 {
		raceKey := fmt.Sprintf("pg-race-%d", round)
		var wg sync.WaitGroup
		var createCode int
		var cancelBody string
		wg.Add(2)
		go func() { defer wg.Done(); createCode = postWithKey(router, owner.Token, raceKey).Code }()
		go func() {
			defer wg.Done()
			got := performJSONRequest[map[string]any](
				t, router, http.MethodPost, "/v1/entry-keys/"+raceKey+"/cancel", owner.Token, nil, http.StatusOK,
			)
			raw, _ := json.Marshal(got)
			cancelBody = string(raw)
		}()
		wg.Wait()
		var saved int64
		database.DB.Model(&models.Entry{}).Where("user_id = ? AND idempotency_key = ?", owner.User.ID, raceKey).Count(&saved)
		created := createCode == http.StatusCreated
		reportedSaved := strings.Contains(cancelBody, `"saved":true`)
		if created != (saved == 1) || created != reportedSaved || (!created && createCode != http.StatusConflict) {
			t.Fatalf("round %d: create %d, cancel %s, %d saved", round, createCode, cancelBody, saved)
		}
	}
}
