package http

import (
	"fmt"
	"net/http"
	"testing"
)

// SECA-2 through the real routes: past the network's daily share of guest
// trials a new guest is still let in, with no credits, and the billing status
// the app gates captures on says so.
func TestGuestPastTheNetworkCapGetsInWithNoTrial(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t) // GUEST_TRIALS_PER_NETWORK_PER_DAY unset: 5

	credits := func(token string) int {
		status := performJSONRequest[billingStatusResponse](t, router, http.MethodGet, "/v1/billing/status", token, nil, http.StatusOK)
		return status.Credits.TotalCreditsRemaining
	}
	var tokens []string
	for i := range 6 {
		auth := performJSONRequest[AuthResponse](t, router, http.MethodPost, "/v1/auth/guest", "",
			map[string]string{"device_id": fmt.Sprintf("cap-device-%d", i)}, http.StatusOK)
		tokens = append(tokens, auth.Token)
	}
	if got := credits(tokens[0]); got != 300 {
		t.Fatalf("first guest has %d credits, want the 300 trial", got)
	}
	if got := credits(tokens[5]); got != 0 {
		t.Fatalf("sixth guest from one network has %d credits, want 0", got)
	}
	// Coming back does not hand out the trial while the network is full.
	again := performJSONRequest[AuthResponse](t, router, http.MethodPost, "/v1/auth/guest", "",
		map[string]string{"device_id": "cap-device-5"}, http.StatusOK)
	if got := credits(again.Token); got != 0 {
		t.Fatalf("sixth guest on its next visit has %d credits, want 0", got)
	}
}
