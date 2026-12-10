package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

const testInstallID = "12345678-1234-4abc-8abc-1234567890ab"

func installEventRequest(t *testing.T, router http.Handler, payload map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/analytics/install-events", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestAnonymousInstallEventsAreScopedAndRateLimited(t *testing.T) {
	useSmokeDatabase(t)
	router := NewServer(&config.Config{AuthBearer: "test-static-bearer"})
	post := func(event, source string) *httptest.ResponseRecorder {
		return installEventRequest(t, router, map[string]string{
			"install_id": testInstallID, "event": event, "utm_source": source,
		})
	}
	if response := post("app_opened", "Play_Listing"); response.Code != 204 {
		t.Fatalf("first open should work without auth, got %d %s", response.Code, response.Body)
	}
	if response := post("onboarding_completed", "untrusted later text"); response.Code != 204 {
		t.Fatal("onboarding was not recorded")
	}
	if response := post("auth_completed", ""); response.Code != 422 {
		t.Fatal("anonymous input must not mark an install signed in")
	}
	if response := installEventRequest(t, router, map[string]string{"install_id": "device-id", "event": "app_opened"}); response.Code != 422 {
		t.Fatal("accepted a non-install identifier")
	}
	var first models.ProductInstall
	if err := database.DB.First(&first).Error; err != nil || first.OpenedAt == nil ||
		first.OnboardingCompletedAt == nil || first.SignedInAt != nil || first.UTMSource != "play_listing" {
		t.Fatalf("unexpected install record: %v", err)
	}
	for range installEventLimitBurst - 4 {
		if response := post("app_opened", "later"); response.Code != 204 {
			t.Fatalf("repeat open returned %d", response.Code)
		}
	}
	response := post("app_opened", "")
	if response.Code != 429 || response.Header().Get("Retry-After") == "" {
		t.Fatalf("expected a retryable rate limit, got %d", response.Code)
	}
	var repeated models.ProductInstall
	if err := database.DB.First(&repeated).Error; err != nil ||
		repeated.UTMSource != first.UTMSource || !repeated.OpenedAt.Equal(*first.OpenedAt) {
		t.Fatal("retry changed earlier data")
	}
}

func TestPostgresFunnelIncludesInstallsWithoutUserSessions(t *testing.T) {
	usePostgresEntryKeyDB(t)
	cfg := &config.Config{MaxJSONKB: 32}
	router := NewServer(cfg)
	_, userToken := createBillingTestUserSession(t)
	_, adminToken := createAdminSessionForTest(t, models.AdminRoleOwner)

	for _, id := range []string{testInstallID, "12345678-1234-4abc-8abc-1234567890ac"} {
		if response := installEventRequest(t, router, map[string]string{
			"install_id": id, "event": "app_opened", "utm_source": "campaign",
		}); response.Code != 204 {
			t.Fatalf("app_opened: %d %s", response.Code, response.Body)
		}
	}
	if response := installEventRequest(t, router, map[string]string{
		"install_id": testInstallID, "event": "onboarding_completed",
	}); response.Code != 204 {
		t.Fatalf("onboarding: %d %s", response.Code, response.Body)
	}
	accepted := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/analytics/events", userToken,
		map[string]any{"install_id": testInstallID, "events": []productEventInput{
			{Name: "auth_completed", Label: "google"},
			{Name: "screen_opened", Label: "home"},
			{Name: "screen_opened", Label: "private_identifier"},
			{Name: "notification_permission", Label: "granted"},
		}}, http.StatusOK)
	if accepted["accepted"] != float64(3) {
		t.Fatalf("unexpected label allowlist result: %v", accepted)
	}
	funnel := performJSONRequest[struct {
		Installs installFunnel `json:"installs"`
	}](t, router, http.MethodGet, "/v1/admin/analytics/product-funnel", adminToken, nil, http.StatusOK).Installs
	if funnel.Opened != 2 || funnel.OnboardingCompleted != 1 || funnel.SignedIn != 1 ||
		len(funnel.Sources) != 1 || funnel.Sources[0].Source != "campaign" {
		t.Fatalf("unexpected install funnel: %#v", funnel)
	}
	outside, err := loadInstallFunnel(time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	if err != nil || outside.Opened != 0 {
		t.Fatalf("installs outside the requested window counted: %v (%v)", outside.Opened, err)
	}
}
