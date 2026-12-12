package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/models"
)

// The production case of 11 Dec 2026. Two people share a group; she owes him.
// He records, outside any group, that she paid him. Before the fix:
//   - she was asked "Did it reach you?" about money she had sent;
//   - her balance never moved, because a settlement outside a group only ever
//     counted for whoever wrote it — though her prompt said it was "already
//     counted in your balance";
//   - so she went on to settle the whole old balance again from her side, and
//     that one in turn never reached his balance.
func TestReceiverRecordedDirectSettlementReachesThePayerWithoutAQuestion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)

	performJSONRequest[models.SplitBill](
		t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "1000.00", "currency": "INR",
			"date": "2026-12-01", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "600.00",
				"direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)
	if owes := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; owes != -60000 {
		t.Fatalf("expected her to owe 600 before settling, got %v", owes)
	}

	// He writes down that she paid him 500, with no group.
	settlement := performJSONRequest[models.SplitSettlement](
		t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": ownerFriendForMember.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-11",
			"payment_mode": "upi",
		}, http.StatusCreated,
	)
	if settlement.Status != models.SplitSettlementConfirmed {
		t.Fatalf("the receiver's own record has nobody to ask, got %q", settlement.Status)
	}
	if settlement.CounterpartyUserID == nil {
		t.Fatal("she is on Finnri, so she is still the counterparty")
	}

	// Told, not asked.
	types := notificationTypesFor(t, *settlement.CounterpartyUserID)
	if !hasNotificationType(types, "split.settlement.received") || hasNotificationType(types, "split.settlement.recorded") {
		t.Fatalf("expected an informational notice and no Confirm/Deny prompt, got %#v", types)
	}
	if pending := pendingSettlementsFor(t, router, memberToken); len(pending) != 0 {
		t.Fatalf("nothing should wait on her, got %#v", pending)
	}

	// Both sides now agree on what is left.
	if his := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; his != 10000 {
		t.Fatalf("expected him to be owed 100, got %v", his)
	}
	if hers := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; hers != -10000 {
		t.Fatalf("expected her to owe 100, got %v (the direct settlement did not reach her ledger)", hers)
	}

	// And she can see it, as her payment, on her Settlements screen.
	history := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		fmt.Sprintf("/v1/split/activity?type=settlement&friend_id=%d", memberFriendForOwner),
		memberToken, nil, http.StatusOK)
	if history.Total != 1 || history.Items[0].RecordID != settlement.ID {
		t.Fatalf("expected his direct record in her history, got %#v", history.Items)
	}
	if item := history.Items[0]; item.Direction != settlementDirectionUserPaidFriend || item.GroupID != nil {
		t.Fatalf("expected it restated as her paying him, outside any group: %#v", item)
	}
	// Recorded by him, not by her: an empty actor reads as "Recorded by you".
	if item := history.Items[0]; item.ActorName == "" {
		t.Fatalf("his record must carry his name on her screen: %#v", item)
	}
}

// The other direction still asks, and now moves both ledgers while it waits:
// her prompt's "already counted in your balance" has to be true for him too.
func TestPayerRecordedDirectSettlementCountsForBothAndADenialUndoesIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)

	performJSONRequest[models.SplitBill](
		t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "1000.00", "currency": "INR",
			"date": "2026-12-01", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "600.00",
				"direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)

	settlement := performJSONRequest[models.SplitSettlement](
		t, router, http.MethodPost, "/v1/split/settlements", memberToken,
		map[string]any{
			"friend_id": memberFriendForOwner, "amount": "600.00",
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-11",
			"payment_mode": "upi",
		}, http.StatusCreated,
	)
	if settlement.Status != models.SplitSettlementPending {
		t.Fatalf("a payer's claim waits for the receiver, got %q", settlement.Status)
	}
	pending := pendingSettlementsFor(t, router, ownerToken)
	if len(pending) != 1 || pending[0].ID != settlement.ID {
		t.Fatalf("expected the claim waiting on him, got %#v", pending)
	}

	if his := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; his != 0 {
		t.Fatalf("a pending claim already counts on his side too, got %v", his)
	}
	if hers := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; hers != 0 {
		t.Fatalf("and on hers, got %v", hers)
	}
	history := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		fmt.Sprintf("/v1/split/activity?type=settlement&friend_id=%d", ownerFriendForMember.ID),
		ownerToken, nil, http.StatusOK)
	if history.Total != 1 || history.Items[0].Direction != settlementDirectionFriendPaidUser {
		t.Fatalf("expected her claim in his history as her paying him, got %#v", history.Items)
	}

	performJSONRequest[models.SplitSettlement](t, router, http.MethodPost,
		fmt.Sprintf("/v1/split/settlements/%d/deny", settlement.ID), ownerToken, nil, http.StatusOK)

	if his := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; his != 60000 {
		t.Fatalf("a denial restores his side, got %v", his)
	}
	if hers := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; hers != -60000 {
		t.Fatalf("and hers, got %v", hers)
	}
	// The denied payment stays in his history, as it does in hers.
	history = performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		fmt.Sprintf("/v1/split/activity?type=settlement&friend_id=%d", ownerFriendForMember.ID),
		ownerToken, nil, http.StatusOK)
	if history.Total != 1 || history.Items[0].Status != models.SplitSettlementDenied {
		t.Fatalf("expected the denied claim to stay in his history, got %#v", history.Items)
	}
}

// One-on-one expenses read from both sides, like a group's. In production
// (11 Dec 2026) a ₹333 one-on-one bill he logged for her counted on his
// screen and did not exist on hers, so their balances never agreed.
func TestDirectBillWithAFinnriFriendCountsAndShowsOnBothSides(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberFriendForOwner := memberRowForOwner(t, router, memberToken, group.ID)
	hisBefore := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance
	hersBefore := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance

	// He pays ₹1,000 for medicine and puts ₹333 of it on her and ₹100 on a
	// colleague of his she has never met, with no group.
	colleague := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]any{"name": "Colleague", "phone": "9876543210", "email": "colleague@example.com"}, http.StatusCreated,
	)
	bill := performJSONRequest[models.SplitBill](
		t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Medicine Purchase", "total_amount": "1000.00", "currency": "INR",
			"date": "2026-10-21",
			"participants": []map[string]any{
				{"friend_id": ownerFriendForMember.ID, "share_amount": "333.00", "direction": splitDirectionFriendOwesUser},
				{"friend_id": colleague.ID, "share_amount": "100.00", "direction": splitDirectionFriendOwesUser},
			},
		}, http.StatusCreated,
	)
	// And one with somebody she has nothing to do with.
	neighbour := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", ownerToken,
		map[string]any{"name": "Neighbour"}, http.StatusCreated,
	)
	other := performJSONRequest[models.SplitBill](
		t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Parking", "total_amount": "100.00", "currency": "INR", "date": "2026-10-22",
			"participants": []map[string]any{{
				"friend_id": neighbour.ID, "share_amount": "50.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)

	if his := balanceFor(t, router, ownerToken, ownerFriendForMember.ID).NetBalance; his != hisBefore+33300 {
		t.Fatalf("expected him to be owed 333 more, got %v from %v", his, hisBefore)
	}
	if hers := balanceFor(t, router, memberToken, memberFriendForOwner).NetBalance; hers != hersBefore-33300 {
		t.Fatalf("expected her to owe 333 more, got %v from %v", hers, hersBefore)
	}

	// Listed for her, read from her side, and not hers to change.
	bills := performJSONRequest[[]models.SplitBill](t, router, http.MethodGet, "/v1/split/bills", memberToken, nil, http.StatusOK)
	var seen *models.SplitBill
	for index := range bills {
		if bills[index].ID == other.ID {
			t.Fatalf("a one-on-one bill with somebody else must not reach her: %#v", bills[index])
		}
		if bills[index].ID == bill.ID {
			seen = &bills[index]
		}
	}
	if seen == nil {
		t.Fatal("his one-on-one bill about her is missing from her bills")
	}
	if seen.ViewerCanEdit || seen.ViewerCanDelete {
		t.Fatalf("only its author can change it: %#v", seen)
	}
	// His address book stays his.
	for _, participant := range seen.Participants {
		if participant.Friend.Phone != "" || participant.Friend.Email != "" || participant.Friend.PhoneNormalized != "" {
			t.Fatalf("a one-on-one bill must not hand her his contacts' details: %#v", participant.Friend)
		}
	}
	var mine, his *models.SplitBillViewerShare
	for index := range seen.ViewerShares {
		share := &seen.ViewerShares[index]
		switch {
		case share.IsViewer:
			mine = share
		case share.Paid > 0:
			his = share
		}
	}
	if mine == nil || his == nil || mine.Share != 33300 || mine.Paid != 0 {
		t.Fatalf("expected her share of 333, paid by him: %#v", seen.ViewerShares)
	}
	if his.Paid != 100000 || his.FriendID != memberFriendForOwner {
		t.Fatalf("expected him as the payer, named by her own row for him: %#v", his)
	}
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/split/bills/%d", bill.ID), memberToken, nil, http.StatusNotFound)

	// In her feed, as his.
	feed := performJSONRequest[splitActivityPage](t, router, http.MethodGet,
		"/v1/split/activity?type=bill&page_size=100", memberToken, nil, http.StatusOK)
	found := false
	for _, item := range feed.Items {
		if item.RecordID == other.ID {
			t.Fatalf("the neighbour's bill must not be in her feed: %#v", item)
		}
		if item.RecordID == bill.ID {
			found = true
			if item.ActorName == "" {
				t.Fatalf("a bill he wrote should say so, or the app reads its rows as hers: %#v", item)
			}
			for _, participant := range item.Participants {
				if participant.Friend.Phone != "" || participant.Friend.Email != "" {
					t.Fatalf("the feed must not hand her his contacts' details either: %#v", participant.Friend)
				}
			}
		}
	}
	if !found {
		t.Fatal("his one-on-one bill about her is missing from her feed")
	}
}
