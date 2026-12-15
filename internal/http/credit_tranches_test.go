package http

import (
	"fmt"
	"testing"
	"time"

	"finnri/internal/billing"
	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/monitoring"
)

// One paid plan whose credits cannot be granted must not hold up the credits
// of everyone whose plan comes after it.
func TestOnePlanThatCannotBeGrantedDoesNotBlockTheRest(t *testing.T) {
	useSmokeDatabase(t)
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	plan := models.Plan{Code: "quarterly_test", Name: "Quarterly", BillingInterval: "quarterly", Currency: "INR", IncludedCredits: 11000}
	if err := database.DB.Create(&plan).Error; err != nil {
		t.Fatal(err)
	}
	var subscriptions []models.UserSubscription
	for range 3 {
		user, _ := createBillingTestUserSession(t)
		subscription := models.UserSubscription{
			UserID: user.ID, PlanID: plan.ID, Status: "active", Provider: "test",
			CurrentPeriodStart: start, CurrentPeriodEnd: start.AddDate(0, 0, 90),
		}
		if err := database.DB.Create(&subscription).Error; err != nil {
			t.Fatal(err)
		}
		subscriptions = append(subscriptions, subscription)
	}
	// The first plan's second month fails, after its first went through.
	broken := subscriptions[0].ID
	if err := database.DB.Exec(fmt.Sprintf(`CREATE TRIGGER refuse_grant BEFORE INSERT ON credit_grants
		WHEN NEW.subscription_id = %[1]d AND (SELECT COUNT(*) FROM credit_grants WHERE subscription_id = %[1]d) >= 1
		BEGIN SELECT RAISE(ABORT, 'refused'); END`, broken)).Error; err != nil {
		t.Fatal(err)
	}

	now := start.AddDate(0, 0, 35)
	expect := func(brokenGrants int64) {
		t.Helper()
		for _, subscription := range subscriptions {
			want := int64(2)
			if subscription.ID == broken {
				want = brokenGrants
			}
			var grants, credits int64
			query := database.DB.Model(&models.CreditGrant{}).Where("subscription_id = ?", subscription.ID)
			query.Count(&grants)
			query.Select("COALESCE(SUM(credits_granted), 0)").Scan(&credits)
			if grants != want || credits != want*billing.QuarterlyTrancheCredits {
				t.Errorf("plan %d: %d grants, %d credits; want %d grants", subscription.ID, grants, credits, want)
			}
		}
	}

	for run, want := range []int{5, 0} {
		created, err := syncPaidSubscriptionCreditTranches(now)
		if err == nil {
			t.Fatal("the failure should still be reported")
		}
		if kind := monitoring.ErrorKind(err); kind == "*errors.joinError" {
			t.Errorf("monitoring would see %q, not what failed", kind)
		}
		if created != want {
			t.Errorf("run %d granted %d, want %d", run, created, want)
		}
		expect(1)
	}

	// Once the cause is gone, the next run catches the broken one up.
	if err := database.DB.Exec("DROP TRIGGER refuse_grant").Error; err != nil {
		t.Fatal(err)
	}
	if created, err := syncPaidSubscriptionCreditTranches(now); err != nil || created != 1 {
		t.Fatalf("granted %d, err %v; want the one missing month", created, err)
	}
	expect(2)
}
