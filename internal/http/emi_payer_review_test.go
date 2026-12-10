package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// What the review of the first build found. Each test is one of its points.

// A plan's group reads every payment in it as a payment of the plan's months,
// so it can hold nothing else: an ordinary bill is refused whichever way it
// tries to get in.
func TestFriendEMIGroupTakesNoOrdinaryBills(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	groupID := created.Payer.GroupID
	share := []map[string]any{{"friend_id": f.friend.ID, "share_amount": "400.00", "direction": splitDirectionFriendOwesUser}}
	refused := func(method, target string, body map[string]any) {
		t.Helper()
		got := performJSONRequest[map[string]any](t, f.router, method, target, f.ownerToken, body, http.StatusConflict)
		if got["error"] != "split_group_holds_emi" || got["message"] == "" {
			t.Fatalf("%s %s = %#v, want split_group_holds_emi with a message", method, target, got)
		}
	}

	// A bill created in the group.
	dinner := map[string]any{"title": "Dinner", "total_amount": "800.00", "date": "2026-08-12", "participants": share}
	inGroup := map[string]any{"group_id": groupID}
	for key, value := range dinner {
		inGroup[key] = value
	}
	refused(http.MethodPost, "/v1/split/bills", inGroup)

	// A bill made elsewhere and moved in.
	bill := performJSONRequest[models.SplitBill](
		t, f.router, http.MethodPost, "/v1/split/bills", f.ownerToken, dinner, http.StatusCreated,
	)
	refused(http.MethodPut, fmt.Sprintf("/v1/split/bills/%d", bill.ID), inGroup)

	// A transaction saved with a split into the group, and one edited into it.
	var cash models.Account
	if err := database.DB.Where("user_id = ? AND LOWER(type) = ?", f.owner.ID, "cash").First(&cash).Error; err != nil {
		t.Fatal(err)
	}
	expense := map[string]any{
		"title": "Dinner", "type": "expense", "amount": "800.00", "currency": "INR", "source": "manual",
		"mode": "Cash", "category": "Food & Drinks", "date": "2026-08-12", "account_id": cash.ID,
	}
	split := map[string]any{"group_id": groupID, "participants": []map[string]any{{"friend_id": f.friend.ID, "share_amount": "400.00"}}}
	withSplit := map[string]any{"split": split}
	for key, value := range expense {
		withSplit[key] = value
	}
	entriesBefore := countRows(t, &models.Entry{}, "user_id = ?", f.owner.ID)
	refused(http.MethodPost, "/v1/entries", withSplit)
	if got := countRows(t, &models.Entry{}, "user_id = ?", f.owner.ID); got != entriesBefore {
		t.Fatalf("a refused split must not save the transaction either: %d entries, had %d", got, entriesBefore)
	}
	entry := performJSONRequest[models.Entry](t, f.router, http.MethodPost, "/v1/entries", f.ownerToken, expense, http.StatusCreated)
	refused(http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), map[string]any{"split": split})

	if got := countRows(t, &models.SplitBill{}, "group_id = ?", groupID); got != 0 {
		t.Fatalf("%d ordinary bills got into the EMI group", got)
	}

	// The same holds once months are billed and the payer has been removed:
	// the months they still owe are read from this group.
	f.bill(t, "2026-08-10")
	performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK,
	)
	refused(http.MethodPost, "/v1/split/bills", inGroup)

	// Any other group is as it always was.
	other := performJSONRequest[models.SplitGroup](
		t, f.router, http.MethodPost, "/v1/split/groups", f.ownerToken,
		map[string]any{"name": "Flat", "friend_ids": []uint{f.friend.ID}}, http.StatusCreated,
	)
	elsewhere := map[string]any{"group_id": other.ID}
	for key, value := range dinner {
		elsewhere[key] = value
	}
	performJSONRequest[models.SplitBill](t, f.router, http.MethodPost, "/v1/split/bills", f.ownerToken, elsewhere, http.StatusCreated)
}

// A friend who has not said yes, or said no, is not asked to vouch for a
// payment on an EMI they never agreed to. The owner's "received" stands on the
// owner's word and nothing is sent to them.
func TestFriendEMIReceivedIsNotPutToAFriendWhoHasNotAccepted(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	if created.Payer.CounterpartyUserID == nil || created.Payer.Status != models.EMIPayerPending {
		t.Fatalf("fixture: expected a pending payer linked to an account, got %#v", created.Payer)
	}
	f.bill(t, "2026-09-10") // months 1 and 2

	received := func(seq int) models.SplitSettlement {
		t.Helper()
		due := dueBySeq(t, created.Payer.Dues, seq)
		response := performJSONRequest[struct {
			Settlement models.SplitSettlement `json:"settlement"`
			Plan       cardEMIPlanResponse    `json:"plan"`
		}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", due.ID), f.ownerToken, nil, http.StatusCreated)
		if response.Settlement.Status != models.SplitSettlementConfirmed || response.Settlement.CounterpartyUserID != nil {
			t.Fatalf("month %d: expected a confirmed settlement with nobody to ask, got %#v", seq, response.Settlement)
		}
		if month := dueBySeq(t, response.Plan.Payer.Dues, seq); month.State != emiDuePaid {
			t.Fatalf("month %d after received = %#v", seq, month)
		}
		return response.Settlement
	}
	nothingForRahul := func(when string) {
		t.Helper()
		if types := notificationTypesFor(t, f.rahul.ID); hasNotificationType(types, "split.settlement.recorded") {
			t.Fatalf("%s: the friend was asked to confirm: %#v", when, types)
		}
		if pending := pendingSettlementsFor(t, f.router, f.rahulToken); len(pending) != 0 {
			t.Fatalf("%s: %d decisions waiting on the friend", when, len(pending))
		}
	}

	// Still pending: the request has not been answered.
	received(1)
	nothingForRahul("pending")

	// Declined.
	performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", created.Payer.ID), f.rahulToken, nil, http.StatusOK,
	)
	received(2)
	nothingForRahul("declined")
}

// A friend who accepted agreed to an amount and a date. When the owner changes
// either for a month still to come they are told what it was and what it is,
// once, and whether or not they turned the monthly reminders off.
func TestFriendEMIChangingTheTermsTellsAFriendWhoAccepted(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	payerID := created.Payer.ID
	change := func(body map[string]any) cardEMIPlanResponse {
		t.Helper()
		body["friend_id"] = f.friend.ID
		return performJSONRequest[cardEMIPlanResponse](
			t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, body, http.StatusOK,
		)
	}
	changed := func() []models.Notification {
		t.Helper()
		return emiNotifications(t, f.rahul.ID, emiNotificationChanged)
	}

	// Before they accept, the request screen shows whatever the terms are now.
	change(map[string]any{"monthly_amount": "5200.00"})
	if got := changed(); len(got) != 0 {
		t.Fatalf("a friend who has not accepted was told about a change: %#v", got)
	}
	change(map[string]any{})
	f.accept(t, payerID)
	f.bill(t, "2026-08-10") // month 1 is billed at ₹5,000 and stays that way

	// Saving the same terms again says nothing.
	change(map[string]any{})
	change(map[string]any{"monthly_amount": "5000.00", "pay_by_day": 10})
	if got := changed(); len(got) != 0 {
		t.Fatalf("nothing changed, yet the friend was told: %#v", got)
	}

	// A new amount.
	plan := change(map[string]any{"monthly_amount": "5500.00"})
	if month := dueBySeq(t, plan.Payer.Dues, 1); month.Amount != rupees(5000) {
		t.Fatalf("a billed month was rewritten to %s", month.Amount)
	}
	got := changed()
	if len(got) != 1 {
		t.Fatalf("expected one notice of the new amount, got %d", len(got))
	}
	notice := got[0]
	if !strings.Contains(notice.Body, rupeesForCopy(rupees(5500))) || !strings.Contains(notice.Body, rupeesForCopy(rupees(5000))) ||
		!strings.Contains(notice.Body, "a month") {
		t.Fatalf("the notice should give the old and the new amount, got %q", notice.Body)
	}
	if notice.ActionURL != emiRequestActionURL(payerID) || notice.Amount == nil || *notice.Amount != rupees(5500) ||
		notice.DueDate == nil || *notice.DueDate != "2026-09-10" {
		t.Fatalf("unexpected notice: %#v", notice)
	}
	if notice.Type != "split.emi.changed" {
		t.Fatalf("unexpected type %q", notice.Type)
	}

	// A new date, after they turned the monthly reminders off: still told.
	performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/mute", payerID), f.rahulToken, nil, http.StatusOK,
	)
	change(map[string]any{"monthly_amount": "5500.00", "pay_by_day": 15})
	got = changed()
	if len(got) != 2 {
		t.Fatalf("expected a second notice for the new date, got %d", len(got))
	}
	now := time.Now()
	notice = got[1]
	if !strings.Contains(notice.Body, dateForCopy("2026-09-15", now)) || !strings.Contains(notice.Body, dateForCopy("2026-09-10", now)) ||
		strings.Contains(notice.Body, "a month") {
		t.Fatalf("the notice should give the old and the new date and nothing about the amount, got %q", notice.Body)
	}
	if notice.DueDate == nil || *notice.DueDate != "2026-09-15" {
		t.Fatalf("unexpected notice: %#v", notice)
	}

	// And the same save again is silent again.
	change(map[string]any{"monthly_amount": "5500.00", "pay_by_day": 15})
	if got := changed(); len(got) != 2 {
		t.Fatalf("an unchanged save sent another notice: %d", len(got))
	}
}

// A part payment leaves the month open, so only the request's key can tell a
// retry from a second payment. The retry gets the first settlement back.
func TestFriendEMIPaymentSentAgainWithItsKeyIsRecordedOnce(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")
	first := dueBySeq(t, created.Payer.Dues, 1)
	groupID := created.Payer.GroupID
	settlements := func() int64 {
		t.Helper()
		return countRows(t, &models.SplitSettlement{}, "group_id = ?", groupID)
	}
	type answer struct {
		Settlement models.SplitSettlement `json:"settlement"`
		Plan       *cardEMIPlanResponse   `json:"plan"`
		Request    *emiRequestView        `json:"request"`
	}
	send := func(path, token, key string, wantStatus int, wantReplayed bool) answer {
		t.Helper()
		response := postJSONWithKey(f.router, path, token, key, map[string]any{"amount": "2000.00", "payment_mode": "upi"})
		if response.Code != wantStatus {
			t.Fatalf("POST %s with key %q = %d, body %s", path, key, response.Code, response.Body.String())
		}
		if replayed := response.Header().Get("Idempotency-Replayed") == "true"; replayed != wantReplayed {
			t.Fatalf("POST %s with key %q: Idempotency-Replayed = %v, want %v", path, key, replayed, wantReplayed)
		}
		var decoded answer
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}

	// The owner records ₹2,000 of month 1; the answer is lost; the app retries.
	receivedPath := fmt.Sprintf("/v1/emi-payer-dues/%d/received", first.ID)
	original := send(receivedPath, f.ownerToken, "received-1", http.StatusCreated, false)
	retried := send(receivedPath, f.ownerToken, "received-1", http.StatusOK, true)
	if retried.Settlement.ID != original.Settlement.ID || settlements() != 1 {
		t.Fatalf("the retry wrote a second payment: %d settlements, ids %d and %d",
			settlements(), original.Settlement.ID, retried.Settlement.ID)
	}
	if retried.Plan == nil || dueBySeq(t, retried.Plan.Payer.Dues, 1).PendingAmount != rupees(2000) {
		t.Fatalf("the retry should answer with the plan as it stands, got %#v", retried.Plan)
	}
	if got := len(emiNotificationsOfType(t, f.rahul.ID, "split.settlement.recorded")); got != 1 {
		t.Fatalf("the friend was asked to confirm %d times, want once", got)
	}

	// The friend's side, the same way.
	paidPath := fmt.Sprintf("/v1/emi-payer-dues/%d/paid", first.ID)
	originalPaid := send(paidPath, f.rahulToken, "paid-1", http.StatusCreated, false)
	retriedPaid := send(paidPath, f.rahulToken, "paid-1", http.StatusOK, true)
	if retriedPaid.Settlement.ID != originalPaid.Settlement.ID || settlements() != 2 || retriedPaid.Request == nil {
		t.Fatalf("the friend's retry wrote another payment: %d settlements", settlements())
	}

	// A retry of a payment that closed the month gets the payment back too,
	// not "already paid".
	closing := postJSONWithKey(f.router, receivedPath, f.ownerToken, "received-rest", nil)
	again := postJSONWithKey(f.router, receivedPath, f.ownerToken, "received-rest", nil)
	if closing.Code != http.StatusCreated || again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("closing the month = %d, its retry = %d %s", closing.Code, again.Code, again.Body.String())
	}
	// Without a key, another tap on a covered month is still refused.
	performJSONRequest[map[string]any](t, f.router, http.MethodPost, receivedPath, f.ownerToken, nil, http.StatusConflict)
	// A key belongs to the person who sent it: the friend's key in the
	// owner's hands is not a replay of the friend's payment.
	if other := postJSONWithKey(f.router, receivedPath, f.ownerToken, "paid-1", nil); other.Code != http.StatusConflict {
		t.Fatalf("one person's key replayed another person's payment: %d %s", other.Code, other.Body.String())
	}
	if got := settlements(); got != 3 {
		t.Fatalf("%d settlements, want the three payments made", got)
	}

	// Too long a key is a bad request, not a silent truncation.
	if long := postJSONWithKey(f.router, receivedPath, f.ownerToken, strings.Repeat("k", 129), nil); long.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a 129-character key = %d", long.Code)
	}
}

func emiNotificationsOfType(t *testing.T, userID uint, notificationType string) []models.Notification {
	t.Helper()
	var notifications []models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", userID, notificationType).
		Find(&notifications).Error; err != nil {
		t.Fatal(err)
	}
	return notifications
}

// Deleting the plan deletes the payer row, so the friend's notice cannot link
// to their EMI screen. Somebody who accepted is sent to the group, which keeps
// what was paid; somebody who never answered is not in it.
func TestFriendEMIDeletedPlanNoticeLinksSomewhereThatStillExists(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		t.Run(fmt.Sprintf("accepted=%v", accepted), func(t *testing.T) {
			f := newEMIPayerFixture(t)
			created := f.addPayer(t, nil)
			want := "/notifications"
			if accepted {
				f.accept(t, created.Payer.ID)
				want = fmt.Sprintf("/split/groups/%d", created.Payer.GroupID)
			}
			performJSONRequest[map[string]any](
				t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d", f.plan.ID), f.ownerToken, nil, http.StatusOK,
			)
			got := emiNotifications(t, f.rahul.ID, emiNotificationStopped)
			if len(got) != 1 || got[0].ActionURL != want {
				t.Fatalf("the notice should link to %s, got %#v", want, got)
			}
			if !accepted {
				return
			}
			// The link opens: the friend can still read the group.
			groups := performJSONRequest[[]models.SplitGroup](
				t, f.router, http.MethodGet, "/v1/split/groups", f.rahulToken, nil, http.StatusOK,
			)
			found := false
			for _, group := range groups {
				found = found || group.ID == created.Payer.GroupID
			}
			if !found {
				t.Fatalf("the friend cannot see group %d the notice links to", created.Payer.GroupID)
			}
		})
	}
}

// Billing an instalment now also writes a friend's due and a split bill. When
// that cannot be written for one person, their month is left whole for the
// next tick and everybody after them is still billed.
func TestCardStatementSweepCarriesOnPastAFailingUser(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.addPayer(t, nil)

	// Somebody else with a card and an EMI of their own, after the owner in
	// the sweep's order.
	other, _ := createPaidBillingTestUserSession(t)
	if other.ID < f.owner.ID {
		t.Fatalf("fixture: the healthy user must come after the failing one")
	}
	otherCard := createTestCard(t, other.ID)
	otherPlan := createNoCostEMIPlan(t, other.ID, otherCard, "2026-08-10")

	// The owner's friend's bill cannot be written.
	const callback = "test:fail_friend_emi_bill"
	if err := database.DB.Callback().Create().Before("gorm:create").Register(callback, func(db *gorm.DB) {
		if bill, ok := db.Statement.Dest.(*models.SplitBill); ok && bill.UserID == f.owner.ID {
			_ = db.AddError(errors.New("split bill refused"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.DB.Callback().Create().Remove(callback) })

	err := syncAllCardStatements(emiTestTime("2026-08-10", 10))
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("user %d", f.owner.ID)) {
		t.Fatalf("the sweep should still report the failure and whose it was, got %v", err)
	}

	billed := func(planID uint) int64 {
		t.Helper()
		return countRows(t, &models.CardEMIInstallment{}, "plan_id = ? AND status = ?", planID, emiInstallmentBilled)
	}
	if got := billed(otherPlan.ID); got != 1 {
		t.Fatalf("the user after the failing one had %d instalments billed, want 1", got)
	}
	// The failing month is left whole: not billed, no entry, no bill.
	if got := billed(f.plan.ID); got != 0 {
		t.Fatalf("the failing user's instalment was marked billed (%d)", got)
	}
	if got := countRows(t, &models.Entry{}, "user_id = ? AND account_id = ?", f.owner.ID, f.card.ID); got != 0 {
		t.Fatalf("the failing month left %d card entries behind", got)
	}

	// Once whatever was wrong is fixed, the next tick bills it.
	_ = database.DB.Callback().Create().Remove(callback)
	if err := syncAllCardStatements(emiTestTime("2026-08-10", 10)); err != nil {
		t.Fatalf("the next sweep: %v", err)
	}
	if got := billed(f.plan.ID); got != 1 {
		t.Fatalf("the month was not billed on the next tick (%d)", got)
	}
	if got := billed(otherPlan.ID); got != 1 {
		t.Fatalf("the healthy user's month was billed twice (%d)", got)
	}
}
