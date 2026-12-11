package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// postSettlement records a settlement with an optional Idempotency-Key and
// returns the raw response, so a test can read a 409's body.
func postSettlement(t *testing.T, router *gin.Engine, token, key string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/split/settlements", bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

type duplicateSettlementResponse struct {
	Error string                   `json:"error"`
	Match settlementDuplicateMatch `json:"match"`
}

func latestNotification(t *testing.T, userID uint, kind string) models.Notification {
	t.Helper()
	var notifications []models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", userID, kind).Order("id desc").Limit(1).
		Find(&notifications).Error; err != nil {
		t.Fatal(err)
	}
	if len(notifications) == 0 {
		t.Fatalf("no %s notification for user %d", kind, userID)
	}
	return notifications[0]
}

// Fix 1. He writes down "she paid me ₹500"; she then writes down "I paid him
// ₹500". Both count on both sides, so each balance moved by ₹1,000 for one
// payment. The app now asks first, and nothing is dropped without an answer.
func TestDuplicateCheckAsksBeforeTheSamePaymentIsRecordedTwice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runDuplicateCheckAsksBeforeTheSamePaymentIsRecordedTwice(t)
}

func runDuplicateCheckAsksBeforeTheSamePaymentIsRecordedTwice(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)
	memberID := *ownerFriendForMember.LinkedUserID

	his := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11", "payment_mode": "upi",
		}, http.StatusCreated)
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -50000 {
		t.Fatalf("his side after his record: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 50000 {
		t.Fatalf("her side after his record: %v", got)
	}

	hers := map[string]any{
		"friend_id": memberFriendForOwner, "amount": "500.00",
		"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11", "payment_mode": "upi",
		"duplicate_check": true,
	}
	response := postSettlement(t, router, memberToken, "her-500", hers)
	if response.Code != http.StatusConflict {
		t.Fatalf("expected 409 possible_duplicate_settlement, got %d %s", response.Code, response.Body.String())
	}
	var duplicate duplicateSettlementResponse
	if err := json.Unmarshal(response.Body.Bytes(), &duplicate); err != nil {
		t.Fatal(err)
	}
	if duplicate.Error != "possible_duplicate_settlement" || duplicate.Match.ID != his.ID ||
		duplicate.Match.Amount != 50000 || duplicate.Match.Date != "2026-12-11" ||
		duplicate.Match.Direction != "you_paid_them" || duplicate.Match.RecordedByName == "" ||
		duplicate.Match.CreatedAt.IsZero() || duplicate.Match.Status != models.SplitSettlementConfirmed ||
		duplicate.Match.CanConfirm {
		t.Fatalf("unexpected duplicate answer: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"amount":500.00`) {
		t.Fatalf("amount must read in rupees like every other amount: %s", response.Body.String())
	}
	if n := countRows(t, &models.SplitSettlement{}, "user_id = ?", memberID); n != 0 {
		t.Fatalf("a question saves nothing, found %d of her settlements", n)
	}
	// Still one payment on both sides.
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -50000 {
		t.Fatalf("his side after the question: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 50000 {
		t.Fatalf("her side after the question: %v", got)
	}

	// "It's a different payment": the same key carries the answer, so the 409
	// did not spend it.
	hers["duplicate_check"] = false
	response = postSettlement(t, router, memberToken, "her-500", hers)
	if response.Code != http.StatusCreated {
		t.Fatalf("a different payment saves, got %d %s", response.Code, response.Body.String())
	}
	var second models.SplitSettlement
	if err := json.Unmarshal(response.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Status != models.SplitSettlementPending {
		t.Fatalf("a payer's claim still waits on the receiver, got %q", second.Status)
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -100000 {
		t.Fatalf("two payments on his side: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 100000 {
		t.Fatalf("two payments on her side: %v", got)
	}
	// And a retry of that send replays rather than asking again.
	hers["duplicate_check"] = true
	if replay := postSettlement(t, router, memberToken, "her-500", hers); replay.Code != http.StatusOK {
		t.Fatalf("a retried send replays, got %d %s", replay.Code, replay.Body.String())
	}

	// An unknown reason is refused; the claim stays pending.
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/deny", second.ID), ownerToken,
		map[string]any{"reason": "nope"}, http.StatusUnprocessableEntity)

	// He says it was the payment he had already written down.
	denied := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/deny", second.ID), ownerToken,
		map[string]any{"reason": "already_recorded"}, http.StatusOK)
	if denied.Status != models.SplitSettlementDenied {
		t.Fatalf("expected denied, got %q", denied.Status)
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -50000 {
		t.Fatalf("counted once on his side: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 50000 {
		t.Fatalf("counted once on her side: %v", got)
	}
	note := latestNotification(t, memberID, "split.settlement.denied")
	if !strings.Contains(note.Title, "already recorded") || strings.Contains(note.Body, "Check with") {
		t.Fatalf("she should hear it was already recorded, not that it didn't arrive: %#v", note)
	}
}

// Old builds never send duplicate_check, and a payment that does not match
// (another amount) is saved without a question.
func TestDuplicateCheckIsOptInAndOnlyForAMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runDuplicateCheckIsOptInAndOnlyForAMatch(t)
}

func runDuplicateCheckIsOptInAndOnlyForAMatch(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)

	performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)

	// Another amount: no question.
	if response := postSettlement(t, router, memberToken, "", map[string]any{
		"friend_id": memberFriendForOwner, "amount": "400.00",
		"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11", "duplicate_check": true,
	}); response.Code != http.StatusCreated {
		t.Fatalf("a payment with no match saves, got %d %s", response.Code, response.Body.String())
	}
	// The same money, from a build that does not ask: saved as before.
	if response := postSettlement(t, router, memberToken, "", map[string]any{
		"friend_id": memberFriendForOwner, "amount": "500.00",
		"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
	}); response.Code != http.StatusCreated {
		t.Fatalf("an old build saves as before, got %d %s", response.Code, response.Body.String())
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -140000 {
		t.Fatalf("his side: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 140000 {
		t.Fatalf("her side: %v", got)
	}
}

// Fix 2. His group "Goa" puts ₹1,000 on her; she was never in it. He records
// her ₹1,000 payment from the friend page. The payment reached her balance and
// the bill did not, so she read "he owes you ₹1,000" for a debt she had paid.
func TestHiddenGroupBillCountsForTheFriendWhoNeverJoined(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runHiddenGroupBillCountsForTheFriendWhoNeverJoined(t)
}

func runHiddenGroupBillCountsForTheFriendWhoNeverJoined(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, home := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, home.ID)

	colleague := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]any{"name": "Colleague", "phone": "9876543210"}, http.StatusCreated)
	goa := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Goa", "friend_ids": []uint{ownerFriendForMember.ID, colleague.ID}}, http.StatusCreated)
	bill := performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Villa", "total_amount": "3000.00", "currency": "INR", "date": "2026-12-05", "group_id": goa.ID,
			"participants": []map[string]any{
				{"friend_id": ownerFriendForMember.ID, "share_amount": "1000.00", "direction": splitDirectionFriendOwesUser},
				{"friend_id": colleague.ID, "share_amount": "1000.00", "direction": splitDirectionFriendOwesUser},
			},
		}, http.StatusCreated)

	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 100000 {
		t.Fatalf("he is owed 1,000: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != -100000 {
		t.Fatalf("she owes 1,000 from a group she cannot open: %v", got)
	}

	performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "1000.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 0 {
		t.Fatalf("his side after her payment: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 0 {
		t.Fatalf("her side after her payment must be 0, not a phantom credit: %v", got)
	}

	// Listed as one-on-one: her line only, no group, read-only, no contacts.
	bills := performJSONRequest[[]models.SplitBill](t, router, http.MethodGet, "/v1/split/bills", memberToken, nil, http.StatusOK)
	var seen *models.SplitBill
	for index := range bills {
		if bills[index].ID == bill.ID {
			seen = &bills[index]
		}
	}
	if seen == nil {
		t.Fatal("the bill she owes on is missing from her bills")
	}
	if seen.GroupID != nil || seen.Group != nil || seen.ViewerCanEdit || seen.ViewerCanDelete {
		t.Fatalf("a hidden group's bill reads as one-on-one and read-only: %#v", seen)
	}
	if len(seen.Participants) != 1 || seen.Participants[0].FriendID != ownerFriendForMember.ID {
		t.Fatalf("only her own line, never the colleague's: %#v", seen.Participants)
	}
	var mine *models.SplitBillViewerShare
	for index := range seen.ViewerShares {
		if seen.ViewerShares[index].IsViewer {
			mine = &seen.ViewerShares[index]
		}
		if seen.ViewerShares[index].Name == "Colleague" {
			t.Fatalf("the colleague's share must not reach her: %#v", seen.ViewerShares)
		}
	}
	if mine == nil || mine.Share != 100000 {
		t.Fatalf("her share of 1,000: %#v", seen.ViewerShares)
	}

	feed := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		"/v1/split/activity?type=bill&page_size=100", memberToken, nil, http.StatusOK)
	found := false
	for _, item := range feed.Items {
		if item.RecordID != bill.ID {
			continue
		}
		found = true
		if item.GroupID != nil || item.Group != nil || item.ActorName == "" || len(item.Participants) != 1 {
			t.Fatalf("in her feed as his one-on-one bill: %#v", item)
		}
	}
	if !found {
		t.Fatal("the bill is missing from her feed")
	}

	// Once she joins, the group fold takes over and nothing counts twice.
	invite := performJSONRequest[splitGroupInviteResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/groups/%d/invite-link", goa.ID), ownerToken, nil, http.StatusOK)
	performJSONRequest[splitGroupInviteAcceptResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/invites/%s/accept", invite.Token), memberToken, nil, http.StatusOK)
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 0 {
		t.Fatalf("his side after she joins: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 0 {
		t.Fatalf("her side after she joins: %v", got)
	}
}

// Fix 3. He logs a ₹333 bill and her ₹100 payment against a friend row that
// is not linked to her yet; later it is. Bills went by the live link and the
// payment by counterparty_user_id (NULL), so only the bill reached her.
func TestPreLinkBillAndPaymentBothFoldOnceLinked(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runPreLinkBillAndPaymentBothFoldOnceLinked(t)
}

func runPreLinkBillAndPaymentBothFoldOnceLinked(t *testing.T) {
	router := smokeRouter(t)

	_, ownerToken := createPaidBillingTestUserSession(t)
	member, memberToken := createPaidBillingTestUserSession(t)
	_, strangerToken := createPaidBillingTestUserSession(t)
	phone := "+91 98200 44556"
	member.Phone = &phone
	if err := database.DB.Save(&member).Error; err != nil {
		t.Fatal(err)
	}
	wife := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]any{"name": "Wife", "phone": phone}, http.StatusCreated)
	if wife.LinkedUserID != nil {
		t.Fatalf("the row should not be linked yet: %#v", wife)
	}
	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Medicine", "total_amount": "1000.00", "currency": "INR", "date": "2026-10-21",
			"participants": []map[string]any{{
				"friend_id": wife.ID, "share_amount": "333.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	payment := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": wife.ID, "amount": "100.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-10-25",
		}, http.StatusCreated)
	if payment.CounterpartyUserID != nil {
		t.Fatal("recorded before the link, so nobody was named")
	}

	// Now they link, through a group she joins.
	home := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Home", "friend_ids": []uint{wife.ID}}, http.StatusCreated)
	invite := performJSONRequest[splitGroupInviteResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/groups/%d/invite-link", home.ID), ownerToken, nil, http.StatusOK)
	performJSONRequest[splitGroupInviteAcceptResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/invites/%s/accept", invite.Token), memberToken, nil, http.StatusOK)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, home.ID)

	if got := balanceFor(t, router, ownerToken, wife.ID).NetBalance; got != 23300 {
		t.Fatalf("he is owed 233: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != -23300 {
		t.Fatalf("she owes 233 — the pre-link payment must fold like the pre-link bill: %v", got)
	}

	// The live link is also who may answer it: she can dispute it, a stranger
	// cannot, NULL counterparty or not.
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", payment.ID), strangerToken, nil, http.StatusNotFound)
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", payment.ID), memberToken, nil, http.StatusOK)
	if got := balanceFor(t, router, ownerToken, wife.ID).NetBalance; got != 33300 {
		t.Fatalf("his side after her dispute: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != -33300 {
		t.Fatalf("her side after her dispute: %v", got)
	}
}

// Fix 4a. A record its author takes back leaves both sides.
func TestAuthorCanRemoveASettlementFromBothSides(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runAuthorCanRemoveASettlementFromBothSides(t)
}

func runAuthorCanRemoveASettlementFromBothSides(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)
	memberID := *ownerFriendForMember.LinkedUserID
	_, strangerToken := createPaidBillingTestUserSession(t)

	received := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	claim := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", memberToken,
		map[string]any{
			"friend_id": memberFriendForOwner, "amount": "300.00",
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
		}, http.StatusCreated)
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -80000 {
		t.Fatalf("his side with both: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 80000 {
		t.Fatalf("her side with both: %v", got)
	}

	// Nobody but its author.
	for _, token := range []string{memberToken, strangerToken} {
		performJSONRequest[map[string]any](t, router, http.MethodDelete,
			fmt.Sprintf("/v1/split/settlements/%d", received.ID), token, nil, http.StatusNotFound)
	}
	removed := performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", received.ID), ownerToken, nil, http.StatusOK)
	if removed["ok"] != true {
		t.Fatalf("expected {ok:true}, got %#v", removed)
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != -30000 {
		t.Fatalf("his side after removing his record: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 30000 {
		t.Fatalf("her side after he removed his record: %v", got)
	}
	note := latestNotification(t, memberID, "split.settlement.removed")
	if !strings.Contains(note.Body, "₹500") || note.ActionURL != fmt.Sprintf("/split/settlements/%d", received.ID) {
		t.Fatalf("she is told: %#v", note)
	}
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", received.ID), ownerToken, nil, http.StatusNotFound)

	// A pending claim taken back leaves his queue as well as both balances.
	if pending := pendingSettlementsFor(t, router, ownerToken); len(pending) != 1 {
		t.Fatalf("her claim waits on him: %#v", pending)
	}
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", claim.ID), memberToken, nil, http.StatusOK)
	if pending := pendingSettlementsFor(t, router, ownerToken); len(pending) != 0 {
		t.Fatalf("a removed claim waits on nobody: %#v", pending)
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 0 {
		t.Fatalf("his side with nothing left: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 0 {
		t.Fatalf("her side with nothing left: %v", got)
	}
	history := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		"/v1/split/activity?type=settlement", memberToken, nil, http.StatusOK)
	if history.Total != 0 {
		t.Fatalf("removed records leave the feed: %#v", history.Items)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/confirm", claim.ID), ownerToken, nil, http.StatusNotFound)
}

// Fix 4b. A receiver's own record is confirmed on creation; the payer it names
// can say it is wrong.
func TestPayerCanDisputeAReceiversRecord(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runPayerCanDisputeAReceiversRecord(t)
}

func runPayerCanDisputeAReceiversRecord(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)
	_, strangerToken := createPaidBillingTestUserSession(t)

	received := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 50000 {
		t.Fatalf("her side before the dispute: %v", got)
	}

	disputeURL := fmt.Sprintf("/v1/split/settlements/%d/dispute", received.ID)
	performJSONRequest[map[string]any](t, router, http.MethodPost, disputeURL, ownerToken, nil, http.StatusNotFound)
	performJSONRequest[map[string]any](t, router, http.MethodPost, disputeURL, strangerToken, nil, http.StatusNotFound)
	disputed := performJSONRequest[map[string]any](t, router, http.MethodPost, disputeURL, memberToken, nil, http.StatusOK)
	if disputed["ok"] != true {
		t.Fatalf("expected {ok:true}, got %#v", disputed)
	}
	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 0 {
		t.Fatalf("his side after the dispute: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != 0 {
		t.Fatalf("her side after the dispute: %v", got)
	}
	note := latestNotification(t, received.UserID, "split.settlement.disputed")
	if !strings.Contains(note.Body, "didn't make this ₹500 payment") {
		t.Fatalf("he is told: %#v", note)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost, disputeURL, memberToken, nil, http.StatusConflict)

	// A payer's own claim is not hers to dispute.
	claim := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", memberToken,
		map[string]any{
			"friend_id": memberFriendForOwner, "amount": "200.00",
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
		}, http.StatusCreated)
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", claim.ID), ownerToken, nil, http.StatusNotFound)

	// A legacy receiver's record still pending is answered with Deny.
	legacy := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "50.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	if err := database.DB.Model(&models.SplitSettlement{}).Where("id = ?", legacy.ID).
		Update("status", models.SplitSettlementPending).Error; err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", legacy.ID), memberToken, nil, http.StatusConflict)

	// And one its author removed is gone.
	removed := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "70.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", removed.ID), ownerToken, nil, http.StatusOK)
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", removed.ID), memberToken, nil, http.StatusConflict)
}

// Fix 2, a payment recorded inside the hidden group: it counts against her
// line there, the same way the bill does.
func TestHiddenGroupSettlementCountsForTheFriendWhoNeverJoined(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runHiddenGroupSettlementCountsForTheFriendWhoNeverJoined(t)
}

func runHiddenGroupSettlementCountsForTheFriendWhoNeverJoined(t *testing.T) {
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, home := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, home.ID)

	goa := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Goa", "friend_ids": []uint{ownerFriendForMember.ID}}, http.StatusCreated)
	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Villa", "total_amount": "2000.00", "currency": "INR", "date": "2026-12-05", "group_id": goa.ID,
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "1000.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	inGroup := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "400.00", "group_id": goa.ID,
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)

	if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != 60000 {
		t.Fatalf("his side: %v", got)
	}
	if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != -60000 {
		t.Fatalf("her side: %v", got)
	}
	history := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		fmt.Sprintf("/v1/split/activity?type=settlement&friend_id=%d", memberFriendForOwner), memberToken, nil, http.StatusOK)
	if history.Total != 1 || history.Items[0].RecordID != inGroup.ID || history.Items[0].GroupID != nil ||
		history.Items[0].GroupName != "" || history.Items[0].Direction != settlementDirectionUserPaidFriend {
		t.Fatalf("in her history as one-on-one, her paying him: %#v", history.Items)
	}
}

// The same scenarios on PostgreSQL, where the new queries (the hidden-group
// clause, the live-link joins, the soft delete) meet the real schema.
func TestPostgresSettleUpFollowups(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, run := range map[string]func(*testing.T){
		"DuplicateCheckAsksBeforeTheSamePaymentIsRecordedTwice": runDuplicateCheckAsksBeforeTheSamePaymentIsRecordedTwice,
		"DuplicateCheckIsOptInAndOnlyForAMatch":                 runDuplicateCheckIsOptInAndOnlyForAMatch,
		"HiddenGroupBillCountsForTheFriendWhoNeverJoined":       runHiddenGroupBillCountsForTheFriendWhoNeverJoined,
		"PreLinkBillAndPaymentBothFoldOnceLinked":               runPreLinkBillAndPaymentBothFoldOnceLinked,
		"AuthorCanRemoveASettlementFromBothSides":               runAuthorCanRemoveASettlementFromBothSides,
		"PayerCanDisputeAReceiversRecord":                       runPayerCanDisputeAReceiversRecord,
		"AlreadyRecordedNeedsTheCallersOwnRecord":               runAlreadyRecordedNeedsTheCallersOwnRecord,
		"PayerCanDisputeAReceiversRecordInAGroup":               runPayerCanDisputeAReceiversRecordInAGroup,
		"HiddenGroupNameStaysOutOfPromptsAndNotices":            runHiddenGroupNameStaysOutOfPromptsAndNotices,
		"HiddenGroupSettlementCountsForTheFriendWhoNeverJoined": runHiddenGroupSettlementCountsForTheFriendWhoNeverJoined,
	} {
		t.Run(name, func(t *testing.T) {
			usePostgresEntryKeyDB(t)
			run(t)
		})
	}
}

// Review fix 1. She owes him ₹500 and records "I paid him ₹500" (pending, and
// counting). He then records "she paid me ₹500": the app is told the match is
// pending and his to confirm. Had he tapped "Same payment" (nothing saved) and
// then "Already recorded" on her claim, the payment would have counted zero
// times. Already recorded now needs his own record.
func TestAlreadyRecordedNeedsTheCallersOwnRecord(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runAlreadyRecordedNeedsTheCallersOwnRecord(t)
}

func runAlreadyRecordedNeedsTheCallersOwnRecord(t *testing.T) {
	router := smokeRouter(t)
	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)

	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "1000.00", "currency": "INR", "date": "2026-12-01",
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "500.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	claim := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", memberToken,
		map[string]any{
			"friend_id": memberFriendForOwner, "amount": "500.00",
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
		}, http.StatusCreated)
	assertBoth := func(his, hers models.Money, when string) {
		t.Helper()
		if got := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; got != his {
			t.Fatalf("his side %s: %v, want %v", when, got, his)
		}
		if got := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; got != hers {
			t.Fatalf("her side %s: %v, want %v", when, got, hers)
		}
	}
	assertBoth(0, 0, "with her claim")

	response := postSettlement(t, router, ownerToken, "", map[string]any{
		"friend_id": ownerFriendForMember.ID, "amount": "500.00",
		"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11", "duplicate_check": true,
	})
	var duplicate duplicateSettlementResponse
	if err := json.Unmarshal(response.Body.Bytes(), &duplicate); err != nil || response.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d %s", response.Code, response.Body.String())
	}
	if duplicate.Match.ID != claim.ID || duplicate.Match.Status != models.SplitSettlementPending ||
		!duplicate.Match.CanConfirm || duplicate.Match.Direction != "they_paid_you" {
		t.Fatalf("her pending claim is his to confirm: %s", response.Body.String())
	}

	// He kept no record, so "already recorded" is not true and changes nothing.
	refused := performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/deny", claim.ID), ownerToken,
		map[string]any{"reason": "already_recorded"}, http.StatusConflict)
	if refused["error"] != "no_matching_record" {
		t.Fatalf("expected no_matching_record, got %#v", refused)
	}
	assertBoth(0, 0, "after the refused denial")
	if pending := pendingSettlementsFor(t, router, ownerToken); len(pending) != 1 {
		t.Fatalf("her claim still waits on him: %#v", pending)
	}

	// A record of his own older than 30 days does not count either.
	old := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-10-01",
		}, http.StatusCreated)
	if err := database.DB.Model(&models.SplitSettlement{}).Where("id = ?", old.ID).
		Update("created_at", old.CreatedAt.AddDate(0, 0, -40)).Error; err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/deny", claim.ID), ownerToken,
		map[string]any{"reason": "already_recorded"}, http.StatusConflict)
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", old.ID), ownerToken, nil, http.StatusOK)

	// "Same payment" confirms hers: counted once, on both sides.
	performJSONRequest[models.SplitSettlement](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/confirm", duplicate.Match.ID), ownerToken, nil, http.StatusOK)
	assertBoth(0, 0, "after confirming")
}

// Review fix 2. Inside a group both can open he records "she paid me ₹400"
// and she is told "recorded your payment in Home". "Not mine" now works there.
func TestPayerCanDisputeAReceiversRecordInAGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runPayerCanDisputeAReceiversRecordInAGroup(t)
}

func runPayerCanDisputeAReceiversRecordInAGroup(t *testing.T) {
	router := smokeRouter(t)
	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)

	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "1000.00", "currency": "INR", "date": "2026-12-01", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "600.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	received := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "400.00", "group_id": group.ID,
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	note := latestNotification(t, *ownerFriendForMember.LinkedUserID, "split.settlement.received")
	if !strings.Contains(note.Title, "in Home") {
		t.Fatalf("a group she can open is named: %#v", note)
	}
	groupNet := func(token string) models.Money {
		t.Helper()
		groups := performJSONRequest[[]models.SplitGroup](t, router, http.MethodGet, "/v1/split/groups", token, nil, http.StatusOK)
		for _, candidate := range groups {
			if candidate.ID == group.ID {
				return candidate.ViewerNetBalance
			}
		}
		t.Fatalf("group %d missing", group.ID)
		return 0
	}
	if his, hers := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance,
		balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; his != 20000 || hers != -20000 {
		t.Fatalf("before the dispute: his %v, hers %v", his, hers)
	}
	if his, hers := groupNet(ownerToken), groupNet(memberToken); his != 20000 || hers != -20000 {
		t.Fatalf("group ledger before the dispute: his %v, hers %v", his, hers)
	}

	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", received.ID), memberToken, nil, http.StatusOK)

	if his, hers := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance,
		balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; his != 60000 || hers != -60000 {
		t.Fatalf("after the dispute: his %v, hers %v", his, hers)
	}
	if his, hers := groupNet(ownerToken), groupNet(memberToken); his != 60000 || hers != -60000 {
		t.Fatalf("group ledger after the dispute: his %v, hers %v", his, hers)
	}
	if types := notificationTypesFor(t, received.UserID); !hasNotificationType(types, "split.settlement.disputed") {
		t.Fatalf("he is told: %#v", types)
	}
	// Once the group is deleted the record has nothing left to dispute.
	other := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "100.00", "group_id": group.ID,
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)
	if err := database.DB.Model(&models.SplitGroup{}).Where("id = ?", group.ID).Update("archived", true).Error; err != nil {
		t.Fatal(err)
	}
	refused := performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", other.ID), memberToken, nil, http.StatusConflict)
	if refused["error"] != "split_settlement_not_disputable" {
		t.Fatalf("expected split_settlement_not_disputable, got %#v", refused)
	}
}

// Review fix 2, a friend's EMI: the owner marks month 2 received; Rahul says
// he never paid it. The month reopens and both balances go back.
func TestFriendEMIReceivedMonthCanBeDisputed(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-09-10") // months 1 and 2
	second := dueBySeq(t, created.Payer.Dues, 2)
	rahulRowForOwner := memberRowForOwner(t, f.router, f.rahulToken, created.Payer.GroupID)

	ownerBefore := balanceFor(t, f.router, f.ownerToken, f.friend.ID).NetBalance
	rahulBefore := balanceFor(t, f.router, f.rahulToken, rahulRowForOwner).NetBalance
	if ownerBefore != rupees(10000) || rahulBefore != -rupees(10000) {
		t.Fatalf("two billed months owed: owner %v, rahul %v", ownerBefore, rahulBefore)
	}
	received := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
		Plan       cardEMIPlanResponse    `json:"plan"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", second.ID), f.ownerToken,
		map[string]any{"payment_mode": "cash"}, http.StatusCreated)
	if got := balanceFor(t, f.router, f.ownerToken, f.friend.ID).NetBalance; got != rupees(5000) {
		t.Fatalf("owner after mark received: %v", got)
	}
	if got := balanceFor(t, f.router, f.rahulToken, rahulRowForOwner).NetBalance; got != -rupees(5000) {
		t.Fatalf("rahul after mark received: %v", got)
	}

	performJSONRequest[map[string]any](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/dispute", received.Settlement.ID), f.rahulToken, nil, http.StatusOK)

	if got := balanceFor(t, f.router, f.ownerToken, f.friend.ID).NetBalance; got != ownerBefore {
		t.Fatalf("owner after the dispute: %v", got)
	}
	if got := balanceFor(t, f.router, f.rahulToken, rahulRowForOwner).NetBalance; got != rahulBefore {
		t.Fatalf("rahul after the dispute: %v", got)
	}
	plan := f.ownerPlan(t)
	if month := dueBySeq(t, plan.Payer.Dues, 2); month.State == emiDuePaid || month.PaidAmount != 0 {
		t.Fatalf("month 2 reopens: %#v", month)
	}
	if plan.Payer.PaidAmount != 0 {
		t.Fatalf("nothing paid on the plan: %v", plan.Payer.PaidAmount)
	}
}

// Review fix 4. A friend's-EMI "received" resent with the key of a payment its
// author has since removed must not replay the removed payment.
func TestFriendEMIReceivedKeyOfARemovedPaymentIsNotReplayed(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-09-10")
	second := dueBySeq(t, created.Payer.Dues, 2)
	path := fmt.Sprintf("/v1/emi-payer-dues/%d/received", second.ID)

	first := moneyWriteRequest(t, f.router, path, f.ownerToken, "received-two", map[string]any{"payment_mode": "cash"})
	if first.Code != http.StatusCreated {
		t.Fatalf("mark received: %d %s", first.Code, first.Body.String())
	}
	var body struct {
		Settlement models.SplitSettlement `json:"settlement"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
		fmt.Sprintf("/v1/split/settlements/%d", body.Settlement.ID), f.ownerToken, nil, http.StatusOK)
	again := moneyWriteRequest(t, f.router, path, f.ownerToken, "received-two", map[string]any{"payment_mode": "cash"})
	if again.Code != http.StatusConflict || !strings.Contains(again.Body.String(), "idempotency_key_deleted") {
		t.Fatalf("expected 409 idempotency_key_deleted, got %d %s", again.Code, again.Body.String())
	}
}

// Review fix 3. Somebody added to "Goa" who never joined is told about their
// own payments, never the group's name.
func TestHiddenGroupNameStaysOutOfPromptsAndNotices(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	runHiddenGroupNameStaysOutOfPromptsAndNotices(t)
}

func runHiddenGroupNameStaysOutOfPromptsAndNotices(t *testing.T) {
	router := smokeRouter(t)
	ownerToken, memberToken, ownerFriendForMember, _ := joinedSplitGroup(t)
	memberID := *ownerFriendForMember.LinkedUserID

	goa := performJSONRequest[models.SplitGroup](t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Goa", "friend_ids": []uint{ownerFriendForMember.ID}}, http.StatusCreated)
	claim := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "300.00", "group_id": goa.ID,
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
		}, http.StatusCreated)
	performJSONRequest[models.SplitSettlement](t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "400.00", "group_id": goa.ID,
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
		}, http.StatusCreated)

	for _, kind := range []string{"split.settlement.recorded", "split.settlement.received"} {
		note := latestNotification(t, memberID, kind)
		if strings.Contains(note.Title, "Goa") || strings.Contains(note.Body, "Goa") {
			t.Fatalf("%s names a group she cannot open: %#v", kind, note)
		}
	}
	pending := pendingSettlementsFor(t, router, memberToken)
	if len(pending) != 1 || pending[0].ID != claim.ID || pending[0].GroupID != nil || pending[0].GroupName != "" {
		t.Fatalf("her prompt must not carry the group: %#v", pending)
	}
	decided := performJSONRequest[models.SplitSettlement](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/confirm", claim.ID), memberToken, nil, http.StatusOK)
	if decided.GroupID != nil || decided.GroupName != "" {
		t.Fatalf("nor her answer: %#v", decided)
	}
}
