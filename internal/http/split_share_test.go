package http

import (
	"net/http"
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
	if updated.UPIID != "rahul@ybl" {
		t.Fatalf("friend UPI ID %q", updated.UPIID)
	}
	// An older build sends no upi_id: the saved one stays.
	kept := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPut, path, f.token,
		map[string]any{"name": "Rahul S"}, http.StatusOK)
	if kept.UPIID != "rahul@ybl" {
		t.Fatalf("an update without upi_id cleared it: %q", kept.UPIID)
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
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("settled link still works: %d", response.Code)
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
	// Settled in full, so the link is off.
	if response := performRawRequest(t, f.router, http.MethodGet, "/v1/split/share/"+link.Token, "", nil); response.Code != http.StatusGone {
		t.Fatalf("link after full payment: %d", response.Code)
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
