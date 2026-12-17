package http

import (
	"context"
	"net/http/httptest"
	"net/url"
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

// slowBatchParser answers after `delay`, or gives up when the read's context
// ends first, the way the OpenAI client does. `onStart` runs when a read
// begins, so a test can walk away mid-read.
type slowBatchParser struct {
	delay   time.Duration
	reply   []byte
	onStart func()
}

func (p slowBatchParser) wait(ctx context.Context) ([]byte, ai.Usage, error) {
	if p.onStart != nil {
		p.onStart()
	}
	select {
	case <-time.After(p.delay):
		return p.reply, ai.Usage{}, nil
	case <-ctx.Done():
		return nil, ai.Usage{}, ctx.Err()
	}
}

func (p slowBatchParser) Transcribe(context.Context, string, []byte, string) (string, error) {
	return "", nil
}

func (p slowBatchParser) ParseText(ctx context.Context, _ string, _ string, _ ai.KnownNames) ([]byte, ai.Usage, error) {
	return p.wait(ctx)
}

func (p slowBatchParser) ParseTextBatch(ctx context.Context, _ string, _ string, _ ai.KnownNames) ([]byte, ai.Usage, error) {
	return p.wait(ctx)
}

// deadlineTestConfig scales the production budgets (30 s single, 75 s batch)
// down to 1 s and 2 s, so a read that takes 1.5 s is past the single budget
// and inside the batch one.
func deadlineTestConfig() *config.Config {
	return &config.Config{
		ReqTimeoutSec:           1,
		ReqTimeoutSecBatch:      2,
		TZDefault:               "Asia/Kolkata",
		MaxUploadMB:             15,
		MaxTranscriptChars:      1000,
		MaxTranscriptCharsBatch: 3000,
	}
}

// serveParseThroughRoute sends a parse through /v1/parse mounted with the same
// limits NewServer gives it, so the route's ceiling is in the chain: the
// handler alone could never show API-8.
func serveParseThroughRoute(t *testing.T, server *Server, multi bool, requestCtx context.Context) (*httptest.ResponseRecorder, models.User) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	scratch, _ := gin.CreateTestContext(httptest.NewRecorder())
	user := attachParseCreditUser(t, scratch)

	router := gin.New()
	router.POST("/v1/parse",
		func(c *gin.Context) {
			c.Set("user", &user)
			c.Set("userID", user.ID)
			c.Next()
		},
		aiReadUploadLimits(server.cfg, parseReadBudget(server.cfg)),
		server.handleParse,
	)

	form := url.Values{"hint_text": {"breakfast 180 upi, auto 60, lunch 240 cash"}}
	if multi {
		form.Set("multi", "1")
	}
	request := httptest.NewRequest("POST", "/v1/parse", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if requestCtx != nil {
		request = request.WithContext(requestCtx)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response, user
}

func parseUsageEvents(t *testing.T, userID uint) []models.AIUsageEvent {
	t.Helper()
	var events []models.AIUsageEvent
	if err := database.DB.Where("user_id = ?", userID).Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	return events
}

func threeItemBatch() []byte {
	return []byte(`{"stage":"batch","intent":"capture","over_cap_text":null,"items":[` +
		batchItem("Breakfast", 180, "UPI", "morning", false) + `,` +
		batchItem("Auto", 60, "UPI", "morning", true) + `,` +
		batchItem("Lunch", 240, "Cash", "afternoon", false) + `]}`)
}

// API-8: the route used to put a 30 s deadline on every request, and the
// handler's 75 s multi=1 context was its child, so batch reads died at 30 s.
func TestMultiParseRunsPastTheSingleReadBudget(t *testing.T) {
	server, _ := newBatchTestServer(t, "", singleMetroDraft)
	server.cfg = deadlineTestConfig()
	server.parser = slowBatchParser{delay: 1500 * time.Millisecond, reply: threeItemBatch()}

	response, user := serveParseThroughRoute(t, server, true, nil)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"items"`) {
		t.Fatalf("no batch in the answer: %s", response.Body.String())
	}
	events := parseUsageEvents(t, user.ID)
	if len(events) != 1 || events[0].Status != billing.UsageStatusSucceeded {
		t.Fatalf("usage events = %+v, want one succeeded read", events)
	}
}

// A single read keeps its own budget: the longer route ceiling is for multi=1.
func TestSingleParseIsStillCutAtItsOwnBudget(t *testing.T) {
	server, _ := newBatchTestServer(t, "", singleMetroDraft)
	server.cfg = deadlineTestConfig()
	server.parser = slowBatchParser{delay: 1500 * time.Millisecond, reply: []byte(singleMetroDraft)}

	started := time.Now()
	response, user := serveParseThroughRoute(t, server, false, nil)
	elapsed := time.Since(started)

	if response.Code != 422 || !strings.Contains(response.Body.String(), "could_not_parse") {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("single read ran %v, past its 1 s budget", elapsed)
	}
	events := parseUsageEvents(t, user.ID)
	if len(events) != 1 || events[0].Status != billing.UsageStatusFailedAfterProvider || events[0].ErrorCode != "could_not_parse" {
		t.Fatalf("usage events = %+v, want one could_not_parse read", events)
	}
}

// A batch read past its own budget is cut by the handler, not left to run on
// under the longer route ceiling.
func TestMultiParseIsCutAtTheBatchBudget(t *testing.T) {
	server, _ := newBatchTestServer(t, "", singleMetroDraft)
	server.cfg = deadlineTestConfig()
	server.cfg.ReqTimeoutSecBatch = 1
	server.cfg.ReqTimeoutSec = 1
	server.parser = slowBatchParser{delay: 3 * time.Second, reply: threeItemBatch()}

	started := time.Now()
	response, _ := serveParseThroughRoute(t, server, true, nil)
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("batch read ran %v, past its 1 s budget", elapsed)
	}
	if response.Code != 422 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
}

// A client that walks away mid-read still cancels it, and the reservation is
// released rather than charged, as before the longer ceiling.
func TestCancelledMultiParseIsReleased(t *testing.T) {
	server, _ := newBatchTestServer(t, "", singleMetroDraft)
	server.cfg = deadlineTestConfig()
	clientCtx, walkAway := context.WithCancel(context.Background())
	defer walkAway()
	server.parser = slowBatchParser{
		delay:   10 * time.Second,
		reply:   threeItemBatch(),
		onStart: func() { time.AfterFunc(100*time.Millisecond, walkAway) },
	}

	started := time.Now()
	response, user := serveParseThroughRoute(t, server, true, clientCtx)

	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("cancelled read ran %v", elapsed)
	}
	if response.Code != 499 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	events := parseUsageEvents(t, user.ID)
	if len(events) != 1 || events[0].Status != billing.UsageStatusCancelled || events[0].FinalCredits != 0 {
		t.Fatalf("usage events = %+v, want one released read", events)
	}
}

// The production budgets, end to end: what each AI read route is allowed.
func TestAIReadRouteBudgets(t *testing.T) {
	cfg := &config.Config{ReqTimeoutSec: 30, ReqTimeoutSecBatch: 75}
	if got := parseReadBudget(cfg) + aiReadInputAllowance; got != 90*time.Second {
		t.Fatalf("/v1/parse ceiling = %v, want 90s (the app waits 90 s for multi=1)", got)
	}
	if got := aiReadBudget(cfg.ReqTimeoutSec) + aiReadInputAllowance; got != 45*time.Second {
		t.Fatalf("single read ceiling = %v, want 45s (the app waits 45 s)", got)
	}
	// A batch budget below the single one never shortens /v1/parse.
	if got := parseReadBudget(&config.Config{ReqTimeoutSec: 30, ReqTimeoutSecBatch: 10}); got != 30*time.Second {
		t.Fatalf("parse budget = %v, want 30s", got)
	}
	// Unset, the handlers fall back to 30 s; so does the ceiling.
	if got := aiReadBudget(0); got != 30*time.Second {
		t.Fatalf("unset budget = %v, want 30s", got)
	}
}
