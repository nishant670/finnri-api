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
