package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

type refundFixture struct {
	router   *gin.Engine
	token    string
	user     models.User
	cash     models.Account
	bank     models.Account
	expense  models.Entry
	friendID uint
}

// The device case from 9 Dec: ₹10,000 AC on rent paid in cash, ₹5,000 of it
// refundable, split in a group with Biwi owing ₹4,000 (40%).
func newRefundFixture(t *testing.T, withSplit bool) refundFixture {
	t.Helper()
	return newRefundFixtureOn(t, withSplit, useSmokeDatabase)
}

func newRefundFixtureOn(t *testing.T, withSplit bool, useDatabase func(*testing.T)) refundFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	cash := models.Account{UserID: user.ID, Type: "cash", Name: "Cash"}
	bank := models.Account{UserID: user.ID, Type: "bank", Name: "HDFC"}
	if err := database.DB.Create(&cash).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Create(&bank).Error; err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		"title": "AC on rent", "type": "expense", "amount": "10000", "mode": "Cash",
		"category": "Bills", "merchant": "Bindya AC wala", "tag": "Refundable",
		"date": "2026-08-19", "time": "14:29", "account_id": cash.ID,
		"refundable_amount": "5000", "refund_expected_on": "2026-11-19",
	}
	if withSplit {
		payload["split"] = map[string]any{
			"group_name": "Noida Home Greh Parvesh",
			"participants": []map[string]any{{
				"friend": map[string]any{"name": "Biwi"}, "share_amount": "4000",
				"direction": splitDirectionFriendOwesUser,
			}},
		}
	}
	expense := performJSONRequest[models.Entry](t, router, http.MethodPost, "/v1/entries", token, payload, http.StatusCreated)
	fixture := refundFixture{router: router, token: token, user: user, cash: cash, bank: bank, expense: expense}
	if withSplit {
		var participant models.SplitParticipant
		if err := database.DB.Where("user_id = ?", user.ID).First(&participant).Error; err != nil {
			t.Fatal(err)
		}
		fixture.friendID = participant.FriendID
	}
	return fixture
}

func (f refundFixture) receive(t *testing.T, body map[string]any, status int) refundReceiveResponse {
	t.Helper()
	return performJSONRequest[refundReceiveResponse](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/refundables/%d/receive", f.expense.ID), f.token, body, status)
}

func (f refundFixture) friendBalance(t *testing.T) string {
	t.Helper()
	balances := performJSONRequest[[]splitBalance](t, f.router, http.MethodGet, "/v1/split/balances", f.token, nil, http.StatusOK)
	for _, balance := range balances {
		if balance.Friend.ID == f.friendID {
			return balance.NetBalance.String()
		}
	}
	t.Fatalf("no balance for friend %d: %#v", f.friendID, balances)
	return ""
}

func TestReceivingRefundRecordsTheMoney(t *testing.T) {
	f := newRefundFixture(t, false)
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "time": "01:05"}, http.StatusOK)

	refund := got.RefundEntry
	if refund.Type != "income" || refund.Category != "Refund" || refund.Amount.String() != "5000.00" ||
		refund.Date != "2026-12-09" || refund.Time != "01:05" || refund.Title != "Refund · AC on rent" {
		t.Fatalf("refund entry = %#v", refund)
	}
	if refund.AccountID == nil || *refund.AccountID != f.cash.ID || refund.Mode != "Cash" {
		t.Fatalf("refund should land in the expense's account: %#v", refund)
	}
	if refund.RefundOfEntryID == nil || *refund.RefundOfEntryID != f.expense.ID {
		t.Fatalf("refund entry is not linked back: %#v", refund.RefundOfEntryID)
	}
	expense := got.Entry
	if expense.RefundStatus == nil || *expense.RefundStatus != refundStatusReceived ||
		expense.RefundResolvedAt == nil || expense.RefundEntryID == nil || *expense.RefundEntryID != refund.ID {
		t.Fatalf("expense not marked received with its link: %#v", expense)
	}
	if expense.RefundSplit != nil {
		t.Fatalf("no split, yet a split adjustment: %#v", expense.RefundSplit)
	}
	// Twice is a conflict, not a second ₹5,000.
	f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09"}, http.StatusConflict)
	if got := countRows(t, &models.Entry{}, "user_id = ? AND refund_of_entry_id = ?", f.user.ID, f.expense.ID); got != 1 {
		t.Fatalf("refund entries = %d, want 1", got)
	}
}

func TestReceivingRefundIntoAnotherAccount(t *testing.T) {
	f := newRefundFixture(t, false)
	got := f.receive(t, map[string]any{"amount": "4500.50", "date": "2026-12-09", "account_id": f.bank.ID}, http.StatusOK)
	if got.RefundEntry.AccountID == nil || *got.RefundEntry.AccountID != f.bank.ID ||
		got.RefundEntry.Mode != "Bank Account" || got.RefundEntry.Amount.String() != "4500.50" {
		t.Fatalf("refund entry = %#v", got.RefundEntry)
	}
}

func TestReceivingRefundWithNoSavedAccount(t *testing.T) {
	f := newRefundFixture(t, false)
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "mode": "UPI"}, http.StatusOK)
	if got.RefundEntry.AccountID != nil || got.RefundEntry.Mode != "UPI" {
		t.Fatalf("refund entry = %#v", got.RefundEntry)
	}
}

func TestReceivingRefundValidates(t *testing.T) {
	f := newRefundFixture(t, false)
	other, _ := createPaidBillingTestUserSession(t)
	foreign := models.Account{UserID: other.ID, Type: "bank", Name: "Theirs"}
	if err := database.DB.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]map[string]any{
		"zero":            {"amount": "0", "date": "2026-12-09"},
		"over total":      {"amount": "10000.01", "date": "2026-12-09"},
		"bad date":        {"amount": "5000", "date": "9 Dec"},
		"foreign account": {"amount": "5000", "date": "2026-12-09", "account_id": foreign.ID},
		"no split":        {"amount": "5000", "date": "2026-12-09", "share_with_split": true},
		"bad mode":        {"amount": "5000", "date": "2026-12-09", "mode": "Barter"},
	} {
		t.Run(name, func(t *testing.T) {
			f.receive(t, body, http.StatusUnprocessableEntity)
		})
	}
	if got := countRows(t, &models.Entry{}, "user_id = ? AND type = ?", f.user.ID, "income"); got != 0 {
		t.Fatalf("a refused receive wrote %d entries", got)
	}
	var expense models.Entry
	if err := database.DB.First(&expense, f.expense.ID).Error; err != nil {
		t.Fatal(err)
	}
	if *expense.RefundStatus != refundStatusPending {
		t.Fatalf("a refused receive changed the status to %q", *expense.RefundStatus)
	}
}

func TestSharedRefundCutsTheSplitInProportion(t *testing.T) {
	f := newRefundFixture(t, true)
	if got := f.friendBalance(t); got != "4000.00" {
		t.Fatalf("before: Biwi owes %s, want 4000.00", got)
	}
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "share_with_split": true}, http.StatusOK)

	// Biwi carried 40% of the bill, so 40% of the ₹5,000 is theirs.
	if got := f.friendBalance(t); got != "2000.00" {
		t.Fatalf("after: Biwi owes %s, want 2000.00", got)
	}
	adjustment := got.Entry.RefundSplit
	if adjustment == nil || adjustment.Amount.String() != "5000.00" || len(adjustment.Shares) != 1 ||
		adjustment.Shares[0].FriendID != f.friendID ||
		adjustment.Shares[0].Before.String() != "4000.00" || adjustment.Shares[0].After.String() != "2000.00" {
		t.Fatalf("split adjustment = %#v", adjustment)
	}
	var bill models.SplitBill
	if err := database.DB.Where("entry_id = ?", f.expense.ID).First(&bill).Error; err != nil {
		t.Fatal(err)
	}
	if bill.TotalAmount.String() != "5000.00" {
		t.Fatalf("bill total = %s, want what the AC cost in the end, 5000.00", bill.TotalAmount)
	}

	// An edit of the expense keeps the refund off the bill.
	performJSONRequest[models.Entry](t, f.router, http.MethodPut, fmt.Sprintf("/v1/entries/%d", f.expense.ID), f.token,
		map[string]any{"title": "AC on rent (summer)", "split": map[string]any{
			"group_id": bill.GroupID, "participants": []map[string]any{{
				"friend_id": f.friendID, "share_amount": "2000", "direction": splitDirectionFriendOwesUser,
			}},
		}}, http.StatusOK)
	if err := database.DB.Where("entry_id = ?", f.expense.ID).First(&bill).Error; err != nil {
		t.Fatal(err)
	}
	if bill.TotalAmount.String() != "5000.00" {
		t.Fatalf("after edit, bill total = %s, want 5000.00", bill.TotalAmount)
	}
}

func TestSharedRefundAfterFriendSettled(t *testing.T) {
	f := newRefundFixture(t, true)
	var bill models.SplitBill
	if err := database.DB.Where("entry_id = ?", f.expense.ID).First(&bill).Error; err != nil {
		t.Fatal(err)
	}
	performJSONRequest[models.SplitSettlement](t, f.router, http.MethodPost, "/v1/split/settlements", f.token,
		map[string]any{
			"friend_id": f.friendID, "group_id": bill.GroupID, "amount": "4000", "date": "2026-08-20",
			"direction": settlementDirectionFriendPaidUser, "payment_mode": "UPI",
		}, http.StatusCreated)
	if got := f.friendBalance(t); got != "0.00" {
		t.Fatalf("settled: balance %s, want 0.00", got)
	}
	f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "share_with_split": true}, http.StatusOK)
	// Biwi paid ₹4,000 of what turned out to cost them ₹2,000: you owe them ₹2,000.
	if got := f.friendBalance(t); got != "-2000.00" {
		t.Fatalf("after refund: balance %s, want -2000.00", got)
	}
}

func TestKeepingRefundLeavesTheSplit(t *testing.T) {
	f := newRefundFixture(t, true)
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "share_with_split": false}, http.StatusOK)
	if got.Entry.RefundSplit != nil {
		t.Fatalf("kept refund cut the split: %#v", got.Entry.RefundSplit)
	}
	if got := f.friendBalance(t); got != "4000.00" {
		t.Fatalf("kept refund: Biwi owes %s, want 4000.00", got)
	}
}

func TestUndoingRefundPutsEverythingBack(t *testing.T) {
	for _, how := range []string{"reopen", "delete refund entry"} {
		t.Run(how, func(t *testing.T) {
			f := newRefundFixture(t, true)
			got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "share_with_split": true}, http.StatusOK)
			if how == "reopen" {
				performJSONRequest[models.Entry](t, f.router, http.MethodPatch,
					fmt.Sprintf("/v1/refundables/%d", f.expense.ID), f.token,
					map[string]any{"status": refundStatusPending}, http.StatusOK)
			} else {
				performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
					fmt.Sprintf("/v1/entries/%d", got.RefundEntry.ID), f.token, nil, http.StatusOK)
			}
			if n := countRows(t, &models.Entry{}, "id = ?", got.RefundEntry.ID); n != 0 {
				t.Fatal("refund entry survived the undo")
			}
			var expense models.Entry
			if err := database.DB.First(&expense, f.expense.ID).Error; err != nil {
				t.Fatal(err)
			}
			if *expense.RefundStatus != refundStatusPending || expense.RefundEntryID != nil ||
				expense.RefundResolvedAt != nil || expense.RefundSplit != nil {
				t.Fatalf("expense not reopened: %#v", expense)
			}
			if got := f.friendBalance(t); got != "4000.00" {
				t.Fatalf("after undo: Biwi owes %s, want 4000.00", got)
			}
			var bill models.SplitBill
			if err := database.DB.Where("entry_id = ?", f.expense.ID).First(&bill).Error; err != nil {
				t.Fatal(err)
			}
			if bill.TotalAmount.String() != "10000.00" {
				t.Fatalf("after undo, bill total = %s", bill.TotalAmount)
			}
			// And it can be received again.
			f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-10"}, http.StatusOK)
		})
	}
}

func TestRecordingMoneyForARefundMarkedReceivedEarlier(t *testing.T) {
	f := newRefundFixture(t, false)
	// What older app builds do: flip the status, record nothing.
	old := performJSONRequest[models.Entry](t, f.router, http.MethodPatch,
		fmt.Sprintf("/v1/refundables/%d", f.expense.ID), f.token,
		map[string]any{"status": refundStatusReceived}, http.StatusOK)
	if old.RefundResolvedAt == nil || old.RefundEntryID != nil {
		t.Fatalf("legacy received = %#v", old)
	}
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09"}, http.StatusOK)
	if got.Entry.RefundEntryID == nil || *got.Entry.RefundEntryID != got.RefundEntry.ID {
		t.Fatalf("money not recorded for the earlier receive: %#v", got.Entry)
	}
	// Once recorded, it cannot be written off behind the record's back.
	performJSONRequest[map[string]any](t, f.router, http.MethodPatch,
		fmt.Sprintf("/v1/refundables/%d", f.expense.ID), f.token,
		map[string]any{"status": refundStatusWrittenOff}, http.StatusConflict)
}

func TestWritingOffRecordsWhen(t *testing.T) {
	f := newRefundFixture(t, false)
	got := performJSONRequest[models.Entry](t, f.router, http.MethodPatch,
		fmt.Sprintf("/v1/refundables/%d", f.expense.ID), f.token,
		map[string]any{"status": refundStatusWrittenOff}, http.StatusOK)
	if got.RefundResolvedAt == nil {
		t.Fatal("written-off refund has no date")
	}
	f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09"}, http.StatusConflict)
}

func TestRefundSplitCutsRound(t *testing.T) {
	bill := models.SplitBill{TotalAmount: 300000, Participants: []models.SplitParticipant{
		{FriendID: 1, ShareAmount: 100000, Direction: splitDirectionFriendOwesUser},
		{FriendID: 2, ShareAmount: 100000, Direction: splitDirectionFriendOwesUser},
	}}
	cuts, ok := refundSplitCuts(bill, 100000) // ₹1,000 back on ₹3,000 split three ways
	if !ok || cuts[0].After.String() != "666.67" || cuts[1].After.String() != "666.67" {
		t.Fatalf("cuts = %#v", cuts)
	}
	bill.Participants[1].Direction = splitDirectionUserOwesFriend
	if _, ok := refundSplitCuts(bill, 100000); ok {
		t.Fatal("a bill a friend paid must not be shareable")
	}
	if _, ok := refundSplitCuts(bill, 300000); ok {
		t.Fatal("a refund of the whole bill must not empty it")
	}
}

// The same receive, share and undo on PostgreSQL: the JSONB column, the
// self-referencing keys and the claim run there, not on SQLite. Skipped
// without TEST_POSTGRES_DSN.
func TestPostgresSharedRefundReceiveAndUndo(t *testing.T) {
	f := newRefundFixtureOn(t, true, usePostgresEntryKeyDB)
	got := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09", "share_with_split": true}, http.StatusOK)
	if got := f.friendBalance(t); got != "2000.00" {
		t.Fatalf("after: Biwi owes %s, want 2000.00", got)
	}
	var stored models.Entry
	if err := database.DB.First(&stored, f.expense.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RefundSplit == nil || stored.RefundSplit.Shares[0].After.String() != "2000.00" {
		t.Fatalf("stored adjustment = %#v", stored.RefundSplit)
	}
	f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-09"}, http.StatusConflict)
	performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
		fmt.Sprintf("/v1/entries/%d", got.RefundEntry.ID), f.token, nil, http.StatusOK)
	if got := f.friendBalance(t); got != "4000.00" {
		t.Fatalf("after undo: Biwi owes %s, want 4000.00", got)
	}
	// Deleting the expense keeps a refund entry, unlinked.
	again := f.receive(t, map[string]any{"amount": "5000", "date": "2026-12-10"}, http.StatusOK)
	performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
		fmt.Sprintf("/v1/entries/%d", f.expense.ID), f.token, nil, http.StatusOK)
	var orphan models.Entry
	if err := database.DB.First(&orphan, again.RefundEntry.ID).Error; err != nil {
		t.Fatal(err)
	}
	if orphan.RefundOfEntryID != nil {
		t.Fatalf("refund entry still points at a deleted expense: %d", *orphan.RefundOfEntryID)
	}
}
