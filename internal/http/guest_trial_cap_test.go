package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/billing"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// guestRequest sends a guest call with the proxy's headers when proxyIP is
// set, the way finnri.app's server-side proxy does.
func guestRequest(t *testing.T, router *gin.Engine, method, target, token string, body any, secret, proxyIP string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = strings.NewReader(string(raw))
	} else {
		reader = strings.NewReader("")
	}
	request := httptest.NewRequest(method, target, reader)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if proxyIP != "" {
		request.Header.Set(headerProxySecret, secret)
		request.Header.Set(headerProxyClientIP, proxyIP)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", method, target, response.Code, response.Body.String())
	}
	return response
}

func guestSignIn(t *testing.T, router *gin.Engine, device, secret, proxyIP string) string {
	t.Helper()
	var auth AuthResponse
	response := guestRequest(t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": device}, secret, proxyIP)
	if err := json.Unmarshal(response.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}
	return auth.Token
}

func guestCredits(t *testing.T, router *gin.Engine, token, secret, proxyIP string) int {
	t.Helper()
	var status billingStatusResponse
	response := guestRequest(t, router, http.MethodGet, "/v1/billing/status", token, nil, secret, proxyIP)
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status.Credits.TotalCreditsRemaining
}

// SECA-2 through the real routes: past the network's daily share of guest
// trials a new guest is still let in, with no credits, and the billing status
// the app gates captures on says so.
func TestGuestPastTheNetworkCapGetsInWithNoTrial(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t) // GUEST_TRIALS_PER_NETWORK_PER_DAY unset: 5

	var tokens []string
	for i := range 6 {
		tokens = append(tokens, guestSignIn(t, router, fmt.Sprintf("cap-device-%d", i), "", ""))
	}
	if got := guestCredits(t, router, tokens[0], "", ""); got != 300 {
		t.Fatalf("first guest has %d credits, want the 300 trial", got)
	}
	if got := guestCredits(t, router, tokens[5], "", ""); got != 0 {
		t.Fatalf("sixth guest from one network has %d credits, want 0", got)
	}
	// Coming back on the same full network does not hand it out.
	again := guestSignIn(t, router, "cap-device-5", "", "")
	if got := guestCredits(t, router, again, "", ""); got != 0 {
		t.Fatalf("sixth guest on its next visit has %d credits, want 0", got)
	}
}

const testWebProxySecret = "proxy-secret-for-tests"

func withWebProxySecret(_ *Server, cfg *config.Config) { cfg.WebProxySecret = testWebProxySecret }

// Every web request reaches the API from the web server's address. The proxy
// says which browser it relays, and that is the network counted, but only
// with the shared secret.
func TestGuestTrialCountsTheBrowserBehindTheWebProxy(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, withWebProxySecret)

	// Six browsers through one proxy: six networks, six trials.
	for i := range 6 {
		token := guestSignIn(t, router, fmt.Sprintf("web-browser-device-%d", i), testWebProxySecret, fmt.Sprintf("203.0.113.%d", 20+i))
		if got := guestCredits(t, router, token, testWebProxySecret, fmt.Sprintf("203.0.113.%d", 20+i)); got != 300 {
			t.Fatalf("browser %d behind the proxy has %d credits, want 300", i, got)
		}
	}

	// Without the secret the header is somebody's claim, and ignored: these
	// all count as the connection's own address.
	var last string
	for i := range 6 {
		last = guestSignIn(t, router, fmt.Sprintf("forged-browser-device-%d", i), "wrong", fmt.Sprintf("198.51.100.%d", i))
	}
	if got := guestCredits(t, router, last, "wrong", "198.51.100.99"); got != 0 {
		t.Fatalf("sixth guest with a forged client address has %d credits, want 0", got)
	}
}

// Review of #184: the promise that a capped guest gets the trial later. The
// app reads billing status on every Home visit; there it is granted once the
// guest's network has room.
func TestCappedGuestGetsTheTrialOnALaterStatusRead(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, withWebProxySecret)

	for i := range 5 {
		guestSignIn(t, router, fmt.Sprintf("full-network-device-%d", i), testWebProxySecret, "203.0.113.50")
	}
	capped := guestSignIn(t, router, "late-arriving-device", testWebProxySecret, "203.0.113.50")
	if got := guestCredits(t, router, capped, testWebProxySecret, "203.0.113.50"); got != 0 {
		t.Fatalf("capped guest has %d credits on the full network, want 0", got)
	}
	// Later, from a network with room (home Wi-Fi instead of the office). The
	// retry runs at most every ten minutes.
	if err := database.DB.Model(&models.GuestUsageKey{}).
		Where("guest_device_id_hash = ?", billing.HashUsageKey("late-arriving-device")).
		Update("last_seen_at", time.Now().UTC().Add(-11*time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if got := guestCredits(t, router, capped, testWebProxySecret, "198.51.100.8"); got != 300 {
		t.Fatalf("capped guest has %d credits once on a network with room, want 300", got)
	}
	// And it is granted once.
	if got := guestCredits(t, router, capped, testWebProxySecret, "192.0.2.200"); got != 300 {
		t.Fatalf("a second read changed the trial: %d credits", got)
	}
}

// Review 2 of #184: deleting a guest account deleted the usage key and the
// grant the cap counted, so sign in, delete, repeat farmed trials. The key
// stays (hash-only) and still holds the network's place.
func TestDeletingAGuestDoesNotFreeItsTrialPlace(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)

	for i := range 5 {
		device := fmt.Sprintf("deleted-guest-device-%d", i)
		guestSignIn(t, router, device, "", "")
		var user models.User
		if err := database.DB.Where("device_id = ?", device).First(&user).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := deleteUserData(database.DB, user); err != nil {
			t.Fatalf("delete guest %d: %v", i, err)
		}
	}
	var keys []models.GuestUsageKey
	database.DB.Where("trial_granted_at IS NOT NULL").Find(&keys)
	if len(keys) != 5 {
		t.Fatalf("usage keys kept after delete = %d, want 5", len(keys))
	}
	for _, key := range keys {
		// Inside the day's window the network is still needed for the cap.
		if key.IPHash == "" || key.TrialGrantID != nil {
			t.Fatalf("kept key: %+v", key)
		}
	}
	fresh := guestSignIn(t, router, "after-the-deletes-device", "", "")
	if got := guestCredits(t, router, fresh, "", ""); got != 0 {
		t.Fatalf("a new guest after five deletes got %d credits, want 0", got)
	}
	// The same device signing up again gets no second trial either.
	again := guestSignIn(t, router, "deleted-guest-device-0", "", "")
	if got := guestCredits(t, router, again, "", ""); got != 0 {
		t.Fatalf("a deleted guest's device signing up again got %d credits, want 0", got)
	}
}

// A capped guest who deletes their account had no trial and holds no place:
// nothing of theirs is kept.
func TestDeletingACappedGuestKeepsNothing(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	for i := range 6 {
		guestSignIn(t, router, fmt.Sprintf("crowded-network-device-%d", i), "", "")
	}
	var user models.User
	if err := database.DB.Where("device_id = ?", "crowded-network-device-5").First(&user).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := deleteUserData(database.DB, user); err != nil {
		t.Fatal(err)
	}
	var left int64
	database.DB.Model(&models.GuestUsageKey{}).Where("guest_device_id_hash = ?", billing.HashUsageKey("crowded-network-device-5")).Count(&left)
	if left != 0 {
		t.Fatalf("a capped guest's usage key was kept after delete")
	}
}
