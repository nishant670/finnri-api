package http

// A form opened before autopay (or Mark paid) moved a recurring item must not
// put the old schedule back when it is saved. The app sends the due date and
// status it read; the save is refused with 409 when they no longer match.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

type staleEditFixture struct {
	router  *gin.Engine
	token   string
	user    models.User
	account models.Account
}

func newStaleEditFixture(t *testing.T) staleEditFixture {
	t.Helper()
	useAutopayDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	return staleEditFixture{router: router, token: token, user: user, account: account}
}

// loanForm is what the app's edit form sends for autopayLoan, as it read it.
func (f staleEditFixture) loanForm(nextDue, status string, paid int, extra map[string]any) map[string]any {
	body := map[string]any{
		"name": "Bike loan", "amount": 1938, "billing_interval": "monthly", "kind": "loan",
		"next_due_date": nextDue, "status": status, "autopay": true, "payment_mode": "Bank Account",
		"account_id": f.account.ID, "total_instalments": 3, "instalments_paid": paid,
	}
	for key, value := range extra {
		body[key] = value
	}
	return body
}

func paidOffNotifications(t *testing.T, userID uint) int64 {
	t.Helper()
	var count int64
	if err := database.DB.Model(&models.Notification{}).
		Where("user_id = ? AND type = ?", userID, recurringCompletedType).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// The bug: the form is opened, autopay pays the last EMI and closes the loan,
// then the form is saved. Without the check the loan came back active at the
// old date with the old count, and the next run wrote one more EMI and sent a
// second "paid off".
func TestStaleEditAfterAutopayClosedTheLoanIsRefused(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 2)
	// The form reads: due 2 Sep, active, 2 of 3 paid. Then autopay runs.
	if _, err := syncSubscriptionAutomation(f.user.ID, mustDate(t, "2026-09-05")); err != nil {
		t.Fatal(err)
	}
	expectSchedule(t, loan.ID, 3, "2026-10-02", "cancelled", "2026-09-02")

	got := performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-09-02", "active", 2, map[string]any{
			"name": "Scooter loan", "expected_next_due_date": "2026-09-02", "expected_status": "active",
		}), http.StatusConflict)
	if got["error"] != "subscription_changed" {
		t.Fatalf("error %v", got["error"])
	}
	current, _ := got["subscription"].(map[string]any)
	if current["status"] != "cancelled" || current["next_due_date"] != "2026-10-02" || current["instalments_paid"] != float64(3) {
		t.Fatalf("409 body should carry the item as it stands, got %v", current)
	}
	expectSchedule(t, loan.ID, 3, "2026-10-02", "cancelled", "2026-09-02")
	if name := storedSubscription(t, loan.ID).Name; name != "Bike loan" {
		t.Fatalf("nothing should be saved, name is %q", name)
	}

	// The next runs find nothing to do: no extra EMI, one "paid off".
	if created, err := syncSubscriptionAutomation(f.user.ID, mustDate(t, "2026-10-05")); err != nil || len(created) != 0 {
		t.Fatalf("created %d, err %v", len(created), err)
	}
	expectSchedule(t, loan.ID, 3, "2026-10-02", "cancelled", "2026-09-02")
	if done := paidOffNotifications(t, f.user.ID); done != 1 {
		t.Fatalf("%d 'paid off' notifications, want 1", done)
	}
}

// Autopay closing an item that was already fully paid moves only its status.
func TestStaleEditAfterAStatusOnlyCloseIsRefused(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 3)
	if _, err := syncSubscriptionAutomation(f.user.ID, mustDate(t, "2026-09-05")); err != nil {
		t.Fatal(err)
	}
	expectSchedule(t, loan.ID, 3, "2026-09-02", "cancelled")
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-09-02", "active", 3, map[string]any{
			"expected_next_due_date": "2026-09-02", "expected_status": "active",
		}), http.StatusConflict)
	expectSchedule(t, loan.ID, 3, "2026-09-02", "cancelled")
}

// Mark paid on another phone moves the date on just like autopay.
func TestStaleEditAfterMarkPaidIsRefused(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 1)
	performJSONRequest[map[string]any](t, f.router, http.MethodPost, fmt.Sprintf("/v1/subscriptions/%d/mark-paid", loan.ID), f.token,
		map[string]any{"paid_date": "2026-09-02", "log_transaction": true}, http.StatusOK)
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-09-02", "active", 1, map[string]any{"expected_next_due_date": "2026-09-02"}), http.StatusConflict)
	expectSchedule(t, loan.ID, 2, "2026-10-02", "active", "2026-09-02")
}

func TestEditWithAnUpToDateFormSaves(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 1)
	// The person moves the date and pauses it: the expected values are what
	// the form read, not what it now sends.
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-09-10", "paused", 1, map[string]any{
			"expected_next_due_date": "2026-09-02", "expected_status": "active",
		}), http.StatusOK)
	expectSchedule(t, loan.ID, 1, "2026-09-10", "paused")
}

// An app from before the check sends neither field and is never refused.
func TestEditFromAnOlderAppIsNotChecked(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 1)
	if _, err := syncSubscriptionAutomation(f.user.ID, mustDate(t, "2026-09-05")); err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-10-02", "active", 2, map[string]any{"name": "Scooter loan"}), http.StatusOK)
	if name := storedSubscription(t, loan.ID).Name; name != "Scooter loan" {
		t.Fatalf("name %q", name)
	}
}

func TestEditRefusesMalformedExpectedValues(t *testing.T) {
	f := newStaleEditFixture(t)
	loan := autopayLoan(t, f.user.ID, 3, 1)
	got := performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), f.token,
		f.loanForm("2026-09-02", "active", 1, map[string]any{"expected_status": "closed", "expected_next_due_date": ""}), http.StatusUnprocessableEntity)
	if fields, _ := got["fields"].(map[string]any); fields["expected_status"] == nil || fields["expected_next_due_date"] == nil {
		t.Fatalf("fields %v", got["fields"])
	}
}

// The goal check used the copy read before the lock. An edit that leaves the
// kind out could link a goal to an item that had stopped being an investment
// in between.
func TestEditGoalCheckReadsTheLockedItem(t *testing.T) {
	f := newStaleEditFixture(t)
	goal := models.Goal{UserID: f.user.ID, Name: "Bike", TargetAmount: testMoney("90000")}
	if err := database.DB.Create(&goal).Error; err != nil {
		t.Fatal(err)
	}
	sip := models.Subscription{
		UserID: f.user.ID, Name: "Index SIP", Amount: testMoney("2000"), Currency: "INR", Kind: recurringKindInvestment,
		BillingInterval: "monthly", NextDueDate: "2026-09-02", Status: "active", ReminderDays: 3,
		PaymentMode: "Bank Account", TransactionTag: "Investment", PurposeType: "investment",
	}
	if err := database.DB.Create(&sip).Error; err != nil {
		t.Fatal(err)
	}
	afterFirstSubscriptionRead(t, func() {
		if err := database.DB.Model(&models.Subscription{}).Where("id = ?", sip.ID).Update("kind", recurringKindBill).Error; err != nil {
			t.Error(err)
		}
	})
	got := performJSONRequest[map[string]any](t, f.router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", sip.ID), f.token, map[string]any{
		"name": "Index SIP", "amount": 2000, "billing_interval": "monthly", "next_due_date": "2026-09-02",
		"status": "active", "payment_mode": "Bank Account", "goal_id": goal.ID,
	}, http.StatusUnprocessableEntity)
	if fields, _ := got["fields"].(map[string]any); fields["goal_id"] == nil {
		t.Fatalf("fields %v", got["fields"])
	}
	if stored := storedSubscription(t, sip.ID); stored.GoalID != nil {
		t.Fatalf("goal %d linked to a bill", *stored.GoalID)
	}
}
