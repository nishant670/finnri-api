package http

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"finnri/internal/database"
	"finnri/internal/models"
)

// What SQLite cannot show: its test handle has one connection, so nothing
// overlaps and no row is ever locked. Run with TEST_POSTGRES_DSN, as in
// entry_key_postgres_test.go.

// The minute job and the app's own sync, at once, over a loan with ten missed
// months. Both used to count from the row they had read at the start.
func TestPostgresAutopayOverlappingSyncsCountEachEMIOnce(t *testing.T) {
	usePostgresEntryKeyDB(t)
	user, _ := createBillingTestUserSession(t)
	for round := range 10 {
		loan := autopayLoan(t, user.ID, 12, 1)
		var created sync.Map
		var wg sync.WaitGroup
		for runner := range 4 {
			wg.Go(func() {
				occurrences, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2027-06-05"))
				if err != nil {
					t.Errorf("round %d runner %d: %v", round, runner, err)
				}
				for _, occurrence := range occurrences {
					if _, twice := created.LoadOrStore(occurrence.DueDate, runner); twice {
						t.Errorf("round %d: %s was added by two runs", round, occurrence.DueDate)
					}
				}
			})
		}
		wg.Wait()
		stored := storedSubscription(t, loan.ID)
		var payments int64
		database.DB.Model(&models.SubscriptionOccurrence{}).Where("subscription_id = ?", loan.ID).Count(&payments)
		if payments != 10 || stored.InstalmentsPaid != 11 || stored.NextDueDate != "2027-07-02" || stored.Status != "active" {
			t.Errorf("round %d: %d payments, paid=%d next=%s status=%s; want 10, 11, 2027-07-02, active",
				round, payments, stored.InstalmentsPaid, stored.NextDueDate, stored.Status)
		}
	}
	var entries int64
	database.DB.Model(&models.Entry{}).Where("user_id = ?", user.ID).Count(&entries)
	if entries != 100 {
		t.Errorf("%d entries, want 100", entries)
	}
}

// A person cancelling holds the row; autopay waits for them and then sees it.
func TestPostgresAutopayWaitsForAChangeInProgress(t *testing.T) {
	usePostgresEntryKeyDB(t)
	user, _ := createBillingTestUserSession(t)
	loan := autopayLoan(t, user.ID, 12, 1)

	person := database.DB.Begin()
	defer person.Rollback()
	if err := person.Model(&models.Subscription{}).Where("id = ?", loan.ID).Update("status", "cancelled").Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("autopay did not wait for the cancellation: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := person.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	expectSchedule(t, loan.ID, 1, "2026-09-02", "cancelled")
}

// Editing saves the whole row, so it waits for an autopay payment in progress
// and keeps the instalment that payment counted.
func TestPostgresEditWaitsForAutopayInProgress(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	loan := autopayLoan(t, user.ID, 12, 1)
	autopay := database.DB.Begin()
	defer autopay.Rollback()
	if _, err := lockSubscription(autopay, user.ID, loan.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		body := fmt.Sprintf(`{"name":"Scooter loan","amount":1938,"billing_interval":"monthly","kind":"loan","account_id":%d,
			"next_due_date":"2026-10-02","status":"active","autopay":true,"payment_mode":"Bank Account"}`, account.ID)
		done <- performRawRequest(t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, strings.NewReader(body)).Code
	}()
	select {
	case code := <-done:
		t.Fatalf("the edit did not wait: %d", code)
	case <-time.After(300 * time.Millisecond):
	}
	if err := autopay.Model(&models.Subscription{}).Where("id = ?", loan.ID).
		Updates(map[string]any{"instalments_paid": 2, "next_due_date": "2026-10-02"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := autopay.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("edit answered %d", code)
	}
	if stored := storedSubscription(t, loan.ID); stored.InstalmentsPaid != 2 || stored.Name != "Scooter loan" {
		t.Fatalf("paid=%d name=%q, want 2 and the new name", stored.InstalmentsPaid, stored.Name)
	}
}

// The commit itself can fail. No push may have left by then.
func TestPostgresAutopayFailedCommitSendsNoPush(t *testing.T) {
	usePostgresEntryKeyDB(t)
	user, _ := createBillingTestUserSession(t)
	registerTestPushDevice(t, user.ID)
	received := expoStub(t)
	loan := autopayLoan(t, user.ID, 12, 1)
	for _, statement := range []string{
		`CREATE FUNCTION refuse_commit() RETURNS trigger AS $$ BEGIN PERFORM pg_sleep(0.3); RAISE EXCEPTION 'refused at commit'; END $$ LANGUAGE plpgsql`,
		`CREATE CONSTRAINT TRIGGER refuse_commit AFTER UPDATE ON subscriptions
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse_commit()`,
	} {
		if err := database.DB.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err == nil {
		t.Fatal("the refused commit should be reported")
	}
	expectSchedule(t, loan.ID, 1, "2026-09-02", "active")
	select {
	case <-received:
		t.Fatal("a push went out for a payment that was rolled back")
	case <-time.After(300 * time.Millisecond):
	}
	if err := database.DB.Exec("DROP TRIGGER refuse_commit ON subscriptions").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err != nil {
		t.Fatal(err)
	}
	expectSchedule(t, loan.ID, 2, "2026-10-02", "active", "2026-09-02")
	awaitPush(t, received)
}

// A form opened before autopay closed the loan is saved while that payment
// is in progress. The edit waits for the lock, then sees the loan has moved
// on and saves nothing (409), so the loan is not reopened for one more EMI.
func TestPostgresStaleEditWaitsThenRefusesWhenAutopayClosedTheLoan(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	loan := autopayLoan(t, user.ID, 3, 2)
	autopay := database.DB.Begin()
	defer autopay.Rollback()
	if _, err := lockSubscription(autopay, user.ID, loan.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		body := fmt.Sprintf(`{"name":"Scooter loan","amount":1938,"billing_interval":"monthly","kind":"loan","account_id":%d,
			"next_due_date":"2026-09-02","status":"active","autopay":true,"payment_mode":"Bank Account",
			"total_instalments":3,"instalments_paid":2,
			"expected_next_due_date":"2026-09-02","expected_status":"active"}`, account.ID)
		done <- performRawRequest(t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, strings.NewReader(body)).Code
	}()
	select {
	case code := <-done:
		t.Fatalf("the edit did not wait: %d", code)
	case <-time.After(300 * time.Millisecond):
	}
	if err := autopay.Model(&models.Subscription{}).Where("id = ?", loan.ID).
		Updates(map[string]any{"instalments_paid": 3, "next_due_date": "2026-10-02", "status": "cancelled"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := autopay.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusConflict {
		t.Fatalf("edit answered %d, want 409", code)
	}
	expectSchedule(t, loan.ID, 3, "2026-10-02", "cancelled")
	if name := storedSubscription(t, loan.ID).Name; name != "Bike loan" {
		t.Fatalf("nothing should be saved, name is %q", name)
	}
}

// Real autopay runs and stale saves at once, over and over. Whichever wins
// the lock, the loan ends paid off once: three EMIs, one entry for the last
// one, one "paid off".
func TestPostgresStaleEditRacingAutopayNeverAddsAnEMI(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	for round := range 10 {
		loan := autopayLoan(t, user.ID, 3, 2)
		body := fmt.Sprintf(`{"name":"Bike loan","amount":1938,"billing_interval":"monthly","kind":"loan","account_id":%d,
			"next_due_date":"2026-09-02","status":"active","autopay":true,"payment_mode":"Bank Account",
			"total_instalments":3,"instalments_paid":2,
			"expected_next_due_date":"2026-09-02","expected_status":"active"}`, account.ID)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-05")); err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		})
		wg.Go(func() {
			code := performRawRequest(t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, strings.NewReader(body)).Code
			if code != http.StatusOK && code != http.StatusConflict {
				t.Errorf("round %d: edit answered %d", round, code)
			}
		})
		wg.Wait()
		// A later run must find nothing left to pay.
		if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-10-05")); err != nil {
			t.Fatal(err)
		}
		stored := storedSubscription(t, loan.ID)
		var payments int64
		database.DB.Model(&models.SubscriptionOccurrence{}).Where("subscription_id = ?", loan.ID).Count(&payments)
		if payments != 1 || stored.InstalmentsPaid != 3 || stored.Status != "cancelled" {
			t.Errorf("round %d: %d payments, paid=%d status=%s; want 1, 3, cancelled", round, payments, stored.InstalmentsPaid, stored.Status)
		}
	}
	var done int64
	database.DB.Model(&models.Notification{}).Where("user_id = ? AND type = ?", user.ID, recurringCompletedType).Count(&done)
	if done != 10 {
		t.Errorf("%d 'paid off' notifications over 10 loans, want 10", done)
	}
}

// The column is a real date on Postgres and comes back as a timestamp; the
// check must compare calendar days, or every up-to-date edit would be refused.
func TestPostgresUpToDateEditWithExpectedValuesSaves(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	loan := autopayLoan(t, user.ID, 3, 1)
	body := fmt.Sprintf(`{"name":"Scooter loan","amount":1938,"billing_interval":"monthly","kind":"loan","account_id":%d,
		"next_due_date":"2026-09-10","status":"paused","autopay":true,"payment_mode":"Bank Account",
		"expected_next_due_date":"2026-09-02","expected_status":"active"}`, account.ID)
	if code := performRawRequest(t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, strings.NewReader(body)).Code; code != http.StatusOK {
		t.Fatalf("edit answered %d, want 200", code)
	}
	expectSchedule(t, loan.ID, 1, "2026-09-10", "paused")
}
