package http

// API-6: an autopay payment and the schedule moving past it are one change.
// Either the entry is there and the date and instalment count have moved, or
// nothing has.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

func useAutopayDatabase(t *testing.T) models.User {
	t.Helper()
	useSmokeDatabase(t)
	if err := database.DB.AutoMigrate(&models.Subscription{}, &models.SubscriptionOccurrence{}, &models.SubscriptionReminder{}, &models.PushDevice{}); err != nil {
		t.Fatal(err)
	}
	return createBudgetTestUser(t)
}

// autopayLoan is a monthly EMI on autopay, first due 2 September 2026.
func autopayLoan(t *testing.T, userID uint, total, paid int) models.Subscription {
	t.Helper()
	loan := models.Subscription{
		UserID: userID, Name: "Bike loan", Amount: testMoney("1938"), Currency: "INR", Kind: recurringKindLoan,
		BillingInterval: "monthly", NextDueDate: "2026-09-02", Status: "active", ReminderDays: 3,
		AutoPay: true, PaymentMode: "Bank Account", TransactionTag: "EMI", PurposeType: "normal_spend",
		TotalInstalments: total, InstalmentsPaid: paid,
	}
	if err := database.DB.Create(&loan).Error; err != nil {
		t.Fatal(err)
	}
	return loan
}

func storedSubscription(t *testing.T, id uint) models.Subscription {
	t.Helper()
	var stored models.Subscription
	if err := database.DB.First(&stored, id).Error; err != nil {
		t.Fatal(err)
	}
	return stored
}

// autopayDueDates lists the due dates with an occurrence, and fails unless
// each has exactly one entry of its own.
func autopayDueDates(t *testing.T, subscriptionID uint) []string {
	t.Helper()
	var occurrences []models.SubscriptionOccurrence
	if err := database.DB.Preload("Entry").Where("subscription_id = ?", subscriptionID).Order("due_date").Find(&occurrences).Error; err != nil {
		t.Fatal(err)
	}
	dates := []string{}
	for _, occurrence := range occurrences {
		dates = append(dates, occurrence.DueDate)
	}
	var entries int64
	if err := database.DB.Model(&models.Entry{}).Where("source = ?", models.EntrySourceRecurring).Count(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if int(entries) != len(occurrences) {
		t.Fatalf("%d entries for %d occurrences", entries, len(occurrences))
	}
	return dates
}

func expectSchedule(t *testing.T, id uint, paid int, nextDue, status string, dates ...string) {
	t.Helper()
	stored := storedSubscription(t, id)
	if stored.InstalmentsPaid != paid || stored.NextDueDate != nextDue || stored.Status != status {
		t.Errorf("schedule: paid=%d next=%s status=%s, want paid=%d next=%s status=%s",
			stored.InstalmentsPaid, stored.NextDueDate, stored.Status, paid, nextDue, status)
	}
	if got := autopayDueDates(t, id); fmt.Sprint(got) != fmt.Sprint(dates) {
		t.Errorf("payments on %v, want %v", got, dates)
	}
}

// failScheduleMoves makes the nth write to the schedule fail, the way a
// dropped connection or a stopped process would.
func failScheduleMoves(t *testing.T, nth int) {
	t.Helper()
	seen := 0
	if err := database.DB.Callback().Update().Before("gorm:update").Register("test:fail_schedule", func(db *gorm.DB) {
		if db.Statement.Table != "subscriptions" {
			return
		}
		if seen++; seen == nth {
			_ = db.AddError(errors.New("connection lost"))
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// afterFirstSubscriptionRead runs change once, straight after the next read of
// subscriptions: what another request does between a read and the write.
func afterFirstSubscriptionRead(t *testing.T, change func()) {
	t.Helper()
	// A plain flag, not sync.Once: change may read subscriptions itself.
	done := false
	if err := database.DB.Callback().Query().After("gorm:after_query").Register("test:overlap", func(db *gorm.DB) {
		if db.Statement.Table == "subscriptions" && !done {
			done = true
			change()
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAutopayFailureBeforeTheScheduleMovesLosesNothing(t *testing.T) {
	user := useAutopayDatabase(t)
	registerTestPushDevice(t, user.ID)
	received := expoStub(t)
	loan := autopayLoan(t, user.ID, 12, 4)
	failScheduleMoves(t, 1)

	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err == nil {
		t.Fatal("the failed write should be reported")
	}
	expectSchedule(t, loan.ID, 4, "2026-09-02", "active")
	var notifications int64
	database.DB.Model(&models.Notification{}).Count(&notifications)
	if notifications != 0 {
		t.Errorf("%d notifications for a payment that was not added", notifications)
	}
	select {
	case <-received:
		t.Error("a push went out for a payment that was not added")
	case <-time.After(200 * time.Millisecond):
	}

	// The next run adds it once, and the loan counts it.
	created, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02"))
	if err != nil || len(created) != 1 {
		t.Fatalf("created %d, err %v", len(created), err)
	}
	expectSchedule(t, loan.ID, 5, "2026-10-02", "active", "2026-09-02")
	awaitPush(t, received)
}

func TestAutopayCatchUpKeepsThePeriodsAlreadyCommitted(t *testing.T) {
	user := useAutopayDatabase(t)
	loan := autopayLoan(t, user.ID, 12, 0)
	failScheduleMoves(t, 3)

	created, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-12-05"))
	if err == nil || len(created) != 2 {
		t.Fatalf("created %d before the failure, err %v; want 2 and an error", len(created), err)
	}
	expectSchedule(t, loan.ID, 2, "2026-11-02", "active", "2026-09-02", "2026-10-02")

	if created, err = syncSubscriptionAutomation(user.ID, mustDate(t, "2026-12-05")); err != nil || len(created) != 2 {
		t.Fatalf("created %d, err %v; want the other 2", len(created), err)
	}
	expectSchedule(t, loan.ID, 4, "2027-01-02", "active", "2026-09-02", "2026-10-02", "2026-11-02", "2026-12-02")
}

func TestAutopayLastInstalmentClosesTheScheduleOnce(t *testing.T) {
	user := useAutopayDatabase(t)
	loan := autopayLoan(t, user.ID, 3, 1)
	// The closing write fails first: the loan must not run one EMI longer.
	failScheduleMoves(t, 2)
	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2027-02-05")); err == nil {
		t.Fatal("the failed write should be reported")
	}
	for range 2 {
		if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2027-02-05")); err != nil {
			t.Fatal(err)
		}
	}
	expectSchedule(t, loan.ID, 3, "2026-11-02", "cancelled", "2026-09-02", "2026-10-02")
	var done int64
	database.DB.Model(&models.Notification{}).Where("type = ?", recurringCompletedType).Count(&done)
	if done != 1 {
		t.Errorf("%d 'paid off' notifications, want 1", done)
	}
}

// Every instalment is paid but the schedule was saved as active. The count
// cannot go past the total (subscriptions_instalments_check), so charging it
// would fail on every run from then on. It closes instead.
func TestAutopayClosesAScheduleThatIsAlreadyFullyPaid(t *testing.T) {
	user := useAutopayDatabase(t)
	loan := autopayLoan(t, user.ID, 3, 3)
	created, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-11-05"))
	if err != nil || len(created) != 0 {
		t.Fatalf("created %d, err %v; nothing is left to pay", len(created), err)
	}
	expectSchedule(t, loan.ID, 3, "2026-09-02", "cancelled")
}

// A date that already has its payment is stepped over and not counted again:
// the person moved the due date back over an EMI the loan already counted.
func TestAutopayStepsOverADateAlreadyPaid(t *testing.T) {
	user := useAutopayDatabase(t)
	loan := autopayLoan(t, user.ID, 12, 0)
	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Model(&loan).Update("next_due_date", "2026-09-02").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-10-02")); err != nil {
		t.Fatal(err)
	}
	expectSchedule(t, loan.ID, 2, "2026-11-02", "active", "2026-09-02", "2026-10-02")
}

func TestAutopayUsesWhatThePersonJustChanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  map[string]any
		status  string
		nextDue string
		dates   []string
		amount  string
	}{
		{"cancelled", map[string]any{"status": "cancelled"}, "cancelled", "2026-09-02", nil, ""},
		{"paused", map[string]any{"status": "paused"}, "paused", "2026-09-02", nil, ""},
		{"autopay switched off", map[string]any{"autopay": false}, "active", "2026-09-02", nil, ""},
		{"due date moved on", map[string]any{"next_due_date": "2026-09-20"}, "active", "2026-09-20", nil, ""},
		{"amount changed", map[string]any{"amount": testMoney("2100")}, "active", "2026-10-02", []string{"2026-09-02"}, "2100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := useAutopayDatabase(t)
			loan := autopayLoan(t, user.ID, 12, 4)
			afterFirstSubscriptionRead(t, func() {
				if err := database.DB.Model(&models.Subscription{}).Where("id = ?", loan.ID).Updates(tc.change).Error; err != nil {
					t.Error(err)
				}
			})
			if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err != nil {
				t.Fatal(err)
			}
			expectSchedule(t, loan.ID, 4+len(tc.dates), tc.nextDue, tc.status, tc.dates...)
			if tc.amount != "" {
				var entry models.Entry
				if err := database.DB.Where("source = ?", models.EntrySourceRecurring).First(&entry).Error; err != nil {
					t.Fatal(err)
				}
				if entry.Amount != testMoney(tc.amount) {
					t.Errorf("entry amount %v, want %s", entry.Amount, tc.amount)
				}
			}
		})
	}
}

// Editing or marking paid reads the schedule, then saves the whole row. When
// autopay ran in between, that save put the old date and count back, and the
// next run then stepped over the payments without counting them.
func TestAutopayRunningUnderneathAnEditOrMarkPaid(t *testing.T) {
	today := mustDate(t, "2026-10-05")
	t.Run("edit keeps the instalments autopay counted", func(t *testing.T) {
		useAutopayDatabase(t)
		router := smokeRouter(t)
		user, token := createBillingTestUserSession(t)
		account := models.Account{UserID: user.ID, Type: "bank", Name: "Savings account", Color: "#123456"}
		if err := database.DB.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		loan := autopayLoan(t, user.ID, 12, 4)
		afterFirstSubscriptionRead(t, func() {
			if _, err := syncSubscriptionAutomation(user.ID, today); err != nil {
				t.Error(err)
			}
		})
		performJSONRequest[map[string]any](t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, map[string]any{
			"name": "Scooter loan", "amount": 1938, "billing_interval": "monthly", "kind": "loan",
			"next_due_date": "2026-11-02", "status": "active", "autopay": true, "payment_mode": "Bank Account",
			"account_id": account.ID,
		}, http.StatusOK)
		expectSchedule(t, loan.ID, 6, "2026-11-02", "active", "2026-09-02", "2026-10-02")
		if name := storedSubscription(t, loan.ID).Name; name != "Scooter loan" {
			t.Errorf("name %q", name)
		}
	})
	t.Run("mark paid does not undo or repeat autopay", func(t *testing.T) {
		useAutopayDatabase(t)
		router := smokeRouter(t)
		user, token := createBillingTestUserSession(t)
		loan := autopayLoan(t, user.ID, 12, 4)
		afterFirstSubscriptionRead(t, func() {
			if _, err := syncSubscriptionAutomation(user.ID, today); err != nil {
				t.Error(err)
			}
		})
		performJSONRequest[map[string]any](t, router, http.MethodPost, fmt.Sprintf("/v1/subscriptions/%d/mark-paid", loan.ID), token,
			map[string]any{"paid_date": "2026-09-02", "log_transaction": true}, http.StatusOK)
		expectSchedule(t, loan.ID, 6, "2026-11-02", "active", "2026-09-02", "2026-10-02")
	})
}

// By the time the phone hears about it, the payment and the schedule are both
// readable: a tap opens the occurrence straight away.
func TestAutopayPushFollowsTheCommit(t *testing.T) {
	user := useAutopayDatabase(t)
	registerTestPushDevice(t, user.ID)
	loan := autopayLoan(t, user.ID, 12, 4)
	seen := make(chan string, 4)
	expo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var messages []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&messages)
		var stored models.Subscription
		var occurrences int64
		database.DB.First(&stored, loan.ID)
		database.DB.Model(&models.SubscriptionOccurrence{}).Count(&occurrences)
		seen <- fmt.Sprintf("%d %d %s", occurrences, stored.InstalmentsPaid, stored.NextDueDate)
		_, _ = w.Write([]byte(`{"data":[{"status":"ok"}]}`))
	}))
	defer expo.Close()
	previous := expoPushURL
	expoPushURL = expo.URL
	defer func() { expoPushURL = previous }()

	if _, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-09-02")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-seen:
		if got != "1 5 2026-10-02" {
			t.Errorf("at the push: %q, want the payment and the moved schedule", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no push reached Expo")
	}
}

// One item that fails on every run must not hold up the rest: neither the
// person's other payments nor anyone whose turn comes after theirs.
func TestAutopayOneFailingItemDoesNotBlockTheRest(t *testing.T) {
	first := useAutopayDatabase(t)
	second, _ := createBillingTestUserSession(t)
	broken := autopayLoan(t, first.ID, 12, 4)
	sameUser := autopayLoan(t, first.ID, 12, 4)
	nextUser := autopayLoan(t, second.ID, 12, 4)
	if err := database.DB.Exec(fmt.Sprintf(`CREATE TRIGGER refuse_schedule BEFORE UPDATE ON subscriptions
		WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'refused'); END`, broken.ID)).Error; err != nil {
		t.Fatal(err)
	}

	for range 2 {
		total, err := syncAllSubscriptionAutomation(mustDate(t, "2026-09-02"))
		if err == nil {
			t.Fatal("the failure should still be reported")
		}
		t.Logf("added %d: %v", total, err)
	}
	for _, loan := range []models.Subscription{broken, sameUser, nextUser} {
		stored := storedSubscription(t, loan.ID)
		paid, next := 5, "2026-10-02"
		if loan.ID == broken.ID {
			paid, next = 4, "2026-09-02"
		}
		if stored.InstalmentsPaid != paid || stored.NextDueDate != next {
			t.Errorf("loan %d: paid=%d next=%s, want paid=%d next=%s", loan.ID, stored.InstalmentsPaid, stored.NextDueDate, paid, next)
		}
	}
	var entries int64
	database.DB.Model(&models.Entry{}).Count(&entries)
	if entries != 2 {
		t.Errorf("%d entries, want one each for the two that work", entries)
	}
}
