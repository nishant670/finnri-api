package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// B5: UPI IDs, private share links, "I've paid" claims.

type shareFixture struct {
	router *gin.Engine
	token  string
	user   models.User
	friend models.SplitFriend
}

func newShareFixture(t *testing.T) shareFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("username", "Nishant Munjal")
	friend := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]any{"name": "Rahul Sharma"}, http.StatusCreated,
	)
	return shareFixture{router: router, token: token, user: user, friend: friend}
}

func (f shareFixture) bill(t *testing.T, title, date, share string) {
	t.Helper()
	performJSONRequest[models.SplitBill](
		t, f.router, http.MethodPost, "/v1/split/bills", f.token,
		map[string]any{
			"title": title, "total_amount": "2000.00", "currency": "INR", "date": date,
			"participants": []map[string]any{
				{"friend_id": f.friend.ID, "share_amount": share, "direction": splitDirectionFriendOwesUser},
			},
		}, http.StatusCreated,
	)
}

func (f shareFixture) link(t *testing.T) splitShareLinkResponse {
	t.Helper()
	return performJSONRequest[splitShareLinkResponse](
		t, f.router, http.MethodPost, "/v1/split/friends/"+uintString(f.friend.ID)+"/share-link", f.token, nil, http.StatusCreated,
	)
}

func uintString(value uint) string { return strconv.FormatUint(uint64(value), 10) }

func TestUPIIDIsValidatedAndSaved(t *testing.T) {
	f := newShareFixture(t)
	if response := performRawRequest(t, f.router, http.MethodPut, "/v1/user/upi-id", f.token, strings.NewReader(`{"upi_id":"not a upi"}`)); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad UPI ID: got %d", response.Code)
	}
	saved := performJSONRequest[map[string]string](t, f.router, http.MethodPut, "/v1/user/upi-id", f.token,
		map[string]any{"upi_id": "  Nishant.M@OkHDFC "}, http.StatusOK)
	if saved["upi_id"] != "nishant.m@okhdfc" {
		t.Fatalf("saved %q", saved["upi_id"])
	}
	var user models.User
	database.DB.First(&user, f.user.ID)
	if user.UPIID != "nishant.m@okhdfc" {
		t.Fatalf("stored %q", user.UPIID)
	}
}

func TestFriendUPIIDSurvivesAnUpdateThatDoesNotSendIt(t *testing.T) {
	f := newShareFixture(t)
	path := "/v1/split/friends/" + uintString(f.friend.ID)
	updated := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPut, path, f.token,
		map[string]any{"name": "Rahul Sharma", "upi_id": "rahul@ybl"}, http.StatusOK)
	if updated.OwnerUPIID != "rahul@ybl" {
		t.Fatalf("friend UPI ID %q", updated.OwnerUPIID)
	}
	// An older build sends no upi_id: the saved one stays.
	kept := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPut, path, f.token,
		map[string]any{"name": "Rahul S"}, http.StatusOK)
	if kept.OwnerUPIID != "rahul@ybl" {
		t.Fatalf("an update without upi_id cleared it: %q", kept.OwnerUPIID)
	}
	if response := performRawRequest(t, f.router, http.MethodPut, path, f.token,
		strings.NewReader(`{"name":"Rahul","upi_id":"rahul"}`)); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad friend UPI ID: got %d", response.Code)
	}
}

func TestSharePageShowsOnlyThisBalance(t *testing.T) {
	f := newShareFixture(t)
	performJSONRequest[map[string]string](t, f.router, http.MethodPut, "/v1/user/upi-id", f.token,
		map[string]any{"upi_id": "nishant@okhdfc"}, http.StatusOK)
	f.bill(t, "Goa villa", "2026-12-01", "1200.00")
	f.bill(t, "Dinner", "2026-12-03", "300.00")

	// Another friend's money must never reach this page.
	other := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPost, "/v1/split/friends", f.token,
		map[string]any{"name": "Priya"}, http.StatusCreated)
	performJSONRequest[models.SplitBill](t, f.router, http.MethodPost, "/v1/split/bills", f.token,
		map[string]any{
			"title": "Priya's cab", "total_amount": "500.00", "currency": "INR", "date": "2026-12-04",
			"participants": []map[string]any{{"friend_id": other.ID, "share_amount": "250.00", "direction": splitDirectionFriendOwesUser}},
		}, http.StatusCreated)

	link := f.link(t)
	if len(link.Token) < 30 {
		t.Fatalf("token too short: %q", link.Token)
	}
	if again := performJSONRequest[splitShareLinkResponse](t, f.router, http.MethodPost,
		"/v1/split/friends/"+uintString(f.friend.ID)+"/share-link", f.token, nil, http.StatusOK); again.Token != link.Token {
		t.Fatal("a second Remind should send the same link while it has a week left")
	}

	page := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK)
	if page.State != splitShareStateOpen || page.Amount != rupees(1500) {
		t.Fatalf("state %q amount %s", page.State, page.Amount)
	}
	if page.OwnerName != "Nishant" || page.FriendName != "Rahul" || page.UPIID != "nishant@okhdfc" {
		t.Fatalf("names/upi: %+v", page)
	}
	if len(page.Items) != 2 || page.Items[0].Title != "Dinner" {
		t.Fatalf("items: %+v", page.Items)
	}
	for _, item := range page.Items {
		if strings.Contains(item.Title, "Priya") {
			t.Fatal("another friend's expense leaked onto the page")
		}
	}
}

func TestSharePageHidesGeneratedUsernames(t *testing.T) {
	if got := firstName("Guest_1a2b3c4d"); got != "" {
		t.Fatalf("generated username shown as %q", got)
	}
	if got := firstName("a@b.com"); got != "" {
		t.Fatalf("email shown as %q", got)
	}
	if got := firstName("  Asha Rao "); got != "Asha" {
		t.Fatalf("first name %q", got)
	}
}

func TestShareLinkStopsWorking(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Movie", "2026-12-02", "400.00")

	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/nope", "", nil); response.Code != http.StatusNotFound {
		t.Fatalf("unknown token: %d", response.Code)
	}

	// Revoked.
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodDelete, "/v1/split/friends/"+uintString(f.friend.ID)+"/share-link", f.token, nil)
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("revoked link: %d", response.Code)
	}

	// Expired.
	link = f.link(t)
	database.DB.Model(&models.SplitShareLink{}).Where("token = ?", link.Token).Update("expires_at", time.Now().Add(-time.Minute))
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("expired link: %d", response.Code)
	}

	// Settled: says so once, then the link is off.
	link = f.link(t)
	performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost, "/v1/split/settlements", f.token,
		map[string]any{"friend_id": f.friend.ID, "amount": "400.00", "direction": settlementDirectionFriendPaidUser, "date": "2026-12-05"},
		http.StatusCreated)
	page := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK)
	if page.State != splitShareStateSettled || page.UPIID != "" || len(page.Items) != 0 {
		t.Fatalf("settled page: %+v", page)
	}
	// It keeps saying "settled" (not "expired") to a friend who opens it again,
	// and it can no longer take a claim.
	again := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK)
	if again.State != splitShareStateSettled {
		t.Fatalf("settled link on a second visit: %+v", again)
	}
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil); response.Code != http.StatusConflict {
		t.Fatalf("claim on a settled link: %d", response.Code)
	}
	// New money owed later doesn't bring the old, turned-off link back.
	f.bill(t, "Popcorn", "2026-12-06", "100.00")
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("turned-off link with money owed again: %d", response.Code)
	}
}

func TestShareLinkIsTheOwnersOnly(t *testing.T) {
	f := newShareFixture(t)
	_, strangerToken := createPaidBillingTestUserSession(t)
	if response := performRawRequest(t, f.router, http.MethodPost,
		"/v1/split/friends/"+uintString(f.friend.ID)+"/share-link", strangerToken, nil); response.Code != http.StatusNotFound {
		t.Fatalf("a stranger made a link to someone else's friend: %d", response.Code)
	}
}

func TestIvePaidClaimIsRecordedOnlyByTheOwner(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	link := f.link(t)

	// Too much is refused; nothing is written.
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "",
		strings.NewReader(`{"amount":"9999.00"}`)); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over-claim: %d", response.Code)
	}

	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
	// A second tap answers with the same claim.
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil); response.Code != http.StatusOK {
		t.Fatalf("second tap: %d", response.Code)
	}
	var count int64
	database.DB.Model(&models.SplitPaymentClaim{}).Count(&count)
	if count != 1 {
		t.Fatalf("%d claims, want 1", count)
	}

	// A claim moves nothing until the owner records it.
	page := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK)
	if page.Amount != rupees(1500) || !page.ClaimPending {
		t.Fatalf("claim moved the balance or isn't shown: %+v", page)
	}
	var notifications int64
	database.DB.Model(&models.Notification{}).Where("user_id = ? AND type = ?", f.user.ID, splitPaymentClaimNotification).Count(&notifications)
	if notifications != 1 {
		t.Fatalf("%d notifications", notifications)
	}

	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	if len(claims) != 1 || claims[0].Friend == nil || claims[0].Amount != rupees(1500) {
		t.Fatalf("claims: %+v", claims)
	}
	_, strangerToken := createPaidBillingTestUserSession(t)
	path := "/v1/split/payment-claims/" + uintString(claims[0].ID)
	if response := performRawRequest(t, f.router, http.MethodPost, path+"/record", strangerToken, nil); response.Code != http.StatusNotFound {
		t.Fatalf("a stranger recorded the claim: %d", response.Code)
	}

	settlement := performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost, path+"/record", f.token, nil, http.StatusCreated)
	if settlement.PaymentMode != "upi" || settlement.Direction != settlementDirectionFriendPaidUser ||
		settlement.Status != models.SplitSettlementConfirmed || settlement.Amount != rupees(1500) {
		t.Fatalf("settlement: %+v", settlement)
	}
	if response := performRawRequest(t, f.router, http.MethodPost, path+"/record", f.token, nil); response.Code != http.StatusConflict {
		t.Fatalf("recorded twice: %d", response.Code)
	}
	owed, _ := friendOwesOwner(database.DB, f.user.ID, f.friend.ID)
	if owed != 0 {
		t.Fatalf("still owed %s", owed)
	}
	// Settled in full: the link now only says so.
	if page := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK); page.State != splitShareStateSettled {
		t.Fatalf("link after full payment: %+v", page)
	}
}

func TestDismissedClaimChangesNothing(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Snacks", "2026-12-01", "200.00")
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", strings.NewReader(`{"amount":"100.00"}`))
	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	if len(claims) != 1 || claims[0].Amount != rupees(100) {
		t.Fatalf("claims: %+v", claims)
	}
	if response := performRawRequest(t, f.router, http.MethodPost,
		"/v1/split/payment-claims/"+uintString(claims[0].ID)+"/dismiss", f.token, nil); response.Code != http.StatusNoContent {
		t.Fatalf("dismiss: %d", response.Code)
	}
	owed, _ := friendOwesOwner(database.DB, f.user.ID, f.friend.ID)
	if owed != rupees(200) {
		t.Fatalf("a dismissed claim moved the balance: %s", owed)
	}
	if left := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK); len(left) != 0 {
		t.Fatalf("dismissed claim still listed")
	}
}

func TestPaymentClaimStatusesAreTheCheckList(t *testing.T) {
	want := map[string]bool{"pending": true, "recorded": true, "dismissed": true}
	if len(models.SplitPaymentClaimStatuses) != len(want) {
		t.Fatalf("statuses %v", models.SplitPaymentClaimStatuses)
	}
	for _, status := range models.SplitPaymentClaimStatuses {
		if !want[status] {
			t.Fatalf("unexpected status %q", status)
		}
	}
	if !strings.HasPrefix(splitPaymentClaimNotification, "split.") || len(splitPaymentClaimNotification) > 40 {
		t.Fatalf("notification type %q must be a split type", splitPaymentClaimNotification)
	}
}

func TestANewLinkTurnsTheOldOneOff(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	old := f.link(t)
	// Under a week left: Remind mints a new link and the old one stops.
	database.DB.Model(&models.SplitShareLink{}).Where("token = ?", old.Token).Update("expires_at", time.Now().Add(3*24*time.Hour))
	fresh := f.link(t)
	if fresh.Token == old.Token {
		t.Fatal("expected a new link")
	}
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+old.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("old link still open: %d", response.Code)
	}
}

func TestOnlyOneClaimWaitsPerFriend(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	first := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+first.Token+"/paid", "", nil)
	// Even through a second link (made after the first was turned off by hand
	// and a new one sent), the friend has one waiting claim.
	performRawRequest(t, f.router, http.MethodDelete, "/v1/split/friends/"+uintString(f.friend.ID)+"/share-link", f.token, nil)
	second := f.link(t)
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+second.Token+"/paid", "", nil); response.Code != http.StatusOK {
		t.Fatalf("second claim through a new link: %d", response.Code)
	}
	var pending int64
	database.DB.Model(&models.SplitPaymentClaim{}).Where("status = ?", models.SplitPaymentClaimPending).Count(&pending)
	if pending != 1 {
		t.Fatalf("%d pending claims for one friend", pending)
	}
}

func TestRecordingNeverPaysMoreThanIsOwed(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
	// The owner logs ₹1,000 by hand before seeing the claim.
	performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost, "/v1/split/settlements", f.token,
		map[string]any{"friend_id": f.friend.ID, "amount": "1000.00", "direction": settlementDirectionFriendPaidUser, "date": "2026-12-05"},
		http.StatusCreated)
	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	settlement := performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost,
		"/v1/split/payment-claims/"+uintString(claims[0].ID)+"/record", f.token, nil, http.StatusCreated)
	if settlement.Amount != rupees(500) {
		t.Fatalf("recorded %s, want only the ₹500 still owed", settlement.Amount)
	}
	if owed, _ := friendOwesOwner(database.DB, f.user.ID, f.friend.ID); owed != 0 {
		t.Fatalf("balance %s, want 0 (never negative)", owed)
	}
}

func TestRecordingWhenNothingIsOwedIsRefused(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Snacks", "2026-12-01", "200.00")
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
	performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost, "/v1/split/settlements", f.token,
		map[string]any{"friend_id": f.friend.ID, "amount": "200.00", "direction": settlementDirectionFriendPaidUser, "date": "2026-12-05"},
		http.StatusCreated)
	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/payment-claims/"+uintString(claims[0].ID)+"/record", f.token, nil); response.Code != http.StatusConflict {
		t.Fatalf("recorded with nothing owed: %d", response.Code)
	}
	if left := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK); len(left) != 0 {
		t.Fatal("the stale claim is still waiting")
	}
}

func TestLinkAndClaimFollowAFriendMerge(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", strings.NewReader(`{"amount":"500.00"}`))
	twin := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPost, "/v1/split/friends", f.token,
		map[string]any{"name": "Rahul S"}, http.StatusCreated)
	performRawRequest(t, f.router, http.MethodPost,
		"/v1/split/friends/"+uintString(f.friend.ID)+"/merge-into/"+uintString(twin.ID), f.token, nil)

	page := performJSONRequest[splitSharePageResponse](t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil, http.StatusOK)
	if page.State != splitShareStateOpen || page.Amount != rupees(1500) {
		t.Fatalf("link after merge: %+v", page)
	}
	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	if len(claims) != 1 || claims[0].Friend == nil || claims[0].Friend.ID != twin.ID {
		t.Fatalf("claim after merge: %+v", claims)
	}
	performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost,
		"/v1/split/payment-claims/"+uintString(claims[0].ID)+"/record", f.token, nil, http.StatusCreated)
	if owed, _ := friendOwesOwner(database.DB, f.user.ID, twin.ID); owed != rupees(1000) {
		t.Fatalf("surviving friend owes %s, want ₹1,000", owed)
	}
}

func TestClaimsAreCappedPerDay(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	link := f.link(t)
	for i := 0; i < splitShareClaimsPerDay; i++ {
		performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
		claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
		performRawRequest(t, f.router, http.MethodPost, "/v1/split/payment-claims/"+uintString(claims[0].ID)+"/dismiss", f.token, nil)
	}
	if response := performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil); response.Code != http.StatusTooManyRequests {
		t.Fatalf("claim past the daily cap: %d", response.Code)
	}
}

func TestShareAnswersAreNeverCached(t *testing.T) {
	f := newShareFixture(t)
	response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/nope", "", nil)
	if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("X-Robots-Tag") == "" {
		t.Fatalf("404 headers: %v", response.Header())
	}
}

func TestAMergeKeepsOneClaimAndOneLink(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Rent share", "2026-12-01", "1500.00")
	twin := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPost, "/v1/split/friends", f.token,
		map[string]any{"name": "Rahul S", "upi_id": "rahul@ybl"}, http.StatusCreated)
	linkA := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+linkA.Token+"/paid", "", nil)
	// The twin has its own link and its own waiting claim (another bill).
	performJSONRequest[models.SplitBill](t, f.router, http.MethodPost, "/v1/split/bills", f.token,
		map[string]any{"title": "Cab", "total_amount": "400.00", "currency": "INR", "date": "2026-12-02",
			"participants": []map[string]any{{"friend_id": twin.ID, "share_amount": "200.00", "direction": splitDirectionFriendOwesUser}}},
		http.StatusCreated)
	linkB := performJSONRequest[splitShareLinkResponse](t, f.router, http.MethodPost,
		"/v1/split/friends/"+uintString(twin.ID)+"/share-link", f.token, nil, http.StatusCreated)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+linkB.Token+"/paid", "", nil)

	if response := performRawRequest(t, f.router, http.MethodPost,
		"/v1/split/friends/"+uintString(f.friend.ID)+"/merge-into/"+uintString(twin.ID), f.token, nil); response.Code >= 300 {
		t.Fatalf("merge: %d %s", response.Code, response.Body.String())
	}
	var pending int64
	database.DB.Model(&models.SplitPaymentClaim{}).Where("status = ?", models.SplitPaymentClaimPending).Count(&pending)
	if pending != 1 {
		t.Fatalf("%d waiting claims after the merge, want 1", pending)
	}
	var live int64
	database.DB.Model(&models.SplitShareLink{}).Where("friend_id = ? AND revoked_at IS NULL", twin.ID).Count(&live)
	if live != 1 {
		t.Fatalf("%d live links after the merge, want 1", live)
	}
	// The friend reopening either link sees the waiting claim, so can't claim again.
	for _, token := range []string{linkA.Token, linkB.Token} {
		response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+token, "", nil)
		if response.Code == http.StatusOK && !strings.Contains(response.Body.String(), `"claim_pending":true`) {
			t.Fatalf("link %s after merge doesn't show the waiting claim: %s", token, response.Body.String())
		}
	}
}

func TestAClaimForARemovedFriendStopsWaiting(t *testing.T) {
	f := newShareFixture(t)
	f.bill(t, "Snacks", "2026-12-01", "200.00")
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)
	claims := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK)
	database.DB.Model(&models.SplitFriend{}).Where("id = ?", f.friend.ID).Update("archived", true)
	if response := performRawRequest(t, f.router, http.MethodPost,
		"/v1/split/payment-claims/"+uintString(claims[0].ID)+"/record", f.token, nil); response.Code != http.StatusConflict {
		t.Fatalf("record for a removed friend: %d", response.Code)
	}
	if left := performJSONRequest[[]models.SplitPaymentClaim](t, f.router, http.MethodGet, "/v1/split/payment-claims", f.token, nil, http.StatusOK); len(left) != 0 {
		t.Fatal("the claim keeps coming back")
	}
}

// A friend's UPI ID is for the person who saved it. Friend rows ride along in
// group rosters, bills and activity that every member of a shared group reads.
func TestAFriendsUPIIDStaysWithWhoeverSavedIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	_, ownerToken := createPaidBillingTestUserSession(t)
	rahul := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]any{"name": "Rahul", "upi_id": "rahul@ybl"}, http.StatusCreated)
	if rahul.OwnerUPIID != "rahul@ybl" {
		t.Fatalf("the owner should get back the UPI ID they saved, got %q", rahul.OwnerUPIID)
	}
	group := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Flat", "kind": "home", "friend_ids": []uint{rahul.ID}}, http.StatusCreated)
	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "3000.00", "currency": "INR", "date": "2026-12-01", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": rahul.ID, "share_amount": "1500.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	link := performJSONRequest[splitGroupInviteResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/groups/%d/invite-link", group.ID), ownerToken, nil, http.StatusOK)

	// The owner still reads it everywhere they manage friends.
	if body := performRawRequest(t, router, http.MethodGet, "/v1/split/friends", ownerToken, nil).Body.String(); !strings.Contains(body, "rahul@ybl") {
		t.Fatalf("the owner's friend list lost the UPI ID: %s", body)
	}

	// Somebody else in the group never does.
	_, memberToken := createPaidBillingTestUserSession(t)
	reads := map[string]*httptest.ResponseRecorder{
		"accepting the invite": performRawRequest(t, router, http.MethodPost, "/v1/split/invites/"+link.Token+"/accept", memberToken, nil),
		"groups":               performRawRequest(t, router, http.MethodGet, "/v1/split/groups", memberToken, nil),
		"bills":                performRawRequest(t, router, http.MethodGet, "/v1/split/bills", memberToken, nil),
		"activity":             performRawRequest(t, router, http.MethodGet, "/v1/split/activity", memberToken, nil),
	}
	for name, response := range reads {
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, response.Code, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), "Rahul") {
			t.Fatalf("%s should still name Rahul: %s", name, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "rahul@ybl") {
			t.Fatalf("%s showed a member the UPI ID the owner saved for Rahul: %s", name, response.Body.String())
		}
	}
}

// The token in a share or invite link is its only key, so the access log
// keeps the route, not the path.
func TestAccessLogKeepsLinkTokensOut(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	var logged []string
	router.Use(func(c *gin.Context) {
		c.Next()
		logged = append(logged, loggedPath(c))
	})
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	router.GET("/v1/split/share/:token", ok)
	router.POST("/v1/split/invites/:token/accept", ok)
	router.GET("/v1/entries/:id", ok)

	for _, request := range [][2]string{
		{http.MethodGet, "/v1/split/share/s3cr3t-share"},
		{http.MethodPost, "/v1/split/invites/s3cr3t-invite/accept"},
		{http.MethodGet, "/v1/entries/42"},
		{http.MethodGet, "/v1/nothing/here"},
	} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(request[0], request[1], nil))
	}
	want := []string{"/v1/split/share/:token", "/v1/split/invites/:token/accept", "/v1/entries/42", "/v1/nothing/here"}
	if strings.Join(logged, " ") != strings.Join(want, " ") {
		t.Fatalf("logged %v, want %v", logged, want)
	}
}
