package http

import (
	"testing"
	"time"

	"finnri/internal/database"
	"finnri/internal/models"
)

// API-12: between 00:00 and 05:30 IST the UTC clock is still on yesterday.
func TestIndiaDayIsIndiasDateWhateverTheClockZone(t *testing.T) {
	utcMidnight := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"00:30 IST on New Year's Day, read from a UTC clock", time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC), utcMidnight(2027, 1, 1)},
		{"23:59 IST, the last minute of the day", time.Date(2026, 12, 31, 18, 29, 0, 0, time.UTC), utcMidnight(2026, 12, 31)},
		{"the same instant on an India clock", time.Date(2027, 1, 1, 0, 30, 0, 0, indiaLocation()), utcMidnight(2027, 1, 1)},
		{"a stored date stays itself", utcMidnight(2026, 12, 15), utcMidnight(2026, 12, 15)},
	}
	for _, tc := range cases {
		if got := indiaDay(tc.now); !got.Equal(tc.want) || got.Location() != time.UTC {
			t.Errorf("%s: indiaDay = %v, want %v", tc.name, got, tc.want)
		}
		if got := indiaToday(tc.now); got != tc.want.Format(apiDateLayout) {
			t.Errorf("%s: indiaToday = %s, want %s", tc.name, got, tc.want.Format(apiDateLayout))
		}
	}
}

// A reminder read at 00:45 IST is about India's today: a payment due today is
// "due", not "due tomorrow", and yesterday's is overdue.
func TestReminderKindAtFirstHoursOfTheIndianDay(t *testing.T) {
	now := time.Date(2026, 12, 14, 19, 15, 0, 0, time.UTC) // 15 Dec, 00:45 IST
	subscription := models.Subscription{ReminderDays: 0}
	if kind := subscriptionReminderKind(subscription, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), now); kind != subscriptionReminderDueKind {
		t.Fatalf("due today at 00:45 IST: kind %q, want %q", kind, subscriptionReminderDueKind)
	}
	if kind := subscriptionReminderKind(subscription, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), now); kind != subscriptionReminderOverdueKind {
		t.Fatalf("due yesterday at 00:45 IST: kind %q, want %q", kind, subscriptionReminderOverdueKind)
	}
}

// The autopay job at 00:45 IST takes the payment due that (Indian) day, dated
// that day, instead of waiting until 05:30.
func TestAutopayTakesTodaysPaymentJustAfterIndianMidnight(t *testing.T) {
	useSmokeDatabase(t)
	user, _ := createPaidBillingTestUserSession(t)
	account := models.Account{UserID: user.ID, Name: "HDFC Bank", Type: "bank"}
	if err := database.DB.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	subscription := models.Subscription{
		UserID: user.ID, Name: "Netflix", Merchant: "Netflix", Amount: mustMoney(t, "649.00"),
		BillingInterval: "monthly", NextDueDate: "2026-12-15", StartDate: "2026-11-15",
		Status: subscriptionStatusActive, AutoPay: true, AccountID: &account.ID,
		PaymentMode: "Bank Account", Currency: "INR",
	}
	if err := database.DB.Create(&subscription).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 14, 19, 15, 0, 0, time.UTC) // 15 Dec, 00:45 IST
	created, err := syncSubscriptionAutomation(user.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 1 {
		t.Fatalf("the payment due today (IST) is taken now, not at 05:30: %d created", len(created))
	}
	var entry models.Entry
	if err := database.DB.First(&entry, created[0].EntryID).Error; err != nil {
		t.Fatal(err)
	}
	if entry.Date != "2026-12-15" {
		t.Fatalf("entry dated %s, want 2026-12-15", entry.Date)
	}
}
