package http

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequestFailureKeepsResponseAndLogsSafeCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	router := gin.New()
	router.Use(requestID(), reportUnhandledResponses())
	router.POST("/private/:token", func(c *gin.Context) {
		c.Set("userID", uint(42))
		fail(c, http.StatusInternalServerError, gin.H{"error": "save_failed", "message": "Try again"},
			"save_failed", errors.New("private query value"))
	})
	record := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/private/private-token", nil)
	req.Header.Set(requestIDHeader, "client-chosen-id")
	router.ServeHTTP(record, req)

	if record.Code != 500 || record.Body.String() != `{"error":"save_failed","message":"Try again"}` {
		t.Fatalf("unexpected response: %d %s", record.Code, record.Body)
	}
	id := record.Header().Get(requestIDHeader)
	if len(id) != 32 || strings.Count(logs.String(), "\n") != 1 {
		t.Fatalf("expected one correlated error log, got id %q and logs %q", id, &logs)
	}
	for _, value := range []string{id, "/private/:token", `"user_id":42`, `"operation":"save_failed"`, `"error_kind":"*errors.errorString"`} {
		if !strings.Contains(logs.String(), value) {
			t.Fatalf("missing %q in failure log", value)
		}
	}
	for _, value := range []string{"client-chosen-id", "private-token", "private query value"} {
		if strings.Contains(logs.String(), value) {
			t.Fatalf("unexpected private field %q in failure log", value)
		}
	}
}

func TestUntypedServerResponseStillHasFailureLog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	router := gin.New()
	router.Use(requestID(), reportUnhandledResponses())
	router.GET("/unavailable", func(c *gin.Context) {
		c.Status(http.StatusServiceUnavailable)
	})
	record := httptest.NewRecorder()
	router.ServeHTTP(record, httptest.NewRequest(http.MethodGet, "/unavailable", nil))
	if record.Code != 503 || !strings.Contains(logs.String(), `"operation":"server_response"`) {
		t.Fatalf("expected generic server failure diagnostic, got %d %s", record.Code, &logs)
	}
}
