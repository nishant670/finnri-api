package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/ai"
	"finnri/internal/billing"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// seedAbandonedReads records reads the client walked away from after the
// provider had answered: refunded, and marked as such (SEC-12).
func seedAbandonedReads(t *testing.T, userID uint, count int) {
	t.Helper()
	seedAbandonedReadsAs(t, userID, "", count)
}

func seedAbandonedReadsAs(t *testing.T, userID uint, tag string, count int) {
	t.Helper()
	now := time.Now().UTC()
	for i := 0; i < count; i++ {
		if err := database.DB.Create(&models.AIUsageEvent{
			UserID:     &userID,
			RequestID:  fmt.Sprintf("%s-abandoned%s-%d", t.Name(), tag, i),
			ActionCode: string(ai.ActionTransactionParseText),
			InputKind:  "text",
			Status:     billing.UsageStatusCancelled,
			ErrorCode:  aiErrorClientAbandoned,
			StartedAt:  now.Add(-time.Duration(i) * time.Second),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// SEC-12 leftover: a read abandoned after the provider answered is refunded,
// but the provider was paid. Two count as one strike, and each counts in full
// toward the cap on actual unbilled reads.
func TestFailureCooldownCountsAbandonedReads(t *testing.T) {
	cfg := &config.Config{
		AIFailedParseCooldownThreshold: 5,
		AIFailedParseCooldownWindowMin: 15,
		AIFailedParseCooldownMinutes:   10,
	}
	for _, tc := range []struct {
		name      string
		abandoned int
		failed    int
		cancelled int // cancelled before any provider answer: not counted
		others    int // abandoned by someone else
		paused    bool
		strikes   int64
	}{
		{"nine abandoned", 9, 0, 0, 0, false, 4},
		{"ten abandoned", 10, 0, 0, 0, true, 5},
		{"four abandoned and three failed", 4, 3, 0, 0, true, 5},
		{"three abandoned and three failed", 3, 3, 0, 0, false, 4},
		{"plain cancellations are not counted", 0, 0, 20, 0, false, 0},
		{"someone else's are not counted", 1, 0, 0, 20, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := newReceiptContext(t, receiptTestPNG)
			user, _ := ctx.Get("user")
			userID := user.(*models.User).ID
			seedAbandonedReads(t, userID, tc.abandoned)
			seedBatchUsage(t, userID, "", billing.UsageStatusFailedAfterProvider, tc.failed)
			seedBatchUsage(t, userID, "", billing.UsageStatusCancelled, tc.cancelled)
			other := models.User{UUID: t.Name() + "-other", Username: t.Name() + "-other"}
			if err := database.DB.Create(&other).Error; err != nil {
				t.Fatal(err)
			}
			seedAbandonedReadsAs(t, other.ID, "other", tc.others)

			active, retryAt, failures, err := activeAIFailureCooldown(billing.SubjectForUser(userID), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if active != tc.paused || failures != tc.strikes {
				t.Fatalf("paused=%v strikes=%d, want %v and %d", active, failures, tc.paused, tc.strikes)
			}
			if active && !retryAt.After(time.Now()) {
				t.Fatalf("retry at %v is not ahead", retryAt)
			}
		})
	}
}

// End to end: ten reads the client cancels after the model answered, then the
// eleventh is refused before the provider is called.
func TestAbandonedReadsPauseTheNextRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reply := []byte(`{
		"title":"Metro","amount":45,"type":"expense","currency":"INR",
		"mode":"UPI","category":"Travel","date":"2026-07-09"
	}`)
	cfg := &config.Config{
		ReqTimeoutSec:                  2,
		TZDefault:                      "Asia/Kolkata",
		AIFailedParseCooldownThreshold: 5,
		AIFailedParseCooldownWindowMin: 15,
		AIFailedParseCooldownMinutes:   10,
	}
	var user models.User
	for attempt := range 10 {
		requestContext, cancel := context.WithCancel(context.Background())
		server := &Server{cfg: cfg, parser: cancellingParser{cancel: cancel, result: reply}}
		ginContext, response := newParseTextContext("metro 45 via upi")
		ginContext.Request = ginContext.Request.WithContext(requestContext)
		if attempt == 0 {
			user = attachParseCreditUser(t, ginContext)
		} else {
			ginContext.Set("user", &user)
			ginContext.Set("userID", user.ID)
		}
		server.handleParse(ginContext)
		cancel()
		if ginContext.Writer.Status() != 499 {
			t.Fatalf("read %d: status = %d, body = %s", attempt+1, ginContext.Writer.Status(), response.Body.String())
		}
	}
	var marked int64
	database.DB.Model(&models.AIUsageEvent{}).
		Where("user_id = ? AND status = ? AND error_code = ?", user.ID, billing.UsageStatusCancelled, aiErrorClientAbandoned).
		Count(&marked)
	if marked != 10 {
		t.Fatalf("%d reads marked abandoned, want 10", marked)
	}

	called := false
	server := &Server{cfg: cfg, parser: recordingParser{called: &called, result: reply}}
	ginContext, response := newParseTextContext("metro 45 via upi")
	ginContext.Set("user", &user)
	ginContext.Set("userID", user.ID)
	server.handleParse(ginContext)

	if response.Code != http.StatusTooManyRequests || !strings.Contains(response.Body.String(), `"ai_parse_cooldown_active"`) {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if called {
		t.Fatal("the provider was called during the cooldown")
	}
}

type recordingParser struct {
	called *bool
	result []byte
}

func (p recordingParser) Transcribe(context.Context, string, []byte, string) (string, error) {
	*p.called = true
	return "", nil
}

func (p recordingParser) ParseText(context.Context, string, string, ai.KnownNames) ([]byte, ai.Usage, error) {
	*p.called = true
	return p.result, ai.Usage{}, nil
}

// SEC-12 leftover: the statement PDF upload is a paid AI read, so it gets the
// same per-address AI limit as the other AI routes.
func TestStatementUploadHasTheAIRateLimit(t *testing.T) {
	useSmokeDatabase(t)
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projectRoot(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	gin.SetMode(gin.TestMode)
	// The real routes, with an AI allowance of two requests per address.
	router := NewServer(&config.Config{
		TZDefault:      "Asia/Kolkata",
		ReqTimeoutSec:  1,
		RateLimitRPS:   0.0001,
		RateLimitBurst: 2,
		MaxJSONKB:      64,
		MaxUploadMB:    1,
	})
	auth := performJSONRequest[AuthResponse](t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{
		"device_id": "statement-upload-limit",
	}, http.StatusOK)

	codes := make([]int, 0, 3)
	for range 3 {
		request := httptest.NewRequest(http.MethodPost, "/v1/statements/999999/upload", nil)
		request.Header.Set("Authorization", "Bearer "+auth.Token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		codes = append(codes, response.Code)
	}
	if codes[0] == http.StatusTooManyRequests || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("statuses = %v, want the third refused with 429", codes)
	}
}
