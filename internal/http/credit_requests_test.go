package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"finnri/internal/database"
	"finnri/internal/models"
)

func adminCreditRequestCall(t *testing.T, router *gin.Engine, token, method, target string, body any, status int) map[string]any {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	request := httptest.NewRequest(method, target, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer admin-test-token")
	request.Header.Set("X-Admin-Session", token)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != status {
		t.Fatalf("%s %s status = %d, want %d, body = %s", method, target, recorder.Code, status, recorder.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &out)
	return out
}

const creditRequestReason = "Out of credits mid-month, scanning bills for a family trip."

// A person asks; the ask waits; an admin gifts a different amount; the
// person's balance grows by exactly that, once, and they are told.
func TestCreditRequestApprovedGiftsCreditsOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	token := feedbackGuestToken(t, router, "credit-request-device")
	_, viewerToken := createAdminSessionForTest(t, models.AdminRoleViewer)
	_, supportToken := createAdminSessionForTest(t, models.AdminRoleSupport)

	state := performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", token, nil, http.StatusOK)
	if !state.CanRequest || len(state.Requests) != 0 || state.MaxCredits != maxCreditRequest {
		t.Fatalf("fresh state = %+v", state)
	}

	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 5, "reason": "short"}, http.StatusUnprocessableEntity)
	created := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 200, "reason": "  " + creditRequestReason + "  "}, http.StatusCreated)
	if created.Status != models.CreditRequestPending || created.Reason != creditRequestReason {
		t.Fatalf("created = %+v", created)
	}
	// One pending at a time.
	conflict := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 100, "reason": creditRequestReason}, http.StatusConflict)
	if conflict["error"] != "credit_request_pending" {
		t.Fatalf("second ask = %v", conflict)
	}

	list := adminCreditRequestCall(t, router, viewerToken, http.MethodGet, "/v1/admin/credit-requests?status=pending", nil, http.StatusOK)
	if list["pending_count"].(float64) != 1 || len(list["requests"].([]any)) != 1 {
		t.Fatalf("admin list = %v", list)
	}
	item := list["requests"].([]any)[0].(map[string]any)
	if item["credits_remaining"] == nil || !item["user"].(map[string]any)["is_guest"].(bool) {
		t.Fatalf("admin item = %v", item)
	}

	approve := "/v1/admin/credit-requests/" + strconv.Itoa(int(created.ID)) + "/approve"
	adminCreditRequestCall(t, router, viewerToken, http.MethodPost, approve, map[string]any{"credits": 150}, http.StatusForbidden)

	var user models.User
	if err := database.DB.First(&user, created.UserID).Error; err != nil {
		t.Fatal(err)
	}
	subject, _ := creditSubjectForUser(user)
	before, _ := buildCreditSummary(subject, false)

	approved := adminCreditRequestCall(t, router, supportToken, http.MethodPost, approve, map[string]any{"credits": 150}, http.StatusOK)
	if approved["status"] != models.CreditRequestApproved || approved["credits_granted"].(float64) != 150 || approved["decided_at"] == nil {
		t.Fatalf("approved = %v", approved)
	}
	// A second approve (double click, second admin) gifts nothing more.
	adminCreditRequestCall(t, router, supportToken, http.MethodPost, approve, nil, http.StatusConflict)
	adminCreditRequestCall(t, router, supportToken, http.MethodPost, "/v1/admin/credit-requests/"+strconv.Itoa(int(created.ID))+"/decline", nil, http.StatusConflict)

	after, _ := buildCreditSummary(subject, false)
	if after.TotalCreditsRemaining-before.TotalCreditsRemaining != 150 {
		t.Fatalf("balance grew by %d, want 150", after.TotalCreditsRemaining-before.TotalCreditsRemaining)
	}
	var notes []models.Notification
	database.DB.Where("user_id = ?", created.UserID).Find(&notes)
	if len(notes) != 1 || notes[0].Type != creditRequestApprovedNotification || notes[0].ActionURL != "/billing" {
		t.Fatalf("notifications = %+v", notes)
	}

	// The next ask waits a week after the decision.
	state = performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", token, nil, http.StatusOK)
	if state.CanRequest || state.NextRequestAt == nil || state.NextRequestAt.Sub(time.Now()) < 6*24*time.Hour {
		t.Fatalf("after approval state = %+v", state)
	}
	soon := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 100, "reason": creditRequestReason}, http.StatusConflict)
	if soon["error"] != "credit_request_too_soon" {
		t.Fatalf("ask during cooldown = %v", soon)
	}
}

func TestCreditRequestDeclinedGetsTheFixedReply(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	token := feedbackGuestToken(t, router, "credit-request-decline-device")
	_, supportToken := createAdminSessionForTest(t, models.AdminRoleSupport)

	created := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 500, "reason": creditRequestReason}, http.StatusCreated)
	declined := adminCreditRequestCall(t, router, supportToken, http.MethodPost,
		"/v1/admin/credit-requests/"+strconv.Itoa(int(created.ID))+"/decline", nil, http.StatusOK)
	if declined["status"] != models.CreditRequestDeclined || declined["reply"] != creditRequestDeclinedReply {
		t.Fatalf("declined = %v", declined)
	}
	var grants int64
	database.DB.Model(&models.CreditLedger{}).Where("reason_code = ?", creditRequestReasonCode).Count(&grants)
	if grants != 0 {
		t.Fatalf("a declined request granted credits")
	}
	var note models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", created.UserID, creditRequestDeclinedNotification).First(&note).Error; err != nil {
		t.Fatalf("no decline notification: %v", err)
	}
	if note.ActionURL != creditRequestActionURL {
		t.Fatalf("decline action url = %q", note.ActionURL)
	}
	state := performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", token, nil, http.StatusOK)
	if state.CanRequest || state.Requests[0].Reply != creditRequestDeclinedReply {
		t.Fatalf("after decline state = %+v", state)
	}
}

func TestCreditRequestCancelFreesTheNextAsk(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	token := feedbackGuestToken(t, router, "credit-request-cancel-device")
	other := feedbackGuestToken(t, router, "credit-request-other-device")

	created := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 50, "reason": creditRequestReason}, http.StatusCreated)
	cancel := "/v1/billing/credit-requests/" + strconv.Itoa(int(created.ID)) + "/cancel"
	// Someone else's request is not theirs to cancel.
	performJSONRequest[map[string]any](t, router, http.MethodPost, cancel, other, nil, http.StatusNotFound)
	cancelled := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, cancel, token, nil, http.StatusOK)
	if cancelled.Status != models.CreditRequestCancelled {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost, cancel, token, nil, http.StatusConflict)
	state := performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", token, nil, http.StatusOK)
	if !state.CanRequest {
		t.Fatalf("a withdrawn request should not start the wait: %+v", state)
	}
}

// Approve grants inside the request's own transaction (a savepoint on
// Postgres). Set FINNRI_SCRATCH_DATABASE_URL to a throwaway database to run it.
func TestCreditRequestApproveOnPostgres(t *testing.T) {
	dsn := os.Getenv("FINNRI_SCRATCH_DATABASE_URL")
	if dsn == "" {
		t.Skip("FINNRI_SCRATCH_DATABASE_URL not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	previous := database.DB
	database.DB = db
	t.Cleanup(func() { database.DB = previous })
	if err := database.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	token := feedbackGuestToken(t, router, "credit-request-pg-"+generateUUID())
	_, supportToken := createAdminSessionForTest(t, models.AdminRoleSupport)

	created := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 120, "reason": creditRequestReason}, http.StatusCreated)
	approve := "/v1/admin/credit-requests/" + strconv.Itoa(int(created.ID)) + "/approve"
	adminCreditRequestCall(t, router, supportToken, http.MethodPost, approve, nil, http.StatusOK)
	adminCreditRequestCall(t, router, supportToken, http.MethodPost, approve, nil, http.StatusConflict)
	var granted int64
	db.Model(&models.CreditLedger{}).Where("idempotency_key = ?", "credit-request:"+strconv.Itoa(int(created.ID))).Count(&granted)
	if granted != 1 {
		t.Fatalf("ledger grants = %d, want 1", granted)
	}
	adminCreditRequestCall(t, router, supportToken, http.MethodGet, "/v1/admin/credit-requests?status=approved", nil, http.StatusOK)
}
