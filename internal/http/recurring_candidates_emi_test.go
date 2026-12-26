package http

import (
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

const (
	emiCandidateStart  = "2026-08-01"
	emiCandidateEnd    = "2026-08-31"
	emiCandidateWindow = "start_date=" + emiCandidateStart + "&end_date=" + emiCandidateEnd + "&tz=Asia/Kolkata"
)

// offeredRecurring is what the dashboard suggests tracking, by label. It also
// checks the insight card says the same thing as the list.
func offeredRecurring(t *testing.T, router *gin.Engine, token string) map[string]DashboardRecurringCandidate {
	t.Helper()
	dashboard := performJSONRequest[DashboardResponse](
		t, router, http.MethodGet, "/v1/dashboard?"+emiCandidateWindow, token, nil, http.StatusOK,
	)
	offered := map[string]DashboardRecurringCandidate{}
	for _, candidate := range dashboard.RecurringCandidates {
		offered[candidate.Label] = candidate
	}
	if card := insightByKind(dashboard.Insights, "recurring_candidate"); (card != nil) != (len(offered) > 0) {
		t.Fatalf("recurring insight = %#v with candidates %#v", card, offered)
	}
	return offered
}

func trackAllRecurring(t *testing.T, router *gin.Engine, token string, keys ...string) trackRecurringCandidatesResponse {
	t.Helper()
	return performJSONRequest[trackRecurringCandidatesResponse](
		t, router, http.MethodPost, "/v1/recurring-candidates/track?tz=Asia/Kolkata", token,
		map[string]any{"candidate_keys": keys, "start_date": emiCandidateStart, "end_date": emiCandidateEnd},
		http.StatusOK,
	)
}

func logMonthlySpend(t *testing.T, userID, accountID uint, merchant, category string, amount int64, days ...string) {
	t.Helper()
	for _, day := range days {
		entry := models.Entry{
			UserID: userID, AccountID: &accountID, Amount: rupees(amount), Type: "expense",
			Category: category, Merchant: merchant, Mode: "Credit Card", Date: day,
			Currency: "INR", Source: "manual",
		}
		if err := database.DB.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// The instalments of an EMI plan come round monthly at one amount, so they
// look exactly like a payment nobody is tracking. Tracking them would count
// the same EMI twice.
func TestCardEMIPlanInstalmentsAreNotOfferedAsRecurring(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	card := createTestCard(t, user.ID)
	createNoCostEMIPlan(t, user.ID, card, "2026-07-10")
	if billed, err := syncCardEMIInstallments(user.ID, mustDate(t, "2026-08-10")); err != nil || len(billed) != 2 {
		t.Fatalf("billed %d instalments (%v), want 2", len(billed), err)
	}

	if offered := offeredRecurring(t, router, token); len(offered) != 0 {
		t.Fatalf("the EMI plan was offered as recurring: %#v", offered)
	}

	// Neither "track them all" nor the key an older screen still holds may
	// make a subscription out of the plan.
	if all := trackAllRecurring(t, router, token); len(all.Tracked) != 0 {
		t.Fatalf("track all tracked the EMI plan: %#v", all.Tracked)
	}
	stale := trackAllRecurring(t, router, token, recurringCandidateKey("iPhone 17", defaultCategory))
	if len(stale.Tracked) != 0 || len(stale.Skipped) != 1 || stale.Skipped[0].Reason != "not_a_current_candidate" {
		t.Fatalf("a stale key tracked the EMI plan: %#v", stale)
	}
	if count := countRows(t, &models.Subscription{}, "user_id = ?", user.ID); count != 0 {
		t.Fatalf("%d subscriptions created from an EMI plan, want 0", count)
	}
}

// Only the plan's own entries are left out. A real monthly payment to the same
// shop, under the same category, is still found, and its figures are its own.
func TestRecurringSpendAtAnEMIPlansMerchantIsStillOffered(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	card := createTestCard(t, user.ID)
	plan := createNoCostEMIPlan(t, user.ID, card, "2026-07-10")
	if err := database.DB.Model(&plan).Update("merchant", "Apple").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := syncCardEMIInstallments(user.ID, mustDate(t, "2026-08-10")); err != nil {
		t.Fatal(err)
	}
	logMonthlySpend(t, user.ID, card.ID, "Apple", defaultCategory, 219, "2026-07-15", "2026-08-15")

	offered := offeredRecurring(t, router, token)
	apple, ok := offered["Apple"]
	if len(offered) != 1 || !ok || apple.AverageAmount != 219 || apple.Occurrences != 2 {
		t.Fatalf("offered = %#v, want only the ₹219 Apple payment", offered)
	}
	tracked := trackAllRecurring(t, router, token, apple.CandidateKey)
	if len(tracked.Tracked) != 1 || tracked.Tracked[0].Subscription.Amount != rupees(219) {
		t.Fatalf("tracked = %#v, want the ₹219 payment", tracked)
	}
}

// A plan paid off early keeps the months it billed. They are still its months,
// not a payment to start tracking.
func TestForeclosedEMIPlanIsNotOfferedAsRecurring(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	card := createTestCard(t, user.ID)
	plan := createNoCostEMIPlan(t, user.ID, card, "2026-07-10")
	if _, err := syncCardEMIInstallments(user.ID, mustDate(t, "2026-08-10")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := forecloseEMIPlan(&plan, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if offered := offeredRecurring(t, router, token); len(offered) != 0 {
		t.Fatalf("a foreclosed plan was offered as recurring: %#v", offered)
	}
}

// A loan is a recurring item, and its EMIs reach the ledger through its
// occurrences.
func TestLoanEMIsAreNotOfferedAsRecurring(t *testing.T) {
	cases := map[string]struct {
		total  int
		change map[string]any
	}{
		"running":            {total: 24},
		"renamed since":      {total: 24, change: map[string]any{"name": "Flat loan", "merchant": "HDFC Ltd"}},
		"last EMI just paid": {total: 2},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			useSmokeDatabase(t)
			router := smokeRouter(t)
			user, token := createPaidBillingTestUserSession(t)
			loan := models.Subscription{
				UserID: user.ID, Name: "Home loan", Merchant: "HDFC", Category: defaultCategory,
				Amount: rupees(12000), Currency: "INR", BillingInterval: subscriptionIntervalMonthly,
				NextDueDate: "2026-07-05", Status: subscriptionStatusActive, AutoPay: true,
				PaymentMode: "Bank", TransactionTag: emiInstallmentTag, PurposeType: "normal_spend",
				Kind: recurringKindLoan, TotalInstalments: test.total,
			}
			if err := database.DB.Create(&loan).Error; err != nil {
				t.Fatal(err)
			}
			if created, err := syncSubscriptionAutomation(user.ID, mustDate(t, "2026-08-10")); err != nil || len(created) != 2 {
				t.Fatalf("autopay made %d EMIs (%v), want 2", len(created), err)
			}
			if test.change != nil {
				if err := database.DB.Model(&loan).Updates(test.change).Error; err != nil {
					t.Fatal(err)
				}
			}
			if offered := offeredRecurring(t, router, token); len(offered) != 0 {
				t.Fatalf("the loan was offered as recurring: %#v", offered)
			}
			if tracked := trackAllRecurring(t, router, token); len(tracked.Tracked) != 0 {
				t.Fatalf("the loan was tracked again: %#v", tracked.Tracked)
			}
		})
	}
}
