package http

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Closing the card plan early (D6): what a friend still paying it back owes.

func (f emiPayerFixture) foreclose(t *testing.T, friendDues, day string) *models.EMIPayerDue {
	t.Helper()
	plan := f.plan
	now := emiTestTime(day, 11)
	payer, rest, err := forecloseEMIPlan(&plan, friendDues, now)
	if err != nil {
		t.Fatalf("foreclose: %v", err)
	}
	if payer != nil && rest != nil {
		notifyEMIPayerAskedForRest(database.DB, *payer, plan, *rest, now)
	}
	return rest
}

func (f emiPayerFixture) sweep(t *testing.T, day string, hour int) {
	t.Helper()
	if _, err := syncEMIPayerReminders(emiTestTime(day, hour)); err != nil {
		t.Fatalf("sweep on %s: %v", day, err)
	}
}

func TestForecloseKeepLeavesTheFriendsScheduleAsItWas(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, map[string]any{"pay_by_day": 15})
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")
	before := f.ownerPlan(t).Payer
	told := len(emiNotifications(t, f.rahul.ID, "split.emi."))

	f.foreclose(t, emiForecloseKeepSchedule, "2026-08-20")

	after := f.ownerPlan(t)
	if after.Status != emiPlanForeclosed || len(after.Installments) != 1 {
		t.Fatalf("the card side: status %s, %d instalments", after.Status, len(after.Installments))
	}
	if len(after.Payer.Dues) != 12 || after.Payer.TotalAmount != before.TotalAmount || after.Payer.OwedAmount != rupees(5000) {
		t.Fatalf("the friend's side changed: %#v", after.Payer)
	}
	for index, due := range after.Payer.Dues {
		if was := before.Dues[index]; due.PayBy != was.PayBy || due.Amount != was.Amount || due.Label != was.Label || due.ID != was.ID {
			t.Fatalf("month %d changed: %#v, was %#v", due.Seq, due, was)
		}
	}
	// Nothing changed for him, and that the card was paid off is not his to know.
	if got := len(emiNotifications(t, f.rahul.ID, "split.emi.")); got != told {
		t.Fatalf("the friend was sent %d messages about it", got-told)
	}

	// The next month is owed on the day its instalment would have billed, even
	// in quiet hours, and only once.
	f.sweep(t, "2026-09-09", 12)
	if got := f.ownerPlan(t).Payer.OwedAmount; got != rupees(5000) {
		t.Fatalf("owed the day before: %s", got)
	}
	f.sweep(t, "2026-09-10", 1)
	f.sweep(t, "2026-09-10", 2)
	payer := f.ownerPlan(t).Payer
	if payer.OwedAmount != rupees(10000) || !dueBySeq(t, payer.Dues, 2).Billed || dueBySeq(t, payer.Dues, 3).Billed {
		t.Fatalf("after the second month's day: %#v", payer)
	}
	var bills []models.SplitBill
	database.DB.Where("group_id = ?", payer.GroupID).Order("date").Find(&bills)
	if len(bills) != 2 || dateOnly(bills[1].Date) != "2026-09-10" || bills[1].Notes != "EMI 2 of 12" {
		t.Fatalf("bills = %#v", bills)
	}
	// The card was not charged for it, so no new card entry.
	if got := countRows(t, &models.Entry{}, "user_id = ?", f.owner.ID); got != 1 {
		t.Fatalf("%d card entries, want the one the card billed", got)
	}

	// He is reminded as before.
	f.sweep(t, "2026-09-15", 10)
	if got := emiNotificationsOfType(t, f.rahul.ID, emiNotificationDue); len(got) != 1 || !strings.Contains(got[0].Title, "EMI 2 of 12") {
		t.Fatalf("due reminders = %#v", got)
	}
}

func TestForecloseKeepFollowsNewTermsAndHoldsThePayer(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.foreclose(t, emiForecloseKeepSchedule, "2026-08-01")

	url := fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID)
	changed := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, url, f.ownerToken,
		map[string]any{"friend_id": f.friend.ID, "monthly_amount": 4000, "pay_by_day": 20}, http.StatusOK)
	due := dueBySeq(t, changed.Payer.Dues, 1)
	if len(changed.Payer.Dues) != 12 || due.Amount != rupees(4000) || due.PayBy != "2026-08-20" {
		t.Fatalf("after new terms: %#v", changed.Payer.Dues)
	}

	// The kept months exist nowhere else, so another friend cannot quietly
	// take the plan over and lose them.
	other := performJSONRequest[models.SplitFriend](t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken,
		map[string]any{"name": "Asha"}, http.StatusCreated)
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, url, f.ownerToken,
		map[string]any{"friend_id": other.ID}, http.StatusConflict)

	// Deleting the plan clears them.
	performJSONRequest[map[string]any](t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d", f.plan.ID), f.ownerToken, nil, http.StatusOK)
	if got := countRows(t, &models.EMIPayerDue{}, "1 = 1"); got != 0 {
		t.Fatalf("%d dues left after deleting the plan", got)
	}
}

func TestForecloseAskForRestIsOneAmountAndOneSetOfReminders(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")
	// A reminder about a month that is about to be folded in.
	f.sweep(t, "2026-09-07", 10)

	f.foreclose(t, emiForecloseAskForRest, "2026-09-08")

	plan := f.ownerPlan(t)
	if len(plan.Payer.Dues) != 2 || plan.Payer.OwedAmount != rupees(60000) || plan.Payer.TotalAmount != rupees(60000) {
		t.Fatalf("after asking for the rest: %#v", plan.Payer)
	}
	rest := dueBySeq(t, plan.Payer.Dues, 2)
	if rest.Label != "EMI 2 to 12 of 12" || rest.LastSeq != 12 || rest.Amount != rupees(55000) || !rest.Billed || rest.PayBy != "2026-09-15" {
		t.Fatalf("the rest = %#v", rest)
	}
	told := emiNotificationsOfType(t, f.rahul.ID, emiNotificationChanged)
	if len(told) != 1 || told[0].DueDate == nil || *told[0].DueDate != "2026-09-15" ||
		!strings.Contains(told[0].Body, "EMI 2 to 12 of 12") || !strings.Contains(told[0].Body, "55,000") ||
		strings.Contains(strings.ToLower(told[0].Title+told[0].Body), "card") {
		t.Fatalf("what the friend was told: %#v", told)
	}
	for _, old := range emiNotificationsOfType(t, f.rahul.ID, emiNotificationDueSoon) {
		if old.ResolvedAt == nil {
			t.Fatalf("still asking about a month that is gone: %#v", old)
		}
	}

	// One amount, so one reminder on its day.
	for _, day := range []string{"2026-09-15", "2026-10-10", "2026-11-10"} {
		f.sweep(t, day, 10)
	}
	if got := emiNotificationsOfType(t, f.rahul.ID, emiNotificationDue); len(got) != 1 {
		t.Fatalf("%d due reminders, want one", len(got))
	}
	if got := countRows(t, &models.SplitBill{}, "group_id = ?", plan.Payer.GroupID); got != 2 {
		t.Fatalf("%d bills, want the billed month and the rest", got)
	}

	// Paying it all closes both.
	performJSONRequest[map[string]any](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", rest.ID),
		f.ownerToken, map[string]any{"amount": 60000}, http.StatusCreated)
	if got := f.ownerPlan(t).Payer; got.OwedAmount != 0 || dueBySeq(t, got.Dues, 2).State != emiDuePaid {
		t.Fatalf("after paying: %#v", got)
	}
}

// A single month left is still "EMI 12 of 12", not a range.
func TestForecloseAskForRestWithOneMonthLeft(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.addPayer(t, nil)
	f.bill(t, "2027-06-10")
	rest := f.foreclose(t, emiForecloseAskForRest, "2027-06-20")
	if rest == nil || rest.LastSeq != nil || emiDueLabelFor(*rest, 12) != "EMI 12 of 12" {
		t.Fatalf("rest = %#v", rest)
	}
}

func TestForecloseHandlerReadsTheChoice(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	url := fmt.Sprintf("/v1/emi-plans/%d/foreclose", f.plan.ID)

	performJSONRequest[map[string]any](t, f.router, http.MethodPost, url, f.ownerToken,
		map[string]any{"friend_dues": "forget_it"}, http.StatusUnprocessableEntity)
	kept := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost, url, f.ownerToken,
		map[string]any{"friend_dues": "keep"}, http.StatusOK)
	if len(kept.Payer.Dues) != 12 {
		t.Fatalf("%d months kept, want 12", len(kept.Payer.Dues))
	}
	// Closed is closed: the other choice cannot follow it.
	performJSONRequest[map[string]any](t, f.router, http.MethodPost, url, f.ownerToken,
		map[string]any{"friend_dues": "ask_now"}, http.StatusConflict)
}

// --- the friend's list once it is over --------------------------------------

type emiRequestList struct {
	Requests []emiRequestView `json:"requests"`
}

func (f emiPayerFixture) rahulsList(t *testing.T, query string) []emiRequestView {
	t.Helper()
	return performJSONRequest[emiRequestList](t, f.router, http.MethodGet, "/v1/split/emi-requests"+query, f.rahulToken, nil, http.StatusOK).Requests
}

func TestAnEndedEMIStaysOnTheFriendsListWhileMoneyIsOwed(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")
	performJSONRequest[map[string]any](t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK)

	if got := f.rahulsList(t, ""); len(got) != 0 {
		t.Fatalf("older apps are shown an EMI they cannot pay: %#v", got)
	}
	listed := f.rahulsList(t, "?include=owed")
	if len(listed) != 1 || listed[0].Status != models.EMIPayerEnded || listed[0].OwedAmount != rupees(5000) {
		t.Fatalf("list = %#v", listed)
	}

	// He can still say he paid it, and it is the owner who confirms.
	paid := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", listed[0].Dues[0].ID), f.rahulToken, nil, http.StatusCreated)
	if paid.Settlement.Status != models.SplitSettlementPending || paid.Settlement.CounterpartyUserID == nil ||
		*paid.Settlement.CounterpartyUserID != f.owner.ID {
		t.Fatalf("the friend's own word closed the month: %#v", paid.Settlement)
	}
	if got := f.rahulsList(t, "?include=owed"); len(got) != 1 {
		t.Fatalf("gone while the payment waits for an answer: %#v", got)
	}
	if err := database.DB.Model(&models.SplitSettlement{}).Where("id = ?", paid.Settlement.ID).
		Update("status", models.SplitSettlementConfirmed).Error; err != nil {
		t.Fatal(err)
	}
	if got := f.rahulsList(t, "?include=owed"); len(got) != 0 {
		t.Fatalf("still listed once settled: %#v", got)
	}
}

func TestAStoppedEMIIsListedButNotPayable(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")
	stopEMIPayerForLeavingMember(database.DB, created.Payer.GroupID, f.rahul.ID)

	listed := f.rahulsList(t, "?include=owed")
	if len(listed) != 1 || listed[0].Status != models.EMIPayerStopped {
		t.Fatalf("list = %#v", listed)
	}
	performJSONRequest[map[string]any](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", listed[0].Dues[0].ID), f.rahulToken, nil, http.StatusConflict)
}

// An EMI he never agreed to is never shown as money he owes.
func TestAnEMINeverAcceptedIsNotListedAsOwed(t *testing.T) {
	for _, answer := range []string{"none", "declined"} {
		t.Run(answer, func(t *testing.T) {
			f := newEMIPayerFixture(t)
			created := f.addPayer(t, nil)
			f.bill(t, "2026-08-10")
			if answer == "declined" {
				performJSONRequest[map[string]any](t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", created.Payer.ID), f.rahulToken, nil, http.StatusOK)
				if got := f.rahulsList(t, "?include=owed"); len(got) != 0 {
					t.Fatalf("declined, still listed: %#v", got)
				}
			}
			performJSONRequest[map[string]any](t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK)
			if got := f.rahulsList(t, "?include=owed"); len(got) != 0 {
				t.Fatalf("removed, still listed: %#v", got)
			}
		})
	}
}

func TestPlansWithPayerAreOneListAcrossCards(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.addPayer(t, nil)
	second := createTestCard(t, f.owner.ID)
	plain := createNoCostEMIPlan(t, f.owner.ID, second, "2026-08-10")
	shared := createNoCostEMIPlan(t, f.owner.ID, second, "2026-09-10")
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", shared.ID), f.ownerToken,
		map[string]any{"friend_id": f.friend.ID}, http.StatusCreated)

	plans := performJSONRequest[[]cardEMIPlanResponse](t, f.router, http.MethodGet, "/v1/emi-plans/with-payer", f.ownerToken, nil, http.StatusOK)
	if len(plans) != 2 {
		t.Fatalf("%d plans, want 2", len(plans))
	}
	for _, plan := range plans {
		if plan.ID == plain.ID || plan.Payer == nil || len(plan.Payer.Dues) != 12 || len(plan.Installments) != 12 {
			t.Fatalf("plan = %#v", plan)
		}
	}
	if got := performJSONRequest[[]cardEMIPlanResponse](t, f.router, http.MethodGet, "/v1/emi-plans/with-payer", f.rahulToken, nil, http.StatusOK); len(got) != 0 {
		t.Fatalf("somebody else's plans: %#v", got)
	}
}

// A push says which notification it is, so a tap marks that one seen.
func TestEMIPushCarriesItsNotificationID(t *testing.T) {
	f := newEMIPayerFixture(t)
	var mu sync.Mutex
	var sent []map[string]any
	expo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var many []struct {
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(body, &many) != nil {
			many = append(many, struct {
				Data map[string]any `json:"data"`
			}{})
			_ = json.Unmarshal(body, &many[0])
		}
		mu.Lock()
		for _, message := range many {
			sent = append(sent, message.Data)
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer expo.Close()
	if err := WaitForPushes(t.Context()); err != nil {
		t.Fatal(err)
	}
	previous := expoPushURL
	expoPushURL = expo.URL
	defer func() { expoPushURL = previous }()

	f.giveRahulAPhone(t)
	f.addPayer(t, nil)
	if err := WaitForPushes(t.Context()); err != nil {
		t.Fatal(err)
	}
	request := emiNotificationsOfType(t, f.rahul.ID, emiNotificationRequest)
	mu.Lock()
	defer mu.Unlock()
	if len(request) != 1 || len(sent) != 1 || sent[0]["notification_id"] != float64(request[0].ID) {
		t.Fatalf("sent %#v for %#v", sent, request)
	}
}

// On real PostgreSQL (TEST_POSTGRES_DSN): the 0106 columns apply, and the
// races that SQLite cannot have come out right.
func TestPostgresForecloseWithAFriendPaying(t *testing.T) {
	for _, choice := range []string{emiForecloseKeepSchedule, emiForecloseAskForRest} {
		t.Run(choice, func(t *testing.T) {
			f := newEMIPayerFixtureOn(t, usePostgresEntryKeyDB)
			created := f.addPayer(t, nil)
			f.accept(t, created.Payer.ID)

			// Closing twice and billing the first month, all at once.
			var wg sync.WaitGroup
			closed := make(chan error, 3)
			for range 3 {
				wg.Go(func() {
					plan := f.plan
					_, _, err := forecloseEMIPlan(&plan, choice, emiTestTime("2026-08-10", 11))
					closed <- err
				})
			}
			wg.Go(func() { _, _ = syncCardEMIInstallments(f.owner.ID, emiTestTime("2026-08-10", 11)) })
			wg.Wait()
			close(closed)
			won := 0
			for err := range closed {
				if err == nil {
					won++
				} else if err != errEMIPlanNotActive {
					t.Fatal(err)
				}
			}
			if won != 1 {
				t.Fatalf("%d closes won, want 1", won)
			}

			for range 5 {
				wg.Go(func() { _, _ = syncEMIPayerReminders(emiTestTime("2026-09-10", 11)) })
			}
			wg.Wait()
			payer := f.ownerPlan(t).Payer
			if payer.TotalAmount != rupees(60000) {
				t.Fatalf("a month was lost or doubled: %#v", payer)
			}
			wantOwed, billed := rupees(10000), int64(2)
			if choice == emiForecloseAskForRest {
				wantOwed = rupees(60000)
				billed = int64(len(payer.Dues))
			}
			if payer.OwedAmount != wantOwed {
				t.Fatalf("owed %s, want %s", payer.OwedAmount, wantOwed)
			}
			if got := countRows(t, &models.SplitBill{}, "group_id = ?", payer.GroupID); got != billed {
				t.Fatalf("%d bills, want %d", got, billed)
			}
		})
	}
}
