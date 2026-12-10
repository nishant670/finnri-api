package database

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestQueryLoggerKeepsBindValuesAndErrorDetailsPrivate(t *testing.T) {
	var logs bytes.Buffer
	queryLogger := newQueryLogger(log.New(&logs, "", 0))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: queryLogger})
	if err != nil {
		t.Fatal(err)
	}

	var value string
	if err := db.Raw("SELECT value FROM missing WHERE value = ?", "private bound value").Scan(&value).Error; err == nil {
		t.Fatal("query unexpectedly succeeded")
	}
	queryLogger.Trace(context.Background(), time.Now(), func() (string, int64) {
		return "INSERT INTO entries (title) VALUES ($1)", 0
	}, errors.New("constraint error with private rejected value"))

	if output := logs.String(); !strings.Contains(output, "database query failed") ||
		strings.Contains(output, "private") {
		t.Fatalf("unexpected database logs: %s", output)
	}
	logs.Reset()
	queryLogger.Trace(context.Background(), time.Now(), func() (string, int64) {
		t.Fatal("normal record miss should not be logged")
		return "", 0
	}, gorm.ErrRecordNotFound)
}
