package http

import (
	"net/http"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// On real PostgreSQL (TEST_POSTGRES_DSN): the B5 schema applies, the partial
// unique index holds one waiting claim per friend under concurrent taps, and
// the CHECKs refuse bad rows. SQLite applies none of these.
func TestPostgresSplitShareClaimsUnderConcurrency(t *testing.T) {
	usePostgresEntryKeyDB(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	f := shareFixture{router: router, token: token, user: user}
	f.friend = performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]any{"name": "Rahul"}, http.StatusCreated)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	link := f.link(t)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			performRawRequest(t, router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
		}()
	}
	wg.Wait()
	var pending int64
	database.DB.Model(&models.SplitPaymentClaim{}).Where("status = ?", models.SplitPaymentClaimPending).Count(&pending)
	if pending != 1 {
		t.Fatalf("%d waiting claims after 8 concurrent taps, want 1", pending)
	}

	claims := performJSONRequest[[]models.SplitPaymentClaim](t, router, http.MethodGet, "/v1/split/payment-claims", token, nil, http.StatusOK)
	path := "/v1/split/payment-claims/" + uintString(claims[0].ID) + "/record"
	var created int
	var mu sync.Mutex
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if response := performRawRequest(t, router, http.MethodPost, path, token, nil); response.Code == http.StatusCreated {
				mu.Lock()
				created++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	var settlements int64
	database.DB.Model(&models.SplitSettlement{}).Where("payment_mode = ?", "upi").Count(&settlements)
	if created != 1 || settlements != 1 {
		t.Fatalf("4 concurrent records wrote %d settlements (%d answered 201), want 1", settlements, created)
	}

	bad := models.SplitPaymentClaim{UserID: user.ID, FriendID: f.friend.ID, ShareLinkID: claims[0].ShareLinkID, Amount: 100, Status: "paid"}
	if err := database.DB.Create(&bad).Error; err == nil {
		t.Fatal("the status CHECK let a bad status in")
	}
	bad = models.SplitPaymentClaim{UserID: user.ID, FriendID: f.friend.ID, ShareLinkID: claims[0].ShareLinkID, Amount: 0, Status: models.SplitPaymentClaimDismissed}
	if err := database.DB.Create(&bad).Error; err == nil {
		t.Fatal("the amount CHECK let a zero claim in")
	}
}
