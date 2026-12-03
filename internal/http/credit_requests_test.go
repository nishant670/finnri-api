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

func creditRequestUserToken(t *testing.T) string {
	t.Helper()
	_, token := createBillingTestUserSession(t)
	return token
}

// Guests get the free trial and nothing more: they see they need an account,
// and the API refuses an ask.
func TestCreditRequestNeedsAnAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	guest := feedbackGuestToken(t, router, "credit-request-guest-device")

	state := performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", guest, nil, http.StatusOK)
	if !state.RequiresAccount || state.CanRequest {
		t.Fatalf("guest state = %+v", state)
	}
	refused := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/billing/credit-requests", guest,
		map[string]any{"credits": 100, "reason": creditRequestReason}, http.StatusForbidden)
	if refused["error"] != "login_required_for_credit_request" {
		t.Fatalf("guest ask = %v", refused)
	}
	var count int64
	database.DB.Model(&models.CreditRequest{}).Count(&count)
	if count != 0 {
		t.Fatalf("a guest request was stored")
	}

	member := creditRequestUserToken(t)
	state = performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", member, nil, http.StatusOK)
	if state.RequiresAccount || !state.CanRequest {
		t.Fatalf("member state = %+v", state)
	}
}

// A person asks; the ask waits; an admin gifts a different amount; the
// person's balance grows by exactly that, once, and they are told.
func TestCreditRequestApprovedGiftsCreditsOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	token := creditRequestUserToken(t)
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
	if item["credits_remaining"] == nil || item["user"].(map[string]any)["is_guest"].(bool) {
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
	token := creditRequestUserToken(t)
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
	token := creditRequestUserToken(t)
	other := creditRequestUserToken(t)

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
	token := creditRequestUserToken(t)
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

// Review finding: withdrawing ten throwaway requests pushed the last decision
// out of the recent list and skipped the week's wait.
func TestCreditRequestWithdrawalsDoNotSkipTheWait(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	token := creditRequestUserToken(t)
	_, supportToken := createAdminSessionForTest(t, models.AdminRoleSupport)

	first := performJSONRequest[models.CreditRequest](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 100, "reason": creditRequestReason}, http.StatusCreated)
	adminCreditRequestCall(t, router, supportToken, http.MethodPost,
		"/v1/admin/credit-requests/"+strconv.Itoa(int(first.ID))+"/decline", nil, http.StatusOK)

	// Throwaway rows created after the decision, withdrawn at once.
	later := time.Now().UTC().Add(time.Minute)
	for i := 0; i < 12; i++ {
		row := models.CreditRequest{UserID: first.UserID, Credits: 10, Reason: creditRequestReason,
			Status: models.CreditRequestCancelled, CreatedAt: later.Add(time.Duration(i) * time.Second)}
		if err := database.DB.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	state := performJSONRequest[creditRequestsResponse](t, router, http.MethodGet, "/v1/billing/credit-requests", token, nil, http.StatusOK)
	if state.CanRequest || state.NextRequestAt == nil {
		t.Fatalf("withdrawals skipped the wait: %+v", state.CanRequest)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/billing/credit-requests", token,
		map[string]any{"credits": 100, "reason": creditRequestReason}, http.StatusConflict)
}

// Review finding: "Before" counted later requests and the shown one.
func TestAdminCreditRequestHistoryCountsOnlyEarlierDecisions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, _ := createBillingTestUserSession(t)
	_, viewerToken := createAdminSessionForTest(t, models.AdminRoleViewer)
	base := time.Now().UTC().Add(-30 * 24 * time.Hour)
	decided := base
	rows := []models.CreditRequest{
		{UserID: user.ID, Credits: 100, CreditsGranted: 80, Reason: creditRequestReason, Status: models.CreditRequestApproved, CreatedAt: base, DecidedAt: &decided},
		{UserID: user.ID, Credits: 100, Reason: creditRequestReason, Status: models.CreditRequestDeclined, CreatedAt: base.Add(24 * time.Hour), DecidedAt: &decided},
		{UserID: user.ID, Credits: 100, CreditsGranted: 50, Reason: creditRequestReason, Status: models.CreditRequestApproved, CreatedAt: base.Add(48 * time.Hour), DecidedAt: &decided},
	}
	for i := range rows {
		if err := database.DB.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	list := adminCreditRequestCall(t, router, viewerToken, http.MethodGet, "/v1/admin/credit-requests?status=declined", nil, http.StatusOK)
	item := list["requests"].([]any)[0].(map[string]any)
	if item["past_approved"].(float64) != 1 || item["past_credits_gifted"].(float64) != 80 || item["past_declined"].(float64) != 0 {
		t.Fatalf("declined row history = %v / %v / %v", item["past_approved"], item["past_credits_gifted"], item["past_declined"])
	}
}
