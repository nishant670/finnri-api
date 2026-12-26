package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// The example the feature was planned around: Rahul buys something on
// Nishant's card as a no-cost EMI. The card bills Nishant ₹5,000 on the 10th
// of each month; Rahul owes Nishant ₹5,000 a month.
type emiPayerFixture struct {
	router     *gin.Engine
	owner      models.User
	ownerToken string
	rahul      models.User
	rahulToken string
	// The owner's friend row for Rahul.
	friend models.SplitFriend
	card   models.Account
	plan   models.CardEMIPlan
}

var localExpoPush sync.Once

// useLocalExpoPush points push delivery at a local server for the rest of the
// test binary. A payer needs a registered phone to count as reachable, and a
// registered phone means sendUserPush posts somewhere; that must never be
// Expo's real service. Set once and left, because the pushes are sent from
// goroutines that can outlive the test that raised them.
func useLocalExpoPush(t *testing.T) {
	t.Helper()
	localExpoPush.Do(func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		expoPushURL = server.URL
	})
}

func newEMIPayerFixture(t *testing.T) emiPayerFixture {
	t.Helper()
	return newEMIPayerFixtureOn(t, func(t *testing.T) { useSmokeDatabase(t) })
}

func newEMIPayerFixtureOn(t *testing.T, useDatabase func(*testing.T)) emiPayerFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useDatabase(t)
	useLocalExpoPush(t)

	// The smoke router lists its routes by hand; the friend's-EMI ones are
	// added here, the way attachment_ownership_test.go adds its own.
	var server *Server
	fixture := emiPayerFixture{router: smokeRouter(t, func(s *Server, _ *config.Config) { server = s })}
	api := fixture.router.Group("/v1", AuthMiddleware())
	api.GET("/accounts/:id/emi-plans", server.listCardEMIPlans)
	api.GET("/emi-plans/with-payer", server.listEMIPlansWithPayer)
	api.GET("/emi-plans/:id", server.getCardEMIPlan)
	api.POST("/emi-plans/:id/foreclose", server.forecloseCardEMIPlan)
	api.DELETE("/emi-plans/:id", server.deleteCardEMIPlan)
	api.PUT("/emi-plans/:id/payer", server.putEMIPlanPayer)
	api.DELETE("/emi-plans/:id/payer", server.deleteEMIPlanPayer)
	api.POST("/emi-payer-dues/:id/received", server.markEMIPayerDueReceived)
	api.POST("/emi-payer-dues/:id/nudged", server.markEMIPayerDueNudged)
	api.POST("/emi-payer-dues/:id/paid", server.markEMIPayerDuePaid)
	api.GET("/split/emi-requests", server.listEMIRequests)
	api.GET("/split/emi-requests/:id", server.getEMIRequest)
	api.POST("/split/emi-requests/:id/accept", server.acceptEMIRequest)
	api.POST("/split/emi-requests/:id/decline", server.declineEMIRequest)
	api.POST("/split/emi-requests/:id/mute", server.muteEMIRequest)
	fixture.owner, fixture.ownerToken = createPaidBillingTestUserSession(t)
	fixture.rahul, fixture.rahulToken = createPaidBillingTestUserSession(t)

	// A number to be recognised by, saved on the account and on the friend
	// row, which is how the owner's "Rahul" is known to be this account.
	phone := "+91 98200 44556"
	fixture.rahul.Phone = &phone
	if err := database.DB.Save(&fixture.rahul).Error; err != nil {
		t.Fatalf("save phone: %v", err)
	}
	fixture.friend = performJSONRequest[models.SplitFriend](
		t, fixture.router, http.MethodPost, "/v1/split/friends", fixture.ownerToken,
		map[string]any{"name": "Rahul", "phone": phone}, http.StatusCreated,
	)
	fixture.card = createTestCard(t, fixture.owner.ID)
	fixture.plan = createNoCostEMIPlan(t, fixture.owner.ID, fixture.card, "2026-08-10")
	return fixture
}

// addPayer puts Rahul on the plan with the default terms.
func (f emiPayerFixture) addPayer(t *testing.T, extra map[string]any) cardEMIPlanResponse {
	t.Helper()
	body := map[string]any{"friend_id": f.friend.ID}
	for key, value := range extra {
		body[key] = value
	}
	return performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
		body, http.StatusCreated,
	)
}

func (f emiPayerFixture) accept(t *testing.T, payerID uint) emiRequestView {
	t.Helper()
	return performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/accept", payerID), f.rahulToken,
		nil, http.StatusOK,
	)
}

func (f emiPayerFixture) ownerPlan(t *testing.T) cardEMIPlanResponse {
	t.Helper()
	return performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodGet, fmt.Sprintf("/v1/emi-plans/%d", f.plan.ID), f.ownerToken,
		nil, http.StatusOK,
	)
}

// bill runs the statement sweep's instalment step as of a day.
func (f emiPayerFixture) bill(t *testing.T, day string) {
	t.Helper()
	if _, err := syncCardEMIInstallments(f.owner.ID, emiTestTime(day, 3)); err != nil {
		t.Fatalf("bill instalments as of %s: %v", day, err)
	}
}

// setPayerClock moves one of a payer's timestamps onto the test's calendar.
// Handlers stamp the real time; the reminder sweep is handed a time in 2026.
func (f emiPayerFixture) setPayerClock(t *testing.T, payerID uint, column string, at time.Time) {
	t.Helper()
	if err := database.DB.Model(&models.EMIPlanPayer{}).Where("id = ?", payerID).
		Update(column, at.UTC()).Error; err != nil {
		t.Fatal(err)
	}
}

// giveRahulAPhone registers a push device, which is what "reachable" means.
func (f emiPayerFixture) giveRahulAPhone(t *testing.T) {
	t.Helper()
	device := models.PushDevice{UserID: f.rahul.ID, Token: "ExponentPushToken[rahul-" + generateUUID()[:8] + "]", Platform: "android", Active: true}
	if err := database.DB.Create(&device).Error; err != nil {
		t.Fatal(err)
	}
}

// emiTestTime is an hour of a day in India, where reminder days are counted.
func emiTestTime(day string, hour int) time.Time {
	parsed, err := time.ParseInLocation(apiDateLayout, day, indiaLocation())
	if err != nil {
		panic(err)
	}
	return parsed.Add(time.Duration(hour) * time.Hour)
}

func emiNotifications(t *testing.T, userID uint, prefix string) []models.Notification {
	t.Helper()
	var notifications []models.Notification
	if err := database.DB.Where("user_id = ? AND type LIKE ?", userID, prefix+"%").
		Order("id").Find(&notifications).Error; err != nil {
		t.Fatal(err)
	}
	return notifications
}

func countRows(t *testing.T, model any, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := database.DB.Model(model).Where(query, args...).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func dueBySeq(t *testing.T, dues []emiPayerDueView, seq int) emiPayerDueView {
	t.Helper()
	for _, due := range dues {
		if due.Seq == seq {
			return due
		}
	}
	t.Fatalf("no due for month %d in %#v", seq, dues)
	return emiPayerDueView{}
}

// --- the billing hook ------------------------------------------------------

// Billing an instalment with a payer on the plan writes three things together
// — the card entry, the due's bill, the for_friend mark — and writes them
// once, however many times the sweep runs.
func TestFriendEMIBillingWritesTheDueAndItsBillOnce(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	if created.Payer == nil || created.Payer.Status != models.EMIPayerPending {
		t.Fatalf("expected a pending payer on the plan, got %#v", created.Payer)
	}
	if len(created.Payer.Dues) != 12 {
		t.Fatalf("expected a due for each of the 12 months, got %d", len(created.Payer.Dues))
	}
	if first := dueBySeq(t, created.Payer.Dues, 1); first.Billed || first.PayBy != "2026-08-10" || first.Amount != rupees(5000) {
		t.Fatalf("month 1 before billing = %#v", first)
	}

	// The statement ticker and plan creation both call the sweep; run it three
	// times across the same day.
	f.bill(t, "2026-08-10")
	f.bill(t, "2026-08-10")
	f.bill(t, "2026-08-10")

	var entries []models.Entry
	if err := database.DB.Where("user_id = ? AND account_id = ?", f.owner.ID, f.card.ID).Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly one instalment entry, got %d", len(entries))
	}
	if entries[0].PurposeType != friendEMIPurposeType {
		t.Fatalf("instalment entry purpose = %q, want %q", entries[0].PurposeType, friendEMIPurposeType)
	}

	var bills []models.SplitBill
	if err := database.DB.Preload("Participants").Where("user_id = ?", f.owner.ID).Find(&bills).Error; err != nil {
		t.Fatal(err)
	}
	if len(bills) != 1 {
		t.Fatalf("expected exactly one split bill, got %d", len(bills))
	}
	bill := bills[0]
	if bill.GroupID == nil || *bill.GroupID != created.Payer.GroupID || bill.TotalAmount != rupees(5000) || bill.EntryID != nil {
		t.Fatalf("unexpected bill: %#v", bill)
	}
	if len(bill.Participants) != 1 || bill.Participants[0].FriendID != f.friend.ID ||
		bill.Participants[0].ShareAmount != rupees(5000) || bill.Participants[0].Direction != splitDirectionFriendOwesUser {
		t.Fatalf("the friend should owe the full amount, got %#v", bill.Participants)
	}

	var dues []models.EMIPayerDue
	if err := database.DB.Where("payer_id = ?", created.Payer.ID).Order("seq").Find(&dues).Error; err != nil {
		t.Fatal(err)
	}
	if len(dues) != 12 || dues[0].SplitBillID == nil || *dues[0].SplitBillID != bill.ID || dues[1].SplitBillID != nil {
		t.Fatalf("only month 1 should carry a bill: %#v", dues[:2])
	}

	// A second attempt at the same month, from a copy of the row that still
	// says scheduled (the race between two sweeps), must write nothing.
	var installment models.CardEMIInstallment
	if err := database.DB.Where("plan_id = ? AND seq = 1", f.plan.ID).First(&installment).Error; err != nil {
		t.Fatal(err)
	}
	stale := installment
	stale.Status = emiInstallmentScheduled
	if err := billEMIInstallment(&stale); err != nil {
		t.Fatalf("re-billing a billed month should be a no-op, got %v", err)
	}
	if got := countRows(t, &models.Entry{}, "user_id = ?", f.owner.ID); got != 1 {
		t.Fatalf("a repeated bill wrote a second entry: %d entries", got)
	}
	if got := countRows(t, &models.SplitBill{}, "user_id = ?", f.owner.ID); got != 1 {
		t.Fatalf("a repeated bill wrote a second split bill: %d bills", got)
	}

	// The owner's ledger says Rahul owes one EMI.
	balances, err := buildSplitGroupBalances(database.DB, f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := balances[created.Payer.GroupID][f.friend.ID]; got != rupees(5000) {
		t.Fatalf("group balance = %s, want ₹5,000 owed by the friend", got)
	}

	// The next month adds the next bill, and only that.
	f.bill(t, "2026-09-10")
	if got := countRows(t, &models.SplitBill{}, "user_id = ?", f.owner.ID); got != 2 {
		t.Fatalf("expected two bills after two months, got %d", got)
	}
}

// Without a payer, and after a payer declines, an instalment is the owner's
// own spending exactly as before.
func TestFriendEMIBillingLeavesPlansWithoutALivePayerAlone(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.bill(t, "2026-08-10")
	var entry models.Entry
	if err := database.DB.Where("user_id = ?", f.owner.ID).First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if entry.PurposeType != "" {
		t.Fatalf("a plan with no payer wrote purpose %q", entry.PurposeType)
	}

	created := f.addPayer(t, nil)
	performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", created.Payer.ID), f.rahulToken,
		nil, http.StatusOK,
	)
	f.bill(t, "2026-09-10")
	var second models.Entry
	if err := database.DB.Where("user_id = ? AND date = ?", f.owner.ID, "2026-09-10").First(&second).Error; err != nil {
		t.Fatal(err)
	}
	if second.PurposeType != "" {
		t.Fatalf("a declined payer's month was still marked %q", second.PurposeType)
	}
	if got := countRows(t, &models.SplitBill{}, "user_id = ?", f.owner.ID); got != 0 {
		t.Fatalf("a declined payer was billed %d months", got)
	}
}

// "Add the EMIs already billed to what he owes?" — yes bills them at once and
// takes them out of the owner's spending; the default leaves them alone.
func TestFriendEMIIncludeBilledChargesPastMonths(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.bill(t, "2026-09-10") // months 1 and 2 are on the card before a payer exists

	created := f.addPayer(t, map[string]any{"include_billed": true, "first_month_extra": "199.00"})
	first := dueBySeq(t, created.Payer.Dues, 1)
	if !first.Billed || first.Amount != rupees(5199) {
		t.Fatalf("month 1 should be billed with the first-month extra, got %#v", first)
	}
	if second := dueBySeq(t, created.Payer.Dues, 2); !second.Billed || second.Amount != rupees(5000) {
		t.Fatalf("month 2 should be billed at the monthly amount, got %#v", second)
	}
	if created.Payer.OwedAmount != rupees(10199) {
		t.Fatalf("owed = %s, want ₹10,199", created.Payer.OwedAmount)
	}
	if got := countRows(t, &models.Entry{}, "user_id = ? AND purpose_type = ?", f.owner.ID, friendEMIPurposeType); got != 2 {
		t.Fatalf("expected both past instalments to stop being own spending, got %d", got)
	}
}

// --- spending totals -------------------------------------------------------

// The riskiest part: the instalment is on the card and inside its cycle, and
// in no figure that says what the owner spent.
func TestFriendEMIStaysOutOfEverySpendingTotal(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.addPayer(t, nil)
	f.bill(t, "2026-08-10")

	// One real ₹1,000 spend of the owner's own on the same card, same month,
	// same category the instalment is filed under.
	own := createCardSpend(t, f.owner.ID, f.card.ID, "2026-08-12", "1000.00")
	var installmentEntry models.Entry
	if err := database.DB.Where("user_id = ? AND purpose_type = ?", f.owner.ID, friendEMIPurposeType).
		First(&installmentEntry).Error; err != nil {
		t.Fatal(err)
	}
	if installmentEntry.Category != own.Category {
		t.Fatalf("test setup: instalment category %q should match %q", installmentEntry.Category, own.Category)
	}
	start, end := "2026-08-01", "2026-08-31"
	want := 1000.0

	t.Run("insights summary", func(t *testing.T) {
		summary, err := loadDashboardSummary(f.owner.ID, start, end)
		if err != nil {
			t.Fatal(err)
		}
		if summary.TotalSpent != want || summary.MoneyOut != want || summary.ExpenseCount != 1 {
			t.Fatalf("summary = %#v, want ₹1,000 across one expense", summary)
		}
	})

	t.Run("dashboard endpoint", func(t *testing.T) {
		dashboard := performJSONRequest[DashboardResponse](
			t, f.router, http.MethodGet, "/v1/dashboard?period=custom&start_date="+start+"&end_date="+end, f.ownerToken,
			nil, http.StatusOK,
		)
		if dashboard.Summary.TotalSpent != want {
			t.Fatalf("dashboard spent = %v, want %v", dashboard.Summary.TotalSpent, want)
		}
		for _, category := range dashboard.TopCategories {
			if category.Amount != want {
				t.Fatalf("category %q = %v, want only the owner's ₹1,000", category.Category, category.Amount)
			}
		}
		for _, account := range dashboard.AccountSpending {
			if account.Amount != want {
				t.Fatalf("account %q = %v, want only the owner's ₹1,000", account.AccountName, account.Amount)
			}
		}
		if dashboard.LargestExpense == nil || dashboard.LargestExpense.EntryID != own.ID {
			t.Fatalf("largest expense should be the owner's own, got %#v", dashboard.LargestExpense)
		}
		for _, recent := range dashboard.RecentTransactions {
			if recent.ID == installmentEntry.ID {
				t.Fatal("the friend's instalment is listed among the owner's recent spending")
			}
		}
		for _, day := range dashboard.DailySpending {
			if day.Date == "2026-08-10" && day.Amount != 0 {
				t.Fatalf("the instalment's day shows ₹%v spent", day.Amount)
			}
		}
	})

	t.Run("in-memory dashboard", func(t *testing.T) {
		dateRange := dashboardRange{
			Start: emiTestTime(start, 0), End: emiTestTime(end, 0),
			PreviousStart: emiTestTime("2026-07-01", 0), PreviousEnd: emiTestTime("2026-07-31", 0),
		}
		dashboard := buildDashboard([]models.Entry{own, installmentEntry}, dateRange)
		if dashboard.Summary.TotalSpent != want {
			t.Fatalf("buildDashboard spent = %v, want %v", dashboard.Summary.TotalSpent, want)
		}
	})

	t.Run("lifetime overview", func(t *testing.T) {
		overview, err := loadDashboardOverview(f.owner.ID, emiTestTime("2026-08-20", 12))
		if err != nil {
			t.Fatal(err)
		}
		if overview.LifetimeSpent != want {
			t.Fatalf("lifetime spent = %v, want %v", overview.LifetimeSpent, want)
		}
	})

	t.Run("budgets", func(t *testing.T) {
		budget := models.Budget{UserID: f.owner.ID, Period: budgetPeriodMonthly, LimitAmount: rupees(2000), Active: true}
		spent, err := budgetPeriodSpend(database.DB, f.owner.ID, budget, start, end)
		if err != nil {
			t.Fatal(err)
		}
		if spent != rupees(1000) {
			t.Fatalf("budget spend = %s, want ₹1,000", spent)
		}
		if fromEntries := budgetSpendFromEntries([]models.Entry{own, installmentEntry}, budget, start, end); fromEntries != rupees(1000) {
			t.Fatalf("budget status spend = %s, want ₹1,000", fromEntries)
		}
		// The instalment alone would have blown a ₹2,000 budget. It must not
		// raise an alert.
		if err := database.DB.Create(&budget).Error; err != nil {
			t.Fatal(err)
		}
		if err := maybeCreateBudgetAlertsForEntry(installmentEntry); err != nil {
			t.Fatal(err)
		}
		if got := countRows(t, &models.BudgetAlert{}, "user_id = ?", f.owner.ID); got != 0 {
			t.Fatalf("a friend's EMI raised %d budget alerts", got)
		}
	})

	t.Run("transaction report", func(t *testing.T) {
		report := performJSONRequest[TransactionReportResponse](
			t, f.router, http.MethodGet, "/v1/reports/transactions/summary?start_date="+start+"&end_date="+end, f.ownerToken,
			nil, http.StatusOK,
		)
		if report.Summary.TotalExpense != want || report.Summary.ExpenseCount != 1 {
			t.Fatalf("report = %#v, want ₹1,000 across one expense", report.Summary)
		}
		for _, row := range report.ByCategory {
			if row.Amount != want {
				t.Fatalf("report category %q = %v", row.Label, row.Amount)
			}
		}
		for _, row := range report.ByMerchant {
			if row.Amount != want {
				t.Fatalf("report merchant %q = %v", row.Label, row.Amount)
			}
		}
		for _, row := range report.ByAccount {
			if row.Amount != want {
				t.Fatalf("report account %q = %v", row.AccountName, row.Amount)
			}
		}
		for _, row := range report.ByMonth {
			if row.Expense != want {
				t.Fatalf("report month %q = %v", row.Month, row.Expense)
			}
		}
	})

	t.Run("ask finnri", func(t *testing.T) {
		question := ledgerQuestion{
			Metric: metricSpendTotal, GroupBy: "category",
			PeriodKind: "custom", StartDate: start, EndDate: end,
		}
		answer, err := answerLedgerQuestion(f.owner.ID, question)
		if err != nil {
			t.Fatal(err)
		}
		if answer.Amount == nil || *answer.Amount != want || answer.TransactionCount != 1 {
			t.Fatalf("answer = %#v, want ₹1,000 across one transaction", answer)
		}
		question.Metric = metricLargest
		largest, err := answerLedgerQuestion(f.owner.ID, question)
		if err != nil {
			t.Fatal(err)
		}
		if largest.LargestEntry == nil || largest.LargestEntry.EntryID != own.ID {
			t.Fatalf("the largest expense should be the owner's own, got %#v", largest.LargestEntry)
		}
	})

	t.Run("statement export", func(t *testing.T) {
		totals := summariseEntries([]models.Entry{own, installmentEntry})
		if totals.Spent != rupees(1000) || totals.Count != 2 {
			t.Fatalf("export totals = %#v: the row stays, the spend does not count", totals)
		}
	})

	t.Run("account category page", func(t *testing.T) {
		totals, err := accountCategoryTotals(f.owner.ID, f.card.ID, emiTestTime(start, 0))
		if err != nil {
			t.Fatal(err)
		}
		sum := 0.0
		for _, amount := range totals {
			sum += amount
		}
		if sum != want {
			t.Fatalf("card category totals = %v, want %v", totals, want)
		}
	})

	t.Run("events", func(t *testing.T) {
		if entryFitsEvent(installmentEntry.Type, installmentEntry.PurposeType) {
			t.Fatal("a friend's EMI must not be attachable to an event's spending")
		}
	})

	// And the other half: it is still the card's.
	t.Run("still in the card's cycle", func(t *testing.T) {
		itemized, count, err := loadCycleItemizedTotal(f.owner.ID, f.card.ID, start, end, nil)
		if err != nil {
			t.Fatal(err)
		}
		if itemized != rupees(6000) || count != 2 {
			t.Fatalf("cycle total = %s over %d entries, want ₹6,000 over 2", itemized, count)
		}
		after, err := loadSpendAfter(f.owner.ID, f.card.ID, "2026-07-31")
		if err != nil {
			t.Fatal(err)
		}
		if after != rupees(6000) {
			t.Fatalf("spend since the last cycle = %s, want ₹6,000", after)
		}
	})

	t.Run("still in the transaction list", func(t *testing.T) {
		list := performJSONRequest[struct {
			Total int `json:"total"`
		}](t, f.router, http.MethodGet, "/v1/entries?start_date="+start+"&end_date="+end, f.ownerToken, nil, http.StatusOK)
		if list.Total != 2 {
			t.Fatalf("the list shows %d rows, want both", list.Total)
		}
	})
}

// The mark is the server's. The app's edit form posts a purpose with every
// save; that must not turn the instalment back into spending, and no client
// may hide a spend of its own behind the mark.
func TestFriendEMIPurposeCannotBeSetOrClearedByAClient(t *testing.T) {
	if got := serverOwnedPurposeType(friendEMIPurposeType, "normal_spend"); got != friendEMIPurposeType {
		t.Fatalf("an edit cleared the mark: %q", got)
	}
	if got := serverOwnedPurposeType("normal_spend", friendEMIPurposeType); got != "normal_spend" {
		t.Fatalf("an edit set the mark: %q", got)
	}
	if got := serverOwnedPurposeType("", friendEMIPurposeType); got != "" {
		t.Fatalf("a new entry was given the mark: %q", got)
	}
	if got := serverOwnedPurposeType("normal_spend", "investment"); got != "investment" {
		t.Fatalf("an ordinary purpose change was blocked: %q", got)
	}

	f := newEMIPayerFixture(t)
	f.addPayer(t, nil)
	f.bill(t, "2026-08-10")
	var entry models.Entry
	if err := database.DB.Where("user_id = ?", f.owner.ID).First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	updated := performJSONRequest[models.Entry](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/entries/%d", entry.ID), f.ownerToken,
		map[string]any{"notes": "Rahul's phone", "purpose_type": "normal_spend"}, http.StatusOK,
	)
	if updated.PurposeType != friendEMIPurposeType || updated.Notes != "Rahul's phone" {
		t.Fatalf("after an edit: purpose %q, notes %q", updated.PurposeType, updated.Notes)
	}
}

// --- request, accept, decline ----------------------------------------------

func TestFriendEMIRequestIsSentAndAccepted(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	payerID := created.Payer.ID

	if created.Payer.CounterpartyUserID == nil || *created.Payer.CounterpartyUserID != f.rahul.ID {
		t.Fatalf("the friend's account should be recognised, got %#v", created.Payer.CounterpartyUserID)
	}
	if created.Payer.Reach != emiReachNotAccepted {
		t.Fatalf("reach before accepting = %q", created.Payer.Reach)
	}

	requests := emiNotifications(t, f.rahul.ID, emiNotificationRequest)
	if len(requests) != 1 {
		t.Fatalf("expected one request, got %d", len(requests))
	}
	request := requests[0]
	if request.Amount == nil || *request.Amount != rupees(5000) || request.DueDate == nil || *request.DueDate != "2026-08-10" {
		t.Fatalf("the request should carry the amount and first date: %#v", request)
	}
	if !strings.Contains(request.Body, "₹5,000 a month for 12 months") {
		t.Fatalf("request body = %q", request.Body)
	}

	// Saving the payer again must not ask twice.
	performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
		map[string]any{"friend_id": f.friend.ID}, http.StatusOK,
	)
	if got := len(emiNotifications(t, f.rahul.ID, emiNotificationRequest)); got != 1 {
		t.Fatalf("re-saving the payer sent %d requests", got)
	}

	list := performJSONRequest[struct {
		Requests []emiRequestView `json:"requests"`
	}](t, f.router, http.MethodGet, "/v1/split/emi-requests", f.rahulToken, nil, http.StatusOK)
	if len(list.Requests) != 1 || list.Requests[0].ID != payerID || list.Requests[0].Status != models.EMIPayerPending {
		t.Fatalf("the payer's list = %#v", list.Requests)
	}

	// The friend sees the title, amounts, dates and who it is from — and
	// nothing of the owner's card.
	raw := performJSONRequest[map[string]any](
		t, f.router, http.MethodGet, fmt.Sprintf("/v1/split/emi-requests/%d", payerID), f.rahulToken, nil, http.StatusOK,
	)
	encoded, _ := json.Marshal(raw)
	for _, private := range []string{"account", "card", "limit", "principal", "plan_id", f.card.Name} {
		if strings.Contains(strings.ToLower(string(encoded)), strings.ToLower(private)) {
			t.Fatalf("the payer's view leaks %q: %s", private, encoded)
		}
	}
	if raw["owner_name"] == "" || raw["title"] != f.plan.Title {
		t.Fatalf("the payer's view should name the owner and the purchase: %s", encoded)
	}
	var viewed models.EMIPlanPayer
	database.DB.First(&viewed, payerID)
	if viewed.LastViewedAt == nil {
		t.Fatal("opening the request should stamp last_viewed_at")
	}

	// Nobody else can see or answer it.
	_, strangerToken := createPaidBillingTestUserSession(t)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodGet, fmt.Sprintf("/v1/split/emi-requests/%d", payerID), strangerToken, nil, http.StatusNotFound,
	)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/accept", payerID), strangerToken, nil, http.StatusNotFound,
	)

	accepted := f.accept(t, payerID)
	if accepted.Status != models.EMIPayerAccepted || accepted.OwnerFriendID == 0 {
		t.Fatalf("after accepting: %#v", accepted)
	}
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/accept", payerID), f.rahulToken, nil, http.StatusConflict,
	)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", payerID), f.rahulToken, nil, http.StatusConflict,
	)

	// Accepting answers the request, tells the owner, and puts the friend in
	// the group with a row of their own for the owner.
	var answered models.Notification
	database.DB.First(&answered, request.ID)
	if answered.ResolvedAt == nil {
		t.Fatal("the request should be resolved once answered")
	}
	if got := emiNotifications(t, f.owner.ID, emiNotificationAccepted); len(got) != 1 {
		t.Fatalf("the owner should be told once, got %d", len(got))
	}
	if got := countRows(t, &models.SplitGroupUserMember{}, "group_id = ? AND user_id = ? AND status = ?",
		created.Payer.GroupID, f.rahul.ID, "active"); got != 1 {
		t.Fatalf("the payer should be an active member of the group, got %d", got)
	}
	if plan := f.ownerPlan(t); plan.Payer.Status != models.EMIPayerAccepted || plan.Payer.Reach != emiReachNotificationsOff {
		t.Fatalf("owner's view after accept: status %q reach %q", plan.Payer.Status, plan.Payer.Reach)
	}
}

func TestFriendEMIDeclineStopsEverythingToTheFriend(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)

	declined := performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", created.Payer.ID), f.rahulToken,
		nil, http.StatusOK,
	)
	if declined.Status != models.EMIPayerDeclined {
		t.Fatalf("status = %q", declined.Status)
	}
	if got := emiNotifications(t, f.owner.ID, emiNotificationDeclined); len(got) != 1 {
		t.Fatalf("the owner should be told, got %d", len(got))
	}
	if plan := f.ownerPlan(t); plan.Payer.Reach != emiReachDeclined {
		t.Fatalf("reach = %q", plan.Payer.Reach)
	}

	// Months go by. Nothing more reaches the friend, and the owner is not
	// nagged to nudge somebody who said it is not theirs.
	before := len(emiNotifications(t, f.rahul.ID, "split.emi."))
	for _, day := range []string{"2026-08-07", "2026-08-10", "2026-08-13", "2026-08-20"} {
		f.bill(t, day)
		if _, err := syncEMIPayerReminders(emiTestTime(day, 10)); err != nil {
			t.Fatal(err)
		}
	}
	if after := len(emiNotifications(t, f.rahul.ID, "split.emi.")); after != before {
		t.Fatalf("a friend who declined received %d more notifications", after-before)
	}
	if got := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested); len(got) != 0 {
		t.Fatalf("the owner got %d nudge suggestions for a declined payer", len(got))
	}
	// Not in the friend's list any more.
	list := performJSONRequest[struct {
		Requests []emiRequestView `json:"requests"`
	}](t, f.router, http.MethodGet, "/v1/split/emi-requests", f.rahulToken, nil, http.StatusOK)
	if len(list.Requests) != 0 {
		t.Fatalf("a declined request is still listed: %#v", list.Requests)
	}
}

// A friend who is not on Finnri: the owner still gets the record and a link
// to send. When the friend joins by it, the request reaches them — joining the
// group is not agreeing to pay.
func TestFriendEMIForSomebodyNotOnFinnriYet(t *testing.T) {
	f := newEMIPayerFixture(t)
	stranger := performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken,
		map[string]any{"name": "Meera", "phone": "+91 98111 22334"}, http.StatusCreated,
	)
	created := performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
		map[string]any{"friend_id": stranger.ID}, http.StatusCreated,
	)
	if created.Payer.CounterpartyUserID != nil || created.Payer.Reach != emiReachNotOnFinnri {
		t.Fatalf("payer = %#v", created.Payer)
	}
	if created.Payer.InviteDeepLink == "" {
		t.Fatal("the owner needs an invite link to send")
	}

	// Dues still build for the owner's record, and the owner is offered the
	// nudge at once — the first reminder would have gone today.
	f.bill(t, "2026-08-10")
	if _, err := syncEMIPayerReminders(emiTestTime("2026-08-10", 10)); err != nil {
		t.Fatal(err)
	}
	nudges := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested)
	if len(nudges) != 1 || !strings.Contains(nudges[0].Title, "not on Finnri") {
		t.Fatalf("nudge suggestions = %#v", nudges)
	}

	// Meera signs up with that number and joins through the link.
	meera, meeraToken := createPaidBillingTestUserSession(t)
	phone := "+91 98111 22334"
	meera.Phone = &phone
	if err := database.DB.Save(&meera).Error; err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(created.Payer.InviteDeepLink, "finnri://invite/split/")
	performJSONRequest[splitGroupInviteAcceptResponse](
		t, f.router, http.MethodPost, "/v1/split/invites/"+token+"/accept", meeraToken, nil, http.StatusOK,
	)
	if got := emiNotifications(t, meera.ID, emiNotificationRequest); len(got) != 1 {
		t.Fatalf("joining should deliver the EMI request, got %d", len(got))
	}
	plan := f.ownerPlan(t)
	if plan.Payer.Status != models.EMIPayerPending || plan.Payer.CounterpartyUserID == nil || *plan.Payer.CounterpartyUserID != meera.ID {
		t.Fatalf("after joining: %#v", plan.Payer)
	}
}

// --- paying ----------------------------------------------------------------

// "I've paid" and "Mark received" are ordinary settlements: the other side
// gets the same Confirm / Deny as any settle-up, and the months follow.
func TestFriendEMIPaidAndReceivedAreSettlements(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	payerID := created.Payer.ID
	first := dueBySeq(t, created.Payer.Dues, 1)
	second := dueBySeq(t, created.Payer.Dues, 2)

	// Paying needs an accepted request.
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", first.ID), f.rahulToken, nil, http.StatusConflict,
	)
	f.accept(t, payerID)
	f.bill(t, "2026-09-10") // months 1 and 2

	// The friend says they paid month 1 by UPI.
	paid := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
		Request    emiRequestView         `json:"request"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", first.ID), f.rahulToken,
		map[string]any{"payment_mode": "upi"}, http.StatusCreated)
	settlement := paid.Settlement
	if settlement.Status != models.SplitSettlementPending || settlement.UserID != f.rahul.ID ||
		settlement.Direction != settlementDirectionUserPaidFriend || settlement.Amount != rupees(5000) ||
		settlement.GroupID == nil || *settlement.GroupID != created.Payer.GroupID ||
		settlement.CounterpartyUserID == nil || *settlement.CounterpartyUserID != f.owner.ID {
		t.Fatalf("unexpected settlement: %#v", settlement)
	}
	if got := dueBySeq(t, paid.Request.Dues, 1); got.State != emiDueClaimed || got.PendingAmount != rupees(5000) {
		t.Fatalf("month 1 for the friend = %#v", got)
	}
	// Tapping again must not pay it twice.
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", first.ID), f.rahulToken, nil, http.StatusConflict,
	)

	// The owner is asked through the existing settlement prompt, and the plan
	// shows what is waiting on them.
	if types := notificationTypesFor(t, f.owner.ID); !hasNotificationType(types, "split.settlement.recorded") {
		t.Fatalf("the owner should get the settlement prompt, got %#v", types)
	}
	if pending := pendingSettlementsFor(t, f.router, f.ownerToken); len(pending) != 1 || pending[0].ID != settlement.ID {
		t.Fatalf("decisions waiting on the owner = %#v", pending)
	}
	plan := f.ownerPlan(t)
	month := dueBySeq(t, plan.Payer.Dues, 1)
	if month.State != emiDueClaimed || month.PendingSettlement == nil || month.PendingSettlement.ID != settlement.ID ||
		!month.PendingSettlement.ViewerCanRespond || month.PendingSettlement.PaymentMode != "upi" {
		t.Fatalf("month 1 for the owner = %#v", month)
	}

	// Confirm, through the endpoint settlements already have.
	performJSONRequest[models.SplitSettlement](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/settlements/%d/confirm", settlement.ID), f.ownerToken, nil, http.StatusOK,
	)
	plan = f.ownerPlan(t)
	if month := dueBySeq(t, plan.Payer.Dues, 1); month.State != emiDuePaid || month.PaidAmount != rupees(5000) || month.PaidOn == "" {
		t.Fatalf("month 1 after confirming = %#v", month)
	}
	if plan.Payer.PaidAmount != rupees(5000) || plan.Payer.OwedAmount != rupees(5000) {
		t.Fatalf("totals after one month paid: paid %s owed %s", plan.Payer.PaidAmount, plan.Payer.OwedAmount)
	}

	// The owner marks month 2 received. Money the owner says they got needs
	// nobody's OK: the friend is told, not asked, and the month is paid.
	received := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
		Plan       cardEMIPlanResponse    `json:"plan"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", second.ID), f.ownerToken,
		map[string]any{"payment_mode": "cash"}, http.StatusCreated)
	if received.Settlement.Direction != settlementDirectionFriendPaidUser || received.Settlement.Status != models.SplitSettlementConfirmed ||
		received.Settlement.CounterpartyUserID == nil || *received.Settlement.CounterpartyUserID != f.rahul.ID {
		t.Fatalf("unexpected received settlement: %#v", received.Settlement)
	}
	if month := dueBySeq(t, received.Plan.Payer.Dues, 2); month.State != emiDuePaid || month.PaidAmount != rupees(5000) {
		t.Fatalf("month 2 after mark received = %#v", month)
	}
	if got := len(emiNotificationsOfType(t, f.rahul.ID, "split.settlement.received")); got != 1 {
		t.Fatalf("the friend should be told once, got %d notices", got)
	}
	// There is nothing for the friend to answer.
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/settlements/%d/deny", received.Settlement.ID), f.rahulToken, nil, http.StatusConflict,
	)

	// The group's own ledger agrees: nothing still owed.
	balances, err := buildSplitGroupBalances(database.DB, f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := balances[created.Payer.GroupID][f.friend.ID]; got != 0 {
		t.Fatalf("group balance = %s, want nothing owed", got)
	}

	// Nobody else can touch a month.
	_, strangerToken := createPaidBillingTestUserSession(t)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", second.ID), strangerToken, nil, http.StatusNotFound,
	)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", second.ID), strangerToken, nil, http.StatusNotFound,
	)
	// And the friend cannot mark their own month received.
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", second.ID), f.rahulToken, nil, http.StatusNotFound,
	)
}

// Payments close the oldest unpaid month first: a part payment leaves the rest
// of that month open, a lump sum closes several — including one made from the
// group's ordinary settle-up screen.
func TestFriendEMIPaymentsCloseTheOldestMonthFirst(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-10-10") // months 1 to 3
	third := dueBySeq(t, created.Payer.Dues, 3)

	// The owner marks each payment received, which is final on save.
	record := func(target uint, amount string) {
		t.Helper()
		response := performJSONRequest[struct {
			Settlement models.SplitSettlement `json:"settlement"`
		}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", target), f.ownerToken,
			map[string]any{"amount": amount}, http.StatusCreated)
		if response.Settlement.Status != models.SplitSettlementConfirmed {
			t.Fatalf("a payment the owner marks received is final, got %q", response.Settlement.Status)
		}
	}

	// ₹2,000 recorded against month 3 still goes to month 1.
	record(third.ID, "2000.00")
	plan := f.ownerPlan(t)
	if month := dueBySeq(t, plan.Payer.Dues, 1); emiDueCovered(month.State) || month.PaidAmount != rupees(2000) {
		t.Fatalf("month 1 after a part payment = %#v", month)
	}
	if month := dueBySeq(t, plan.Payer.Dues, 3); month.PaidAmount != 0 {
		t.Fatalf("month 3 should not be touched yet: %#v", month)
	}

	// A lump sum from the group's own settle-up: ₹9,000 closes month 1 (₹3,000
	// left), month 2 (₹5,000) and puts ₹1,000 on month 3.
	settlement := performJSONRequest[models.SplitSettlement](
		t, f.router, http.MethodPost, "/v1/split/settlements", f.ownerToken,
		map[string]any{
			"friend_id": f.friend.ID, "group_id": created.Payer.GroupID, "amount": "9000.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-10-12",
		}, http.StatusCreated,
	)
	// The receiver wrote it down, so there is nothing for the payer to confirm.
	if settlement.Status != models.SplitSettlementConfirmed {
		t.Fatalf("a receiver's own record should be confirmed on creation, got %q", settlement.Status)
	}
	plan = f.ownerPlan(t)
	for seq, wantPaid := range map[int]models.Money{1: rupees(5000), 2: rupees(5000), 3: rupees(1000), 4: 0} {
		month := dueBySeq(t, plan.Payer.Dues, seq)
		if month.PaidAmount != wantPaid {
			t.Fatalf("month %d paid = %s, want %s", seq, month.PaidAmount, wantPaid)
		}
		if (month.State == emiDuePaid) != (wantPaid == rupees(5000)) {
			t.Fatalf("month %d state = %q with %s paid", seq, month.State, month.PaidAmount)
		}
	}
	if plan.Payer.PaidAmount != rupees(11000) || plan.Payer.OwedAmount != rupees(4000) {
		t.Fatalf("totals: paid %s owed %s, want ₹11,000 and ₹4,000", plan.Payer.PaidAmount, plan.Payer.OwedAmount)
	}
}

// A due and its bill are written and removed together, from the plan. The
// ordinary bill editor must not change one on its own.
func TestFriendEMIBillCannotBeEditedOrDeletedAsAnOrdinaryBill(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.bill(t, "2026-08-10")
	var bill models.SplitBill
	if err := database.DB.Where("user_id = ?", f.owner.ID).First(&bill).Error; err != nil {
		t.Fatal(err)
	}

	performJSONRequest[map[string]any](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/split/bills/%d", bill.ID), f.ownerToken, nil, http.StatusConflict,
	)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/split/bills/%d", bill.ID), f.ownerToken,
		map[string]any{
			"group_id": created.Payer.GroupID, "title": "Phone", "total_amount": "1.00", "date": "2026-08-10",
			"participants": []map[string]any{{"friend_id": f.friend.ID, "share_amount": "1.00", "direction": splitDirectionFriendOwesUser}},
		}, http.StatusConflict,
	)
	var after models.SplitBill
	database.DB.First(&after, bill.ID)
	if after.TotalAmount != rupees(5000) {
		t.Fatalf("the bill changed to %s", after.TotalAmount)
	}
}

// --- reminders -------------------------------------------------------------

func TestEMIReminderStageForIsTheLatestStageReached(t *testing.T) {
	cases := []struct{ today, want string }{
		{"2026-08-06", ""},
		{"2026-08-07", models.EMIReminderDueSoon},
		{"2026-08-09", models.EMIReminderDueSoon},
		{"2026-08-10", models.EMIReminderDue},
		{"2026-08-12", models.EMIReminderDue},
		{"2026-08-13", models.EMIReminderOverdue1},
		{"2026-08-20", models.EMIReminderOverdue2},
		{"2026-08-27", models.EMIReminderOverdue3},
		{"2026-09-03", models.EMIReminderOverdue4},
		{"2026-09-10", models.EMIReminderOverdue5},
		{"2027-01-01", models.EMIReminderOverdue5},
	}
	for _, tc := range cases {
		if got := emiReminderStageFor("2026-08-10", tc.today); got != tc.want {
			t.Errorf("stage on %s = %q, want %q", tc.today, got, tc.want)
		}
	}
	if len(emiReminderSchedule) != 7 {
		t.Fatalf("the cap is 7 reminders per instalment, the schedule has %d", len(emiReminderSchedule))
	}
	for _, step := range emiReminderSchedule {
		found := false
		for _, allowed := range models.EMIPayerReminderStages {
			found = found || allowed == step.stage
		}
		if !found {
			t.Errorf("stage %q is not in the list the database CHECK is built from", step.stage)
		}
	}
}

func TestEMIQuietHoursAreNinePMToNineAMIndia(t *testing.T) {
	for hour, quiet := range map[int]bool{0: true, 8: true, 9: false, 12: false, 20: false, 21: true, 23: true} {
		if got := emiQuietHours(emiTestTime("2026-08-10", hour)); got != quiet {
			t.Errorf("%02d:00 India quiet = %v, want %v", hour, got, quiet)
		}
	}
	// The same instant, asked from a server running in UTC.
	if !emiQuietHours(time.Date(2026, 8, 10, 16, 0, 0, 0, time.UTC)) { // 21:30 IST
		t.Error("16:00 UTC is 21:30 in India and should be quiet")
	}
}

func TestEMIPayByDateIsOnOrAfterTheInstalment(t *testing.T) {
	cases := []struct {
		installment string
		day         int
		want        string
	}{
		{"2026-08-10", 10, "2026-08-10"},
		{"2026-08-10", 25, "2026-08-25"},
		{"2026-08-10", 5, "2026-09-05"},  // earlier in the month: the next one
		{"2026-02-28", 31, "2026-02-28"}, // clamped to the month
		{"2026-12-28", 3, "2027-01-03"},  // across the year
	}
	for _, tc := range cases {
		if got := emiPayByDate(tc.installment, tc.day); got != tc.want {
			t.Errorf("pay by for %s on day %d = %s, want %s", tc.installment, tc.day, got, tc.want)
		}
	}
}

// The whole schedule for one instalment: three days before, the day, three
// days after, then weekly four times. Seven, then silence. Never in quiet
// hours, never twice, and only one nudge suggestion to the owner.
func TestFriendEMIRemindersFollowTheStagesAndStopAtTheCap(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	first := dueBySeq(t, created.Payer.Dues, 1)

	// Only the first month is of interest here: push every later month's
	// pay-by date out of the window this test walks.
	if err := database.DB.Model(&models.EMIPayerDue{}).
		Where("payer_id = ? AND seq > 1", created.Payer.ID).
		Update("pay_by", "2030-01-10").Error; err != nil {
		t.Fatal(err)
	}

	monthOne := func(types ...string) []models.Notification {
		t.Helper()
		var notifications []models.Notification
		if err := database.DB.Where("user_id = ? AND type IN ? AND action_url = ?", f.rahul.ID, types,
			emiDueActionURL(created.Payer.ID, first.ID)).Order("id").Find(&notifications).Error; err != nil {
			t.Fatal(err)
		}
		return notifications
	}
	all := []string{emiNotificationDueSoon, emiNotificationDue, emiNotificationOverdue}
	tick := func(day string, hour int) {
		t.Helper()
		f.bill(t, day)
		if _, err := syncEMIPayerReminders(emiTestTime(day, hour)); err != nil {
			t.Fatalf("tick %s %02d:00: %v", day, hour, err)
		}
	}

	// Nothing before the first stage; nothing in quiet hours on its day.
	tick("2026-08-06", 12)
	tick("2026-08-07", 8)
	tick("2026-08-07", 22)
	if got := monthOne(all...); len(got) != 0 {
		t.Fatalf("sent %d reminders early or in quiet hours", len(got))
	}

	// Three days before: "due on 10 Aug", with the amount and the date.
	tick("2026-08-07", 10)
	tick("2026-08-07", 10) // the same minute again
	tick("2026-08-08", 10)
	tick("2026-08-09", 15)
	soon := monthOne(emiNotificationDueSoon)
	if len(soon) != 1 || len(monthOne(all...)) != 1 {
		t.Fatalf("expected exactly one due-soon reminder, got %d of %d", len(soon), len(monthOne(all...)))
	}
	if soon[0].Amount == nil || *soon[0].Amount != rupees(5000) || soon[0].DueDate == nil || *soon[0].DueDate != "2026-08-10" {
		t.Fatalf("a reminder carries its amount and date: %#v", soon[0])
	}
	if !strings.Contains(soon[0].Title, "EMI 1 of 12") || !strings.Contains(soon[0].Body, "₹5,000") {
		t.Fatalf("due-soon copy: %q / %q", soon[0].Title, soon[0].Body)
	}

	// The day, then every later stage, each once.
	tick("2026-08-10", 9)
	tick("2026-08-11", 9)
	if got := monthOne(emiNotificationDue); len(got) != 1 {
		t.Fatalf("expected one due-today reminder, got %d", len(got))
	}
	for index, day := range []string{"2026-08-13", "2026-08-20", "2026-08-27", "2026-09-03", "2026-09-10"} {
		tick(day, 11)
		tick(day, 19)
		if got := monthOne(emiNotificationOverdue); len(got) != index+1 {
			t.Fatalf("after %s: %d overdue reminders, want %d", day, len(got), index+1)
		}
	}
	overdue := monthOne(emiNotificationOverdue)
	if !strings.Contains(overdue[0].Body, "Overdue by 3 days") {
		t.Fatalf("overdue copy: %q", overdue[0].Body)
	}

	// The cap: seven, then nothing however long it stays unpaid.
	for _, day := range []string{"2026-09-17", "2026-09-24", "2026-10-30", "2026-12-25"} {
		tick(day, 12)
	}
	if got := monthOne(all...); len(got) != 7 {
		t.Fatalf("one instalment sent %d reminders; the cap is 7", len(got))
	}
	if got := countRows(t, &models.EMIPayerReminder{}, "due_id = ? AND stage <> ?", first.ID, models.EMIReminderNudgeSuggested); got != 7 {
		t.Fatalf("reminder rows for the instalment = %d, want 7", got)
	}

	// The owner was offered the nudge once for this month, not every day.
	var nudges []models.Notification
	database.DB.Where("user_id = ? AND type = ? AND action_url = ?", f.owner.ID, emiNotificationNudgeSuggested,
		emiPlanDueActionURL(f.plan.ID, first.ID)).Find(&nudges)
	if len(nudges) != 1 {
		t.Fatalf("the owner got %d nudge suggestions for one month", len(nudges))
	}
	if nudges[0].Amount == nil || nudges[0].DueDate == nil || !strings.Contains(nudges[0].Body, "Nudge Rahul on WhatsApp?") {
		t.Fatalf("nudge suggestion: %#v", nudges[0])
	}

	// The owner's screen shows what was sent.
	month := dueBySeq(t, f.ownerPlan(t).Payer.Dues, 1)
	if month.RemindersSent != 7 || month.LastReminder == nil || month.LastReminder.Stage != models.EMIReminderOverdue5 ||
		month.LastReminder.Seen || month.NudgeSuggestedAt == nil {
		t.Fatalf("owner's view of month 1 = %#v", month)
	}
}

// Consent first: before the friend accepts, no monthly reminder reaches them,
// and the owner is told to chase it themselves.
func TestFriendEMIRemindsNobodyWhoHasNotAccepted(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)
	// The request went out when the payer was saved, on the real clock; put
	// it on the test's.
	f.setPayerClock(t, created.Payer.ID, "requested_at", emiTestTime("2026-08-06", 10))

	for _, day := range []string{"2026-08-07", "2026-08-10", "2026-08-13", "2026-08-20"} {
		f.bill(t, day)
		if _, err := syncEMIPayerReminders(emiTestTime(day, 10)); err != nil {
			t.Fatal(err)
		}
	}
	for _, notification := range emiNotifications(t, f.rahul.ID, "split.emi.") {
		if notification.Type != emiNotificationRequest {
			t.Fatalf("a friend who has not accepted was sent %q", notification.Type)
		}
	}
	// The request itself: once at the start, once more after three days,
	// then never again.
	if got := emiNotifications(t, f.rahul.ID, emiNotificationRequest); len(got) != 2 {
		t.Fatalf("expected the request and one follow-up, got %d", len(got))
	}
	var payer models.EMIPlanPayer
	database.DB.First(&payer, created.Payer.ID)
	if payer.RequestRemindedAt == nil {
		t.Fatal("the follow-up should be recorded")
	}

	nudges := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested)
	if len(nudges) != 1 || !strings.Contains(nudges[0].Title, "has not accepted") {
		t.Fatalf("nudge suggestions = %#v", nudges)
	}
}

// D5: a reminder that sat unseen for 48 hours suggests a WhatsApp nudge to the
// owner. One the friend opened does not.
func TestFriendEMISuggestsANudgeWhenTheReminderIsNotSeen(t *testing.T) {
	for _, seen := range []string{"unseen", "read", "opened the screen"} {
		t.Run(seen, func(t *testing.T) {
			f := newEMIPayerFixture(t)
			f.giveRahulAPhone(t)
			created := f.addPayer(t, map[string]any{"pay_by_day": 20})
			f.accept(t, created.Payer.ID)

			sentAt := emiTestTime("2026-08-17", 10) // three days before the 20th
			// Accepting opened the screen, on the real clock; put that before
			// the reminder, on the test's.
			f.setPayerClock(t, created.Payer.ID, "last_viewed_at", sentAt.Add(-24*time.Hour))
			if _, err := syncEMIPayerReminders(sentAt); err != nil {
				t.Fatal(err)
			}
			reminders := emiNotifications(t, f.rahul.ID, emiNotificationDueSoon)
			if len(reminders) != 1 {
				t.Fatalf("expected the due-soon reminder, got %d", len(reminders))
			}
			// SQLite keeps the time the row was written, not the test's clock.
			if err := database.DB.Model(&models.EMIPayerReminder{}).Where("notification_id = ?", reminders[0].ID).
				Update("created_at", sentAt.UTC()).Error; err != nil {
				t.Fatal(err)
			}
			switch seen {
			case "read":
				database.DB.Model(&models.Notification{}).Where("id = ?", reminders[0].ID).Update("read_at", sentAt.Add(time.Hour).UTC())
			case "opened the screen":
				f.setPayerClock(t, created.Payer.ID, "last_viewed_at", sentAt.Add(time.Hour))
			}

			// 47 hours on: too soon either way.
			if _, err := syncEMIPayerReminders(sentAt.Add(47 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested); len(got) != 0 {
				t.Fatalf("suggested a nudge after 47 hours: %d", len(got))
			}
			// 49 hours on, still before the pay-by date.
			if _, err := syncEMIPayerReminders(sentAt.Add(49 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			nudges := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested)
			if seen == "unseen" {
				if len(nudges) != 1 || !strings.Contains(nudges[0].Title, "hasn't seen the reminder") {
					t.Fatalf("expected the unseen nudge, got %#v", nudges)
				}
			} else if len(nudges) != 0 {
				t.Fatalf("suggested a nudge for a reminder that was %s", seen)
			}

			month := dueBySeq(t, f.ownerPlan(t).Payer.Dues, 1)
			if month.LastReminder == nil || month.LastReminder.Seen != (seen != "unseen") {
				t.Fatalf("seen state on the owner's screen = %#v", month.LastReminder)
			}
		})
	}
}

// Reminders stop the moment the month is paid — or said to be — and the rows
// clear themselves. A denied payment reopens the month and they resume.
func TestFriendEMIRemindersStopWhenTheMonthIsPaid(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	first := dueBySeq(t, created.Payer.Dues, 1)
	database.DB.Model(&models.EMIPayerDue{}).Where("payer_id = ? AND seq > 1", created.Payer.ID).Update("pay_by", "2030-01-10")

	f.bill(t, "2026-08-10")
	for _, day := range []string{"2026-08-07", "2026-08-10", "2026-08-13"} {
		if _, err := syncEMIPayerReminders(emiTestTime(day, 10)); err != nil {
			t.Fatal(err)
		}
	}
	unresolved := func(userID uint) int64 {
		return countRows(t, &models.Notification{},
			"user_id = ? AND type LIKE ? AND type <> ? AND type <> ? AND resolved_at IS NULL",
			userID, "split.emi.%", emiNotificationAccepted, emiNotificationRequest)
	}
	if unresolved(f.rahul.ID) != 3 || unresolved(f.owner.ID) != 1 {
		t.Fatalf("before paying: %d open for the friend, %d for the owner", unresolved(f.rahul.ID), unresolved(f.owner.ID))
	}

	paid := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/paid", first.ID), f.rahulToken, nil, http.StatusCreated)
	if unresolved(f.rahul.ID) != 0 || unresolved(f.owner.ID) != 0 {
		t.Fatalf("after paying: %d still open for the friend, %d for the owner", unresolved(f.rahul.ID), unresolved(f.owner.ID))
	}
	sentBefore := countRows(t, &models.EMIPayerReminder{}, "due_id = ?", first.ID)
	if _, err := syncEMIPayerReminders(emiTestTime("2026-08-20", 10)); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, &models.EMIPayerReminder{}, "due_id = ?", first.ID); got != sentBefore {
		t.Fatal("a month waiting on Confirm was reminded again")
	}

	// Denied: unpaid again, and the next stage goes out.
	performJSONRequest[models.SplitSettlement](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/settlements/%d/deny", paid.Settlement.ID), f.ownerToken, nil, http.StatusOK,
	)
	if _, err := syncEMIPayerReminders(emiTestTime("2026-08-27", 10)); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, &models.EMIPayerReminder{}, "due_id = ? AND stage = ?", first.ID, models.EMIReminderOverdue3); got != 1 {
		t.Fatal("reminders should resume from the overdue stage after a denial")
	}
	// Only the one stage that fits the day — not the one that went by while
	// the payment was waiting.
	if got := countRows(t, &models.EMIPayerReminder{}, "due_id = ? AND stage = ?", first.ID, models.EMIReminderOverdue2); got != 0 {
		t.Fatal("a stage that passed while the month was claimed was sent late")
	}
}

// He can stop it: no more reminders for the plan, and the owner is told and
// offered the nudge instead.
func TestFriendEMIMutingStopsRemindersAndTellsTheOwner(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.giveRahulAPhone(t)
	created := f.addPayer(t, nil)

	// Not before accepting.
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/mute", created.Payer.ID), f.rahulToken, nil, http.StatusConflict,
	)
	f.accept(t, created.Payer.ID)
	muted := performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/mute", created.Payer.ID), f.rahulToken, nil, http.StatusOK,
	)
	if !muted.RemindersMuted {
		t.Fatal("reminders should be muted")
	}
	stopped := emiNotifications(t, f.owner.ID, emiNotificationStopped)
	if len(stopped) != 1 || !strings.Contains(stopped[0].Title, "turned off EMI reminders") {
		t.Fatalf("the owner should be told once, got %#v", stopped)
	}

	f.bill(t, "2026-08-10")
	for _, day := range []string{"2026-08-07", "2026-08-10", "2026-08-13"} {
		if _, err := syncEMIPayerReminders(emiTestTime(day, 10)); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{emiNotificationDueSoon, emiNotificationDue, emiNotificationOverdue} {
		if got := emiNotifications(t, f.rahul.ID, kind); len(got) != 0 {
			t.Fatalf("a muted payer was sent %d %s reminders", len(got), kind)
		}
	}
	if plan := f.ownerPlan(t); plan.Payer.Reach != emiReachRemindersOff {
		t.Fatalf("reach = %q", plan.Payer.Reach)
	}
	if got := emiNotifications(t, f.owner.ID, emiNotificationNudgeSuggested); len(got) == 0 {
		t.Fatal("the owner should be offered the nudge when reminders are off")
	}

	// And back on.
	unmuted := performJSONRequest[emiRequestView](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/mute", created.Payer.ID), f.rahulToken,
		map[string]any{"muted": false}, http.StatusOK,
	)
	if unmuted.RemindersMuted {
		t.Fatal("reminders should be back on")
	}
}

// The owner's own nudge is recorded, and stops Finnri suggesting one.
func TestFriendEMINudgedIsRecordedAndStopsTheSuggestion(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil) // no phone registered: unreachable
	f.accept(t, created.Payer.ID)
	first := dueBySeq(t, created.Payer.Dues, 1)
	second := dueBySeq(t, created.Payer.Dues, 2)
	f.bill(t, "2026-09-10")

	// The owner nudges about month 1 before Finnri suggests it.
	nudged := performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/nudged", first.ID), f.ownerToken, nil, http.StatusOK,
	)
	if month := dueBySeq(t, nudged.Payer.Dues, 1); month.NudgedAt == nil {
		t.Fatal("the nudge should be recorded on the month")
	}
	if _, err := syncEMIPayerReminders(emiTestTime("2026-09-10", 10)); err != nil {
		t.Fatal(err)
	}
	var suggestions []models.Notification
	database.DB.Where("user_id = ? AND type = ?", f.owner.ID, emiNotificationNudgeSuggested).Find(&suggestions)
	if len(suggestions) != 1 || suggestions[0].ActionURL != emiPlanDueActionURL(f.plan.ID, second.ID) {
		t.Fatalf("expected a suggestion for month 2 only, got %#v", suggestions)
	}

	// Acting on the suggestion clears it.
	performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/nudged", second.ID), f.ownerToken, nil, http.StatusOK,
	)
	var cleared models.Notification
	database.DB.First(&cleared, suggestions[0].ID)
	if cleared.ResolvedAt == nil {
		t.Fatal("the suggestion should be resolved once the owner has nudged")
	}
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/nudged", second.ID), f.rahulToken, nil, http.StatusNotFound,
	)
}

// --- removing, merging, deleting -------------------------------------------

func TestFriendEMIRemovingThePayerKeepsPastMonths(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-08-10")

	removed := performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK,
	)
	if removed.Payer.Status != models.EMIPayerEnded || len(removed.Payer.Dues) != 1 || !removed.Payer.Dues[0].Billed {
		t.Fatalf("after removing: %#v", removed.Payer)
	}
	if got := emiNotifications(t, f.rahul.ID, emiNotificationStopped); len(got) != 1 {
		t.Fatalf("the friend should be told, got %d", len(got))
	}
	performJSONRequest[map[string]any](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusNotFound,
	)

	// Future months are the owner's own spending again.
	f.bill(t, "2026-09-10")
	var next models.Entry
	if err := database.DB.Where("user_id = ? AND date = ?", f.owner.ID, "2026-09-10").First(&next).Error; err != nil {
		t.Fatal(err)
	}
	if next.PurposeType != "" {
		t.Fatalf("a month after removal is still marked %q", next.PurposeType)
	}
	if got := countRows(t, &models.SplitBill{}, "user_id = ?", f.owner.ID); got != 1 {
		t.Fatalf("expected the one past bill to stay and no new one, got %d", got)
	}

	// Somebody else cannot take over a plan with months on record.
	other := performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken, map[string]any{"name": "Asha"}, http.StatusCreated,
	)
	performJSONRequest[map[string]any](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
		map[string]any{"friend_id": other.ID}, http.StatusConflict,
	)
	// Putting the same friend back asks them again.
	back := performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
		map[string]any{"friend_id": f.friend.ID}, http.StatusOK,
	)
	if back.Payer.Status != models.EMIPayerPending {
		t.Fatalf("a re-added payer should be asked again, got %q", back.Payer.Status)
	}
	if got := emiNotifications(t, f.rahul.ID, emiNotificationRequest); len(got) != 2 {
		t.Fatalf("expected a fresh request, got %d in all", len(got))
	}
}

func TestFriendEMIPayerInputIsValidated(t *testing.T) {
	f := newEMIPayerFixture(t)
	url := fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID)
	_, strangerToken := createPaidBillingTestUserSession(t)

	for name, body := range map[string]map[string]any{
		"no friend":          {},
		"unknown friend":     {"friend_id": 999999},
		"zero amount":        {"friend_id": f.friend.ID, "monthly_amount": "0"},
		"negative extra":     {"friend_id": f.friend.ID, "first_month_extra": "-1"},
		"pay-by day too big": {"friend_id": f.friend.ID, "pay_by_day": 32},
	} {
		response := performJSONRequest[map[string]any](t, f.router, http.MethodPut, url, f.ownerToken, body, http.StatusUnprocessableEntity)
		if response["error"] != "invalid_emi_payer" {
			t.Errorf("%s: %#v", name, response)
		}
	}
	// Somebody else's plan is not found, not forbidden.
	performJSONRequest[map[string]any](t, f.router, http.MethodPut, url, strangerToken,
		map[string]any{"friend_id": f.friend.ID}, http.StatusNotFound)
	if got := countRows(t, &models.EMIPlanPayer{}, "plan_id = ?", f.plan.ID); got != 0 {
		t.Fatalf("a rejected request left %d payers", got)
	}

	// Terms can be changed; months not yet billed follow, billed ones do not.
	f.addPayer(t, nil)
	f.bill(t, "2026-08-10")
	changed := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, url, f.ownerToken,
		map[string]any{"friend_id": f.friend.ID, "monthly_amount": "4800.00", "pay_by_day": 15}, http.StatusOK)
	if month := dueBySeq(t, changed.Payer.Dues, 1); month.Amount != rupees(5000) || month.PayBy != "2026-08-10" {
		t.Fatalf("a billed month was rewritten: %#v", month)
	}
	if month := dueBySeq(t, changed.Payer.Dues, 2); month.Amount != rupees(4800) || month.PayBy != "2026-09-15" {
		t.Fatalf("an unbilled month should follow the new terms: %#v", month)
	}
}

func TestFriendEMIMergeMovesThePayerToTheSurvivingFriend(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.bill(t, "2026-08-10")
	duplicate := performJSONRequest[models.SplitFriend](
		t, f.router, http.MethodPost, "/v1/split/friends", f.ownerToken, map[string]any{"name": "Rahul S"}, http.StatusCreated,
	)

	performJSONRequest[map[string]any](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/friends/%d/merge-into/%d", f.friend.ID, duplicate.ID), f.ownerToken,
		nil, http.StatusOK,
	)
	var payer models.EMIPlanPayer
	database.DB.First(&payer, created.Payer.ID)
	if payer.FriendID != duplicate.ID {
		t.Fatalf("the payer still names the merged-away row %d", payer.FriendID)
	}
	// The next month is billed to the surviving row.
	f.bill(t, "2026-09-10")
	if got := countRows(t, &models.SplitParticipant{}, "user_id = ? AND friend_id = ?", f.owner.ID, duplicate.ID); got != 2 {
		t.Fatalf("expected both months on the surviving friend, got %d", got)
	}
	if plan := f.ownerPlan(t); plan.Payer.FriendName != "Rahul S" || plan.Payer.OwedAmount != rupees(10000) {
		t.Fatalf("owner's view after the merge: %q owes %s", plan.Payer.FriendName, plan.Payer.OwedAmount)
	}
}

func TestFriendEMIStopsWhenTheFriendLeavesOrIsArchived(t *testing.T) {
	t.Run("the friend leaves the group", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		created := f.addPayer(t, nil)
		f.accept(t, created.Payer.ID)
		performJSONRequest[map[string]any](
			t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/groups/%d/leave", created.Payer.GroupID), f.rahulToken, nil, http.StatusOK,
		)
		plan := f.ownerPlan(t)
		if plan.Payer.Status != models.EMIPayerStopped || plan.Payer.Reach != emiReachStopped {
			t.Fatalf("after leaving: %q / %q", plan.Payer.Status, plan.Payer.Reach)
		}
		stopped := emiNotifications(t, f.owner.ID, emiNotificationStopped)
		if len(stopped) != 1 || !strings.Contains(stopped[0].Title, "left the EMI group") {
			t.Fatalf("the owner should be told: %#v", stopped)
		}
		f.bill(t, "2026-08-10")
		if got := countRows(t, &models.SplitBill{}, "user_id = ?", f.owner.ID); got != 0 {
			t.Fatal("a payer who left was still billed")
		}
	})

	t.Run("the friend archives the owner", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		created := f.addPayer(t, nil)
		accepted := f.accept(t, created.Payer.ID)
		performJSONRequest[map[string]any](
			t, f.router, http.MethodDelete, fmt.Sprintf("/v1/split/friends/%d", accepted.OwnerFriendID), f.rahulToken, nil, http.StatusOK,
		)
		if plan := f.ownerPlan(t); plan.Payer.Status != models.EMIPayerStopped {
			t.Fatalf("status = %q", plan.Payer.Status)
		}
		if got := emiNotifications(t, f.owner.ID, emiNotificationStopped); len(got) != 1 {
			t.Fatalf("the owner should be told, got %d", len(got))
		}
	})

	t.Run("the owner archives the friend", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		created := f.addPayer(t, nil)
		f.bill(t, "2026-08-10")
		performJSONRequest[map[string]any](
			t, f.router, http.MethodDelete, fmt.Sprintf("/v1/split/friends/%d", f.friend.ID), f.ownerToken, nil, http.StatusOK,
		)
		var payer models.EMIPlanPayer
		database.DB.First(&payer, created.Payer.ID)
		if payer.Status != models.EMIPayerEnded {
			t.Fatalf("status = %q", payer.Status)
		}
		if got := countRows(t, &models.EMIPayerDue{}, "payer_id = ?", payer.ID); got != 1 {
			t.Fatalf("only the billed month should remain, got %d dues", got)
		}
	})

	t.Run("the owner deletes the group", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		created := f.addPayer(t, nil)
		f.bill(t, "2026-08-10")
		performJSONRequest[map[string]any](
			t, f.router, http.MethodDelete, fmt.Sprintf("/v1/split/groups/%d", created.Payer.GroupID), f.ownerToken, nil, http.StatusOK,
		)
		// The bills went with the group, so no due may be left pointing at one.
		if got := countRows(t, &models.EMIPayerDue{}, "payer_id = ?", created.Payer.ID); got != 0 {
			t.Fatalf("%d dues outlived their bills", got)
		}
		var payer models.EMIPlanPayer
		database.DB.First(&payer, created.Payer.ID)
		if payer.Status != models.EMIPayerEnded {
			t.Fatalf("status = %q", payer.Status)
		}
		// The plan still opens, and the payer can be put back on a new group.
		back := performJSONRequest[cardEMIPlanResponse](
			t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
			map[string]any{"friend_id": f.friend.ID}, http.StatusOK,
		)
		if back.Payer.GroupID == created.Payer.GroupID || back.Payer.Status != models.EMIPayerPending {
			t.Fatalf("re-added on the deleted group: %#v", back.Payer)
		}
	})
}

// Deleting the plan: months nobody paid stop being owed, paid history stays
// in the group, and nothing of the payer is left behind.
func TestFriendEMIDeletingThePlanRemovesUnpaidMonths(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-10-10") // months 1 to 3
	first := dueBySeq(t, created.Payer.Dues, 1)

	// Month 1 paid in full, ₹2,000 against month 2, month 3 untouched.
	response := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", first.ID), f.ownerToken,
		map[string]any{"amount": "7000.00"}, http.StatusCreated)
	if response.Settlement.Status != models.SplitSettlementConfirmed {
		t.Fatalf("a month the owner marks received is final, got %q", response.Settlement.Status)
	}

	performJSONRequest[map[string]any](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d", f.plan.ID), f.ownerToken, nil, http.StatusOK,
	)
	for _, model := range []any{&models.EMIPlanPayer{}, &models.EMIPayerDue{}, &models.EMIPayerReminder{}} {
		if got := countRows(t, model, "1 = 1"); got != 0 {
			t.Fatalf("%T: %d rows left after deleting the plan", model, got)
		}
	}
	var bills []models.SplitBill
	database.DB.Where("user_id = ?", f.owner.ID).Order("date").Find(&bills)
	if len(bills) != 2 || bills[0].TotalAmount != rupees(5000) || bills[1].TotalAmount != rupees(2000) {
		t.Fatalf("expected the paid month and the paid part of the next to stay, got %#v", bills)
	}
	// What was owed and what was paid now cancel out: nothing is owed.
	balances, err := buildSplitGroupBalances(database.DB, f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := balances[created.Payer.GroupID][f.friend.ID]; got != 0 {
		t.Fatalf("after deleting the plan the friend still owes %s", got)
	}
	if got := emiNotifications(t, f.rahul.ID, emiNotificationStopped); len(got) != 1 {
		t.Fatalf("the friend should be told, got %d", len(got))
	}
}

// An app from before the choice sends no body, and its screen says the months
// to come are dropped. The dues for those months go with the instalments; what was already billed stays owed.
func TestFriendEMIForecloseDropsUnbilledMonthsOnly(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.bill(t, "2026-08-10")
	foreclosed := performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-plans/%d/foreclose", f.plan.ID), f.ownerToken, nil, http.StatusOK,
	)
	if len(foreclosed.Payer.Dues) != 1 || foreclosed.Payer.OwedAmount != rupees(5000) {
		t.Fatalf("after foreclosing: %#v", foreclosed.Payer)
	}
	if got := countRows(t, &models.EMIPayerDue{}, "payer_id = ?", created.Payer.ID); got != 1 {
		t.Fatalf("%d dues left, want the one billed month", got)
	}
}

func TestFriendEMIAccountDeletionClearsBothSides(t *testing.T) {
	t.Run("the owner's account", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		f.giveRahulAPhone(t)
		created := f.addPayer(t, nil)
		f.accept(t, created.Payer.ID)
		f.bill(t, "2026-08-10")
		if _, err := syncEMIPayerReminders(emiTestTime("2026-08-13", 10)); err != nil {
			t.Fatal(err)
		}
		if _, err := deleteUserData(database.DB, f.owner); err != nil {
			t.Fatalf("delete the owner: %v", err)
		}
		for _, model := range []any{&models.EMIPlanPayer{}, &models.EMIPayerDue{}, &models.EMIPayerReminder{}} {
			if got := countRows(t, model, "1 = 1"); got != 0 {
				t.Fatalf("%T: %d rows left after deleting the owner", model, got)
			}
		}
	})

	t.Run("the payer's account", func(t *testing.T) {
		f := newEMIPayerFixture(t)
		f.giveRahulAPhone(t)
		created := f.addPayer(t, nil)
		f.accept(t, created.Payer.ID)
		f.bill(t, "2026-08-10")
		if _, err := syncEMIPayerReminders(emiTestTime("2026-08-13", 10)); err != nil {
			t.Fatal(err)
		}
		if _, err := deleteUserData(database.DB, f.rahul); err != nil {
			t.Fatalf("delete the payer: %v", err)
		}
		// The owner is still owed the money and keeps the record; it just no
		// longer names an account.
		var payer models.EMIPlanPayer
		if err := database.DB.First(&payer, created.Payer.ID).Error; err != nil {
			t.Fatalf("the owner's record should survive: %v", err)
		}
		if payer.CounterpartyUserID != nil || payer.Status != models.EMIPayerPending {
			t.Fatalf("after the payer left Finnri: %#v", payer)
		}
		if got := countRows(t, &models.EMIPayerReminder{}, "notification_id IS NOT NULL AND notification_id NOT IN (?)",
			database.DB.Model(&models.Notification{}).Select("id")); got != 0 {
			t.Fatalf("%d reminders point at notifications that are gone", got)
		}
		plan := f.ownerPlan(t)
		if plan.Payer.Reach != emiReachNotOnFinnri || plan.Payer.OwedAmount != rupees(5000) {
			t.Fatalf("owner's view: reach %q owed %s", plan.Payer.Reach, plan.Payer.OwedAmount)
		}
	})
}

// Every type is on the Splits push channel and fits the 40-character column.
func TestFriendEMINotificationTypesAreSplitTypes(t *testing.T) {
	for _, kind := range []string{
		emiNotificationRequest, emiNotificationAccepted, emiNotificationDeclined,
		emiNotificationDueSoon, emiNotificationDue, emiNotificationOverdue,
		emiNotificationNudgeSuggested, emiNotificationStopped, emiNotificationChanged,
	} {
		if !strings.HasPrefix(kind, "split.emi.") || len(kind) > 40 {
			t.Errorf("type %q must be under split.emi. and at most 40 characters", kind)
		}
		if channel := pushChannelFor(map[string]any{"type": kind}); channel != pushChannelSplits {
			t.Errorf("type %q goes to channel %q, want %q", kind, channel, pushChannelSplits)
		}
	}
}

// --- found by review -------------------------------------------------------

// A recurring item copies its purpose onto every entry it logs, so it must
// not be a back door for the mark.
func TestFriendEMIPurposeCannotComeInThroughARecurringItem(t *testing.T) {
	var subscription models.Subscription
	subscriptionInput{Name: "Rent", PurposeType: friendEMIPurposeType}.apply(&subscription)
	if subscription.PurposeType == friendEMIPurposeType {
		t.Fatal("a recurring item was saved with the for_friend purpose")
	}
	if subscription.PurposeType != "normal_spend" {
		t.Fatalf("purpose = %q, want the ordinary default", subscription.PurposeType)
	}
}

// An already-billed instalment that becomes the friend's leaves any event it
// was filed under: an event's total is the owner's spending on that occasion.
func TestFriendEMIIncludeBilledTakesTheEntryOutOfItsEvent(t *testing.T) {
	f := newEMIPayerFixture(t)
	f.bill(t, "2026-08-10")
	if err := database.DB.Model(&models.Entry{}).Where("user_id = ?", f.owner.ID).
		Update("event_id", 77).Error; err != nil {
		t.Fatal(err)
	}
	f.addPayer(t, map[string]any{"include_billed": true})
	var entry models.Entry
	if err := database.DB.Where("user_id = ?", f.owner.ID).First(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if entry.PurposeType != friendEMIPurposeType || entry.EventID != nil {
		t.Fatalf("entry after include_billed: purpose %q, event %v", entry.PurposeType, entry.EventID)
	}
}

// A friend who declines takes no further months, so none may sit on the
// schedule looking owed. If the owner puts them back, months billed in the
// meantime are theirs only when the owner says so.
func TestFriendEMIMonthsBilledWhileDeclinedAreNotLeftHalfOwed(t *testing.T) {
	for _, includeBilled := range []bool{false, true} {
		t.Run(fmt.Sprintf("include_billed=%v", includeBilled), func(t *testing.T) {
			f := newEMIPayerFixture(t)
			created := f.addPayer(t, nil)
			performJSONRequest[emiRequestView](
				t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/emi-requests/%d/decline", created.Payer.ID), f.rahulToken,
				nil, http.StatusOK,
			)
			if got := countRows(t, &models.EMIPayerDue{}, "payer_id = ?", created.Payer.ID); got != 0 {
				t.Fatalf("a declined payer kept %d unbilled months on the schedule", got)
			}
			f.bill(t, "2026-09-10") // two months go by as the owner's own

			back := performJSONRequest[cardEMIPlanResponse](
				t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken,
				map[string]any{"friend_id": f.friend.ID, "include_billed": includeBilled}, http.StatusOK,
			)
			wantDues, wantOwed, wantMarked := 10, models.Money(0), int64(0)
			if includeBilled {
				wantDues, wantOwed, wantMarked = 12, rupees(10000), 2
			}
			if len(back.Payer.Dues) != wantDues || back.Payer.OwedAmount != wantOwed {
				t.Fatalf("after re-adding: %d dues, %s owed; want %d and %s", len(back.Payer.Dues), back.Payer.OwedAmount, wantDues, wantOwed)
			}
			for _, due := range back.Payer.Dues {
				if due.Seq <= 2 && !due.Billed {
					t.Fatalf("month %d is on the schedule without a bill", due.Seq)
				}
			}
			if got := countRows(t, &models.Entry{}, "user_id = ? AND purpose_type = ?", f.owner.ID, friendEMIPurposeType); got != wantMarked {
				t.Fatalf("%d entries marked for_friend, want %d", got, wantMarked)
			}
		})
	}
}

// Deleting the plan's group deletes what the friend owed. A month they never
// paid is then nobody's but the owner's, and must count as their spending
// again; a month they paid stays the friend's.
func TestFriendEMIDeletingTheGroupReturnsUnpaidMonthsToTheOwner(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)
	f.bill(t, "2026-09-10")
	first := dueBySeq(t, created.Payer.Dues, 1)
	response := performJSONRequest[struct {
		Settlement models.SplitSettlement `json:"settlement"`
	}](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-payer-dues/%d/received", first.ID), f.ownerToken, nil, http.StatusCreated)
	if response.Settlement.Status != models.SplitSettlementConfirmed {
		t.Fatalf("a month the owner marks received is final, got %q", response.Settlement.Status)
	}

	performJSONRequest[map[string]any](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/split/groups/%d", created.Payer.GroupID), f.ownerToken, nil, http.StatusOK,
	)
	purposes := map[string]string{}
	var entries []models.Entry
	database.DB.Where("user_id = ?", f.owner.ID).Find(&entries)
	for _, entry := range entries {
		purposes[entry.Date] = entry.PurposeType
	}
	if purposes["2026-08-10"] != friendEMIPurposeType || purposes["2026-09-10"] != "" {
		t.Fatalf("after deleting the group: paid month %q, unpaid month %q", purposes["2026-08-10"], purposes["2026-09-10"])
	}
}

// Removing the payer drops the months not yet billed. Whatever was still
// asking about those months has to be cleared first, while it can be found.
func TestFriendEMIRemovingThePayerClearsRemindersOfDroppedMonths(t *testing.T) {
	f := newEMIPayerFixture(t)
	created := f.addPayer(t, nil) // no phone: the owner is offered the nudge
	f.accept(t, created.Payer.ID)
	if _, err := syncEMIPayerReminders(emiTestTime("2026-08-07", 10)); err != nil {
		t.Fatal(err)
	}
	open := func() int64 {
		return countRows(t, &models.Notification{}, "type IN ? AND resolved_at IS NULL",
			[]string{emiNotificationDueSoon, emiNotificationNudgeSuggested})
	}
	if open() != 2 {
		t.Fatalf("expected a due-soon reminder and a nudge suggestion, got %d", open())
	}
	performJSONRequest[cardEMIPlanResponse](
		t, f.router, http.MethodDelete, fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK,
	)
	if open() != 0 {
		t.Fatalf("%d reminders still ask about a month that no longer exists", open())
	}
}

// Titles carry a name, and a name can be an email address. The notifications
// column is 140 characters; PostgreSQL refuses a longer one.
func TestFriendEMINotificationTitlesFitTheColumn(t *testing.T) {
	long := strings.Repeat("a", 130) + "@example.com has not accepted the EMI yet"
	if got := []rune(emiNotificationTitle(long)); len(got) != 140 {
		t.Fatalf("a long title was cut to %d characters, want 140", len(got))
	}
	if got := emiNotificationTitle("  Rahul accepted the EMI "); got != "Rahul accepted the EMI" {
		t.Fatalf("a short title changed: %q", got)
	}
}
