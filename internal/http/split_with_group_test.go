package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The owner makes a group, records what they have already spent, and only then
// shares the link. Before split_with_group the composer let them fill in the
// whole expense and the save was refused ("Choose at least one friend"),
// because nobody was in the group yet to name.
func TestSoloGroupExpenseSplitsWithWhoeverJoins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	_, ownerToken := createPaidBillingTestUserSession(t)
	accounts := performJSONRequest[[]models.Account](
		t, router, http.MethodGet, "/v1/accounts", ownerToken, nil, http.StatusOK,
	)
	group := performJSONRequest[models.SplitGroup](
		t, router, http.MethodPost, "/v1/split/groups", ownerToken,
		map[string]any{"name": "Nonu Monu Org", "kind": "other", "friend_ids": []uint{}},
		http.StatusCreated,
	)

	entryBody := func(split map[string]any) map[string]any {
		return map[string]any{
			"title": "Developer account", "type": "expense", "amount": "2363.24",
			"currency": "INR", "source": "manual", "mode": "Cash", "category": "Work",
			"date": "2026-09-05", "account_id": accounts[0].ID, "split": split,
		}
	}

	// A split naming nobody is still refused: it is the flag that says who.
	performJSONRequest[map[string]any](
		t, router, http.MethodPost, "/v1/entries", ownerToken,
		entryBody(map[string]any{"group_id": group.ID, "participants": []any{}}),
		http.StatusUnprocessableEntity,
	)

	entry := performJSONRequest[models.Entry](
		t, router, http.MethodPost, "/v1/entries", ownerToken,
		entryBody(map[string]any{"group_id": group.ID, "split_with_group": true}),
		http.StatusCreated,
	)
	billPath := fmt.Sprintf("/v1/split/bills/by-entry/%d", entry.ID)
	bill := performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, ownerToken, nil, http.StatusOK)
	if bill == nil || !bill.SplitWithGroup || len(bill.Participants) != 0 {
		t.Fatalf("a group of one should hold the expense with no shares yet, got %#v", bill)
	}

	link := performJSONRequest[splitGroupInviteResponse](
		t, router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", group.ID),
		ownerToken, nil, http.StatusOK,
	)
	join := func(token string) {
		performJSONRequest[splitGroupInviteAcceptResponse](
			t, router, http.MethodPost, fmt.Sprintf("/v1/split/invites/%s/accept", link.Token),
			token, nil, http.StatusOK,
		)
	}
	ownerShares := func() map[uint]string {
		reread := performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, ownerToken, nil, http.StatusOK)
		shares := map[uint]string{}
		for _, participant := range reread.Participants {
			if participant.Direction != splitDirectionFriendOwesUser {
				t.Fatalf("everybody owes the owner on an expense they paid, got %#v", participant)
			}
			shares[participant.FriendID] = participant.ShareAmount.String()
		}
		return shares
	}

	// The first person through the link takes half.
	_, firstToken := createPaidBillingTestUserSession(t)
	join(firstToken)
	shares := ownerShares()
	if len(shares) != 1 {
		t.Fatalf("one person joined, so one share, got %#v", shares)
	}
	for _, share := range shares {
		if share != "1181.62" {
			t.Fatalf("half of 2363.24 is 1181.62, got %s", share)
		}
	}
	firstBills := performJSONRequest[[]models.SplitBill](
		t, router, http.MethodGet, "/v1/split/bills", firstToken, nil, http.StatusOK,
	)
	if len(firstBills) != 1 {
		t.Fatalf("the person who joined should see the expense already there, got %#v", firstBills)
	}
	firstSelf := billViewerShare(t, firstBills[0], func(s models.SplitBillViewerShare) bool { return s.IsViewer })
	if firstSelf.Share.String() != "1181.62" {
		t.Fatalf("on their own phone they carry 1181.62, got %#v", firstSelf)
	}

	// Only the owner can split with everybody who joins.
	memberAccounts := performJSONRequest[[]models.Account](
		t, router, http.MethodGet, "/v1/accounts", firstToken, nil, http.StatusOK,
	)
	memberBody := entryBody(map[string]any{"group_id": group.ID, "split_with_group": true})
	memberBody["account_id"] = memberAccounts[0].ID
	performJSONRequest[map[string]any](
		t, router, http.MethodPost, "/v1/entries", firstToken, memberBody, http.StatusUnprocessableEntity,
	)

	// A second arrival re-divides it in three. The owner carries the odd paisa.
	_, secondToken := createPaidBillingTestUserSession(t)
	join(secondToken)
	shares = ownerShares()
	if len(shares) != 2 {
		t.Fatalf("two people joined, so two shares, got %#v", shares)
	}
	var secondFriendID uint
	for friendID, share := range shares {
		if share != "787.74" {
			t.Fatalf("a third of 2363.24 is 787.74 each, got %#v", shares)
		}
		secondFriendID = friendID
	}

	// Once somebody settles up, the shares stand as they are — from that
	// moment, so an edit opened afterwards does not see the flag either.
	performJSONRequest[models.SplitSettlement](
		t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
		map[string]any{
			"friend_id": secondFriendID, "group_id": group.ID, "amount": "787.74",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-09-10",
		}, http.StatusCreated,
	)
	if settledBill := performJSONRequest[*models.SplitBill](
		t, router, http.MethodGet, billPath, ownerToken, nil, http.StatusOK,
	); settledBill.SplitWithGroup {
		t.Fatalf("settling up should stop the bill following the roster straight away")
	}
	_, thirdToken := createPaidBillingTestUserSession(t)
	join(thirdToken)
	if after := ownerShares(); len(after) != 2 {
		t.Fatalf("a settled group should not re-divide for a late arrival, got %#v", after)
	}
	var reread models.SplitBill
	if err := database.DB.First(&reread, bill.ID).Error; err != nil {
		t.Fatalf("reload bill: %v", err)
	}
	if reread.SplitWithGroup {
		t.Fatalf("the bill should stop following the roster once somebody settled")
	}
}

// Naming the shares by hand replaces "split with everyone who joins", and a
// friend added to the roster afterwards leaves the bill alone.
func TestEditingTheSplitStopsFollowingTheGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	_, token := createPaidBillingTestUserSession(t)
	accounts := performJSONRequest[[]models.Account](
		t, router, http.MethodGet, "/v1/accounts", token, nil, http.StatusOK,
	)
	group := performJSONRequest[models.SplitGroup](
		t, router, http.MethodPost, "/v1/split/groups", token,
		map[string]any{"name": "Trip", "kind": "trip", "friend_ids": []uint{}},
		http.StatusCreated,
	)
	body := map[string]any{
		"title": "Hotel", "type": "expense", "amount": "3000.00", "currency": "INR",
		"source": "manual", "mode": "Cash", "category": "Travel", "date": "2026-09-05",
		"account_id": accounts[0].ID,
		"split":      map[string]any{"group_id": group.ID, "split_with_group": true},
	}
	entry := performJSONRequest[models.Entry](t, router, http.MethodPost, "/v1/entries", token, body, http.StatusCreated)

	// Adding a member by hand counts as somebody joining.
	riya := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]any{"name": "Riya"}, http.StatusCreated,
	)
	performJSONRequest[models.SplitGroup](
		t, router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", group.ID), token,
		map[string]any{"name": "Trip", "kind": "trip", "friend_ids": []uint{riya.ID}}, http.StatusOK,
	)
	billPath := fmt.Sprintf("/v1/split/bills/by-entry/%d", entry.ID)
	bill := performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, token, nil, http.StatusOK)
	if len(bill.Participants) != 1 || bill.Participants[0].ShareAmount.String() != "1500.00" {
		t.Fatalf("adding Riya should give her half, got %#v", bill.Participants)
	}

	// The owner then sets Riya's share by hand.
	body["split"] = map[string]any{
		"group_id": group.ID,
		"participants": []map[string]any{
			{"friend_id": riya.ID, "share_amount": "1000.00", "direction": splitDirectionFriendOwesUser},
		},
	}
	performJSONRequest[models.Entry](
		t, router, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), token, body, http.StatusOK,
	)
	bill = performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, token, nil, http.StatusOK)
	if bill.SplitWithGroup {
		t.Fatalf("an edited split should stop following the group")
	}

	aman := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]any{"name": "Aman"}, http.StatusCreated,
	)
	performJSONRequest[models.SplitGroup](
		t, router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", group.ID), token,
		map[string]any{"name": "Trip", "kind": "trip", "friend_ids": []uint{riya.ID, aman.ID}}, http.StatusOK,
	)
	bill = performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, token, nil, http.StatusOK)
	if len(bill.Participants) != 1 || bill.Participants[0].ShareAmount.String() != "1000.00" {
		t.Fatalf("a hand-set split should not take in a later arrival, got %#v", bill.Participants)
	}
}

func TestEqualFriendSharesNeverExceedTheBill(t *testing.T) {
	for _, tc := range []struct {
		total   models.Money
		friends int
		each    models.Money
	}{
		{236324, 1, 118162},
		{236324, 2, 78774},
		{100, 2, 33},
		{1, 3, 0},
	} {
		shares := equalFriendShares(tc.total, tc.friends)
		if len(shares) != tc.friends {
			t.Fatalf("%d friends should get %d shares, got %v", tc.friends, tc.friends, shares)
		}
		sum := models.Money(0)
		for _, share := range shares {
			if share != tc.each {
				t.Fatalf("total %d over %d friends: each should be %d, got %v", tc.total, tc.friends, tc.each, shares)
			}
			sum += share
		}
		if sum > tc.total {
			t.Fatalf("shares %v exceed total %d", shares, tc.total)
		}
	}
	if shares := equalFriendShares(1000, 0); shares != nil {
		t.Fatalf("nobody to share with means no shares, got %v", shares)
	}
}

// A settlement does not have to name the group: one recorded from a friend's
// page, or by the member from their side, still paid off these shares.
func TestSettlementOutsideTheGroupStopsTheResplit(t *testing.T) {
	for _, recordedBy := range []string{"owner", "member"} {
		t.Run(recordedBy, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			useSmokeDatabase(t)
			router := smokeRouter(t)

			_, ownerToken := createPaidBillingTestUserSession(t)
			accounts := performJSONRequest[[]models.Account](
				t, router, http.MethodGet, "/v1/accounts", ownerToken, nil, http.StatusOK,
			)
			group := performJSONRequest[models.SplitGroup](
				t, router, http.MethodPost, "/v1/split/groups", ownerToken,
				map[string]any{"name": "Flat", "kind": "home", "friend_ids": []uint{}},
				http.StatusCreated,
			)
			entry := performJSONRequest[models.Entry](
				t, router, http.MethodPost, "/v1/entries", ownerToken,
				map[string]any{
					"title": "Deposit", "type": "expense", "amount": "3000.00", "currency": "INR",
					"source": "manual", "mode": "Cash", "category": "Housing", "date": "2026-09-05",
					"account_id": accounts[0].ID,
					"split":      map[string]any{"group_id": group.ID, "split_with_group": true},
				}, http.StatusCreated,
			)
			link := performJSONRequest[splitGroupInviteResponse](
				t, router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/invite-link", group.ID),
				ownerToken, nil, http.StatusOK,
			)
			_, memberToken := createPaidBillingTestUserSession(t)
			accepted := performJSONRequest[splitGroupInviteAcceptResponse](
				t, router, http.MethodPost, fmt.Sprintf("/v1/split/invites/%s/accept", link.Token),
				memberToken, nil, http.StatusOK,
			)

			if recordedBy == "owner" {
				performJSONRequest[models.SplitSettlement](
					t, router, http.MethodPost, "/v1/split/settlements", ownerToken,
					map[string]any{
						"friend_id": accepted.Friend.ID, "amount": "1500.00",
						"direction": settlementDirectionFriendPaidUser, "date": "2026-09-10",
					}, http.StatusCreated,
				)
			} else {
				groups := performJSONRequest[[]models.SplitGroup](
					t, router, http.MethodGet, "/v1/split/groups", memberToken, nil, http.StatusOK,
				)
				var ownerRowID uint
				for _, member := range groups[0].ViewerMembers {
					if !member.IsViewer {
						ownerRowID = member.FriendID
					}
				}
				performJSONRequest[models.SplitSettlement](
					t, router, http.MethodPost, "/v1/split/settlements", memberToken,
					map[string]any{
						"friend_id": ownerRowID, "amount": "1500.00",
						"direction": settlementDirectionUserPaidFriend, "date": "2026-09-10",
					}, http.StatusCreated,
				)
			}

			billPath := fmt.Sprintf("/v1/split/bills/by-entry/%d", entry.ID)
			bill := performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, ownerToken, nil, http.StatusOK)
			if bill.SplitWithGroup {
				t.Fatalf("a settlement between the owner and a member should freeze the split")
			}

			_, lateToken := createPaidBillingTestUserSession(t)
			performJSONRequest[splitGroupInviteAcceptResponse](
				t, router, http.MethodPost, fmt.Sprintf("/v1/split/invites/%s/accept", link.Token),
				lateToken, nil, http.StatusOK,
			)
			bill = performJSONRequest[*models.SplitBill](t, router, http.MethodGet, billPath, ownerToken, nil, http.StatusOK)
			if len(bill.Participants) != 1 || bill.Participants[0].ShareAmount.String() != "1500.00" {
				t.Fatalf("the paid-against share should stand for a late arrival, got %#v", bill.Participants)
			}
		})
	}
}

// The newcomer is on the roster by the time the re-split asks whether money
// has changed hands, but holds no share of these bills yet. A payment they
// made for something else must not read as one made against them.
func TestAnEarlierPaymentFromANewcomerDoesNotFreezeTheSplit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	_, token := createPaidBillingTestUserSession(t)
	accounts := performJSONRequest[[]models.Account](t, router, http.MethodGet, "/v1/accounts", token, nil, http.StatusOK)
	group := performJSONRequest[models.SplitGroup](
		t, router, http.MethodPost, "/v1/split/groups", token,
		map[string]any{"name": "Goa", "kind": "trip", "friend_ids": []uint{}}, http.StatusCreated,
	)
	entry := performJSONRequest[models.Entry](
		t, router, http.MethodPost, "/v1/entries", token,
		map[string]any{
			"title": "Villa", "type": "expense", "amount": "3000.00", "currency": "INR",
			"source": "manual", "mode": "Cash", "category": "Travel", "date": "2026-09-05",
			"account_id": accounts[0].ID,
			"split":      map[string]any{"group_id": group.ID, "split_with_group": true},
		}, http.StatusCreated,
	)

	// An old friend pays back a dinner that has nothing to do with the trip.
	riya := performJSONRequest[models.SplitFriend](
		t, router, http.MethodPost, "/v1/split/friends", token, map[string]any{"name": "Riya"}, http.StatusCreated,
	)
	performJSONRequest[models.SplitBill](t, router, http.MethodPost, "/v1/split/bills", token,
		map[string]any{
			"title": "Dinner", "total_amount": "1000.00", "currency": "INR", "date": "2026-09-06",
			"participants": []map[string]any{{
				"friend_id": riya.ID, "share_amount": "500.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated)
	performJSONRequest[models.SplitSettlement](
		t, router, http.MethodPost, "/v1/split/settlements", token,
		map[string]any{
			"friend_id": riya.ID, "amount": "500.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-09-07",
		}, http.StatusCreated,
	)

	// Then she is added to the trip.
	performJSONRequest[models.SplitGroup](
		t, router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", group.ID), token,
		map[string]any{"name": "Goa", "kind": "trip", "friend_ids": []uint{riya.ID}}, http.StatusOK,
	)
	bill := performJSONRequest[*models.SplitBill](
		t, router, http.MethodGet, fmt.Sprintf("/v1/split/bills/by-entry/%d", entry.ID), token, nil, http.StatusOK,
	)
	if !bill.SplitWithGroup {
		t.Fatalf("a payment for something else froze the trip's split")
	}
	if len(bill.Participants) != 1 || bill.Participants[0].FriendID != riya.ID ||
		bill.Participants[0].ShareAmount.String() != "1500.00" {
		t.Fatalf("Riya should carry half of 3000, got %#v", bill.Participants)
	}
}

// Undoing a shared refund adds back what each friend was cut. Somebody who
// joined after the refund was never cut, so the bill is divided equally again
// rather than left with the old member carrying more.
func TestUndoingARefundAfterSomebodyJoinedKeepsSharesEqual(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)

	user, token := createPaidBillingTestUserSession(t)
	cash := models.Account{UserID: user.ID, Type: "cash", Name: "Cash"}
	if err := database.DB.Create(&cash).Error; err != nil {
		t.Fatal(err)
	}
	group := performJSONRequest[models.SplitGroup](
		t, router, http.MethodPost, "/v1/split/groups", token,
		map[string]any{"name": "Flat", "kind": "home", "friend_ids": []uint{}}, http.StatusCreated,
	)
	entry := performJSONRequest[models.Entry](
		t, router, http.MethodPost, "/v1/entries", token,
		map[string]any{
			"title": "Deposit", "type": "expense", "amount": "900", "mode": "Cash",
			"category": "Bills", "tag": "Refundable", "date": "2026-08-19", "account_id": cash.ID,
			"refundable_amount": "300", "refund_expected_on": "2026-11-19",
			"split": map[string]any{"group_id": group.ID, "split_with_group": true},
		}, http.StatusCreated,
	)
	addFriend := func(name string) models.SplitFriend {
		return performJSONRequest[models.SplitFriend](
			t, router, http.MethodPost, "/v1/split/friends", token, map[string]any{"name": name}, http.StatusCreated,
		)
	}
	setRoster := func(friendIDs ...uint) {
		performJSONRequest[models.SplitGroup](
			t, router, http.MethodPut, fmt.Sprintf("/v1/split/groups/%d", group.ID), token,
			map[string]any{"name": "Flat", "kind": "home", "friend_ids": friendIDs}, http.StatusOK,
		)
	}
	shares := func() (string, map[uint]string) {
		bill := performJSONRequest[*models.SplitBill](
			t, router, http.MethodGet, fmt.Sprintf("/v1/split/bills/by-entry/%d", entry.ID), token, nil, http.StatusOK,
		)
		byFriend := map[uint]string{}
		for _, participant := range bill.Participants {
			byFriend[participant.FriendID] = participant.ShareAmount.String()
		}
		return bill.TotalAmount.String(), byFriend
	}

	asha := addFriend("Asha")
	setRoster(asha.ID)
	performJSONRequest[refundReceiveResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/refundables/%d/receive", entry.ID), token,
		map[string]any{"amount": "300", "date": "2026-12-09", "share_with_split": true}, http.StatusOK)
	bina := addFriend("Bina")
	setRoster(asha.ID, bina.ID)
	if total, got := shares(); total != "600.00" || got[asha.ID] != "200.00" || got[bina.ID] != "200.00" {
		t.Fatalf("after the refund and a second join: total %s, shares %#v; want 600.00 in thirds", total, got)
	}

	performJSONRequest[models.Entry](t, router, http.MethodPatch,
		fmt.Sprintf("/v1/refundables/%d", entry.ID), token,
		map[string]any{"status": refundStatusPending}, http.StatusOK)
	if total, got := shares(); total != "900.00" || got[asha.ID] != "300.00" || got[bina.ID] != "300.00" {
		t.Fatalf("after the undo: total %s, shares %#v; want 900.00 in thirds", total, got)
	}
}
