package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// mcGoal saves a goal straight to the database. Pinned goals are active.
func mcGoal(t *testing.T, userID uint, name string, pinned bool, status string) models.Goal {
	t.Helper()
	monthly := mcRupees(10000)
	goal := models.Goal{
		UserID: userID, Name: name, Kind: "trip", TargetAmount: mcRupees(120000), MonthlyAmount: &monthly,
		Status: status, Pinned: pinned,
	}
	if err := database.DB.Create(&goal).Error; err != nil {
		t.Fatal(err)
	}
	return goal
}

// mcMonthOf spreads total over count entries on the 5th to the 5th+count of
// the month.
func mcMonthOf(t *testing.T, userID uint, month, title string, count int, total float64, tweak ...func(*models.Entry)) {
	t.Helper()
	for index := 0; index < count; index++ {
		mcEntry(t, userID, fmt.Sprintf("%s-%02d", month, 5+index), title, total/float64(count), tweak...)
	}
}

func withType(kind string) func(*models.Entry) {
	return func(entry *models.Entry) { entry.Type = kind }
}

func withSource(source string) func(*models.Entry) {
	return func(entry *models.Entry) { entry.Source = source }
}

func TestIsDiscretionaryCategory(t *testing.T) {
	for category, want := range map[string]bool{
		"Food & Drinks": true, "Food": true, "Shopping": true, "Transport": true, "Entertainment": true, "Travel": true,
		"Misc": true, "Premium snacks": true,
		"Bills": false, "Rent": false, "House rent": false, "Utilities": false, "EMI": false, "Car loan": false,
		"Health": false, "Medical": false, "Education": false, "School fees": false, "Investment": false,
		"Savings": false, "Insurance": false, "Income tax": false, "Transfer": false, "Maid salary": false,
		"Family/Gifts": false, "": false, "Uncategorized": false,
	} {
		if got := isDiscretionaryCategory(category); got != want {
			t.Errorf("%q: got %v, want %v", category, got, want)
		}
	}
}

func TestMoneyCheckCategoryCreep(t *testing.T) {
	history := []string{"2026-08", "2026-09", "2026-10"}
	cases := []struct {
		name  string
		setup func(t *testing.T, u uint)
		want  []string
	}{
		{"food crept up 50%", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Groceries", 2, 4000)
			}
			mcMonthOf(t, u, "2026-11", "Dinner", 8, 6000)
		}, []string{"creep:food:2026-11"}},
		{"only two months of history", func(t *testing.T, u uint) {
			for _, month := range history[1:] {
				mcMonthOf(t, u, month, "Groceries", 2, 4000)
			}
			mcMonthOf(t, u, "2026-11", "Dinner", 8, 6000)
		}, nil},
		{"one big purchase is not creep", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Clothes", 2, 2000, withCategory("Shopping"))
			}
			mcEntry(t, u, "2026-11-04", "Clothes", 2000, withCategory("Shopping"))
			mcEntry(t, u, "2026-11-20", "New phone", 40000, withCategory("Shopping"))
		}, nil},
		{"rent and bills are never leaks", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Rent", 1, 15000, withCategory("Rent"))
				mcMonthOf(t, u, month, "Electricity", 2, 2000, withCategory("Bills"))
				mcMonthOf(t, u, month, "Medicines", 2, 1000, withCategory("Health"))
				mcMonthOf(t, u, month, "Tuition", 2, 3000, withCategory("Education"))
			}
			mcMonthOf(t, u, "2026-11", "Rent", 4, 25000, withCategory("Rent"))
			mcMonthOf(t, u, "2026-11", "Electricity", 4, 4000, withCategory("Bills"))
			mcMonthOf(t, u, "2026-11", "Medicines", 4, 5000, withCategory("Health"))
			mcMonthOf(t, u, "2026-11", "Tuition", 4, 9000, withCategory("Education"))
		}, nil},
		{"under ₹500 more is noise", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Movie", 2, 1000, withCategory("Entertainment"))
			}
			mcMonthOf(t, u, "2026-11", "Movie", 4, 1400, withCategory("Entertainment"))
		}, nil},
		{"under 20% more is noise", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Groceries", 4, 10000)
			}
			mcMonthOf(t, u, "2026-11", "Groceries", 6, 11500)
		}, nil},
		{"autopay rows and set-asides do not count", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Netflix", 1, 649, withCategory("Entertainment"), withSource(models.EntrySourceRecurring))
				mcMonthOf(t, u, month, "Movie", 2, 1000, withCategory("Entertainment"))
			}
			mcMonthOf(t, u, "2026-11", "Netflix", 4, 4000, withCategory("Entertainment"), withSource(models.EntrySourceRecurring))
			mcMonthOf(t, u, "2026-11", "Set aside", 4, 8000, withCategory("Entertainment"), withPurpose(savingsPurposeType))
			mcMonthOf(t, u, "2026-11", "Movie", 2, 1000, withCategory("Entertainment"))
		}, nil},
		{"a category used in one month has no usual", func(t *testing.T, u uint) {
			for _, month := range history {
				mcMonthOf(t, u, month, "Groceries", 2, 4000)
			}
			mcMonthOf(t, u, "2026-10", "Concert", 2, 1000, withCategory("Entertainment"))
			mcMonthOf(t, u, "2026-11", "Concert", 4, 5000, withCategory("Entertainment"))
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyCreep)
			if got, want := strings.Join(mcKeys(findings), ","), strings.Join(tc.want, ","); got != want {
				t.Fatalf("keys = %q, want %q", got, want)
			}
		})
	}
}

func TestMoneyCheckCreepFindingShapeAndGoalShare(t *testing.T) {
	useSmokeDatabase(t)
	user := moneyCheckTestUser(t)
	for _, month := range []string{"2026-08", "2026-09", "2026-10"} {
		mcMonthOf(t, user.ID, month, "Groceries", 2, 4000)
	}
	mcMonthOf(t, user.ID, "2026-11", "Dinner", 8, 6000)

	// No goal: no share, a pledge with no goal.
	findings := mcFindings(t, user.ID, checkMoneyCreep)
	if len(findings) != 1 || findings[0].GoalShare != nil || findings[0].Action["goal_id"] != nil {
		t.Fatalf("findings = %+v", findings)
	}

	goal := mcGoal(t, user.ID, "Goa trip", true, models.GoalStatusActive)
	findings = mcFindings(t, user.ID, checkMoneyCreep)
	finding := findings[0]
	if finding.Kind != moneyCheckKindCreep || finding.Severity != "warning" || finding.Amount != 2000 ||
		len(finding.EntryIDs) != 8 || !strings.HasSuffix(finding.Why, moneyCheckBasedOn) {
		t.Fatalf("finding = %+v", finding)
	}
	action := finding.Action
	if action["type"] != "pledge" || action["category"] != "Food" || action["usual"] != 4000.0 ||
		action["this_month"] != 6000.0 || action["suggested_amount"] != 2000.0 ||
		action["goal_id"] != goal.ID || action["goal_name"] != "Goa trip" {
		t.Fatalf("action = %+v", action)
	}
	// ₹2,000 of a ₹10,000 month.
	if finding.GoalShare == nil || *finding.GoalShare != (MoneyCheckGoalShare{GoalID: goal.ID, GoalName: "Goa trip", Percent: 20}) {
		t.Fatalf("share = %+v", finding.GoalShare)
	}
	if !strings.Contains(finding.Body, "20% of November's Goa trip amount") {
		t.Fatalf("body = %q", finding.Body)
	}

	// A paused pinned goal sizes nothing.
	database.DB.Model(&goal).Update("status", models.GoalStatusPaused)
	if findings := mcFindings(t, user.ID, checkMoneyCreep); findings[0].GoalShare != nil || findings[0].Action["goal_id"] != nil {
		t.Fatalf("paused goal: %+v", findings[0])
	}
}

func TestGoalShareRoundsAndCaps(t *testing.T) {
	goal := &leakGoal{goal: models.Goal{ID: 3, Name: "Bike"}, monthNeeded: mcRupees(300)}
	if share := goal.share(mcRupees(50)); share.Percent != 17 {
		t.Fatalf("share = %+v", share)
	}
	if share := goal.share(mcRupees(9000)); share.Percent != leakGoalShareCap {
		t.Fatalf("share = %+v", share)
	}
	var none *leakGoal
	if none.share(mcRupees(50)) != nil || (&leakGoal{monthNeeded: 0}).share(mcRupees(50)) != nil {
		t.Fatal("no goal or nothing needed: no share")
	}
}

func TestMoneyCheckRepeatSpends(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, u uint)
		want     []string
		category string
	}{
		{"chai twenty times", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-08", "Lunch", 2, 2000)
			mcMonthOf(t, u, "2026-09", "Lunch", 2, 2000)
			mcMonthOf(t, u, "2026-10", "Lunch", 2, 2000)
			mcMonthOf(t, u, "2026-11", "Chai", 20, 600)
		}, []string{"repeat:chai:2026-11"}, "Food"},
		{"by merchant, whatever the title", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-10", "Snacks", 1, 400, withCategory("Shopping"))
			for index := 0; index < 9; index++ {
				mcEntry(t, u, fmt.Sprintf("2026-11-%02d", index+3), fmt.Sprintf("Order %d", index), 90,
					withMerchant("Blinkit"), withCategory("Shopping"))
			}
		}, []string{"repeat:blinkit:2026-11"}, "Shopping"},
		{"the commute, milk and vegetables are routine", func(t *testing.T, u uint) {
			for index := 0; index < 20; index++ {
				day := fmt.Sprintf("2026-11-%02d", index+1)
				mcEntry(t, u, day, "Metro", 60, withCategory("Transport"))
				mcEntry(t, u, day, "Milk", 60, withCategory("Groceries"))
				mcEntry(t, u, day, "Rapido", 90, withMerchant("Rapido"), withCategory("Travel"))
			}
		}, nil, ""},
		{"seven times is not a habit yet", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-11", "Cigarettes", 7, 1400)
		}, nil, ""},
		{"over ₹300 each is not small", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-11", "Lunch", 10, 3500)
		}, nil, ""},
		{"eight parking slips are noise", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-11", "Parking", 8, 160, withCategory("Transport"))
		}, nil, ""},
		{"bills and rent-like categories never", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-11", "Recharge", 10, 1000, withCategory("Bills"))
			mcMonthOf(t, u, "2026-11", "Milk", 20, 1200, withCategory("Household rent"))
			mcMonthOf(t, u, "2026-11", "Medicines", 10, 1500, withCategory("Health"))
		}, nil, ""},
		{"another month does not count", func(t *testing.T, u uint) {
			mcMonthOf(t, u, "2026-10", "Chai", 20, 600)
		}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyRepeats)
			if got, want := strings.Join(mcKeys(findings), ","), strings.Join(tc.want, ","); got != want {
				t.Fatalf("keys = %q, want %q", got, want)
			}
			if tc.category != "" && findings[0].Action["category"] != tc.category {
				t.Fatalf("action = %+v", findings[0].Action)
			}
		})
	}
}

func TestMoneyCheckRepeatFindingShape(t *testing.T) {
	useSmokeDatabase(t)
	user := moneyCheckTestUser(t)
	goal := mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	for _, month := range []string{"2026-08", "2026-09", "2026-10"} {
		mcMonthOf(t, user.ID, month, "Groceries", 2, 3000)
	}
	mcMonthOf(t, user.ID, "2026-11", "Chai", 20, 600)
	mcMonthOf(t, user.ID, "2026-11", "Groceries", 2, 3000)

	findings := mcFindings(t, user.ID, checkMoneyRepeats)
	if len(findings) != 1 {
		t.Fatalf("findings = %+v", findings)
	}
	finding := findings[0]
	if finding.Amount != 600 || finding.Title != "Chai: 20 times, ₹600 in November" || len(finding.EntryIDs) != 20 {
		t.Fatalf("finding = %+v", finding)
	}
	// Half of ₹600, on a Food usual of ₹3,000 and ₹3,600 this month.
	action := finding.Action
	if action["suggested_amount"] != 300.0 || action["usual"] != 3000.0 || action["this_month"] != 3600.0 ||
		action["goal_id"] != goal.ID {
		t.Fatalf("action = %+v", action)
	}
	if finding.GoalShare == nil || finding.GoalShare.Percent != 6 {
		t.Fatalf("share = %+v", finding.GoalShare)
	}
}

func mcPledge(t *testing.T, userID, goalID uint, category string, baseline, pledge float64, pledgedAt time.Time) models.Budget {
	t.Helper()
	base, amount := mcRupees(baseline), mcRupees(pledge)
	budget := models.Budget{
		UserID: userID, Name: category, Period: budgetPeriodMonthly, Category: category,
		LimitAmount: base - amount, Currency: "INR", AlertThresholdPercent: 80, Active: true,
		GoalID: &goalID, PledgeAmount: &amount, PledgeBaseline: &base, PledgedAt: &pledgedAt,
	}
	if err := database.DB.Create(&budget).Error; err != nil {
		t.Fatal(err)
	}
	return budget
}

func TestMoneyCheckFreedMoney(t *testing.T) {
	november := time.Date(2026, time.November, 2, 10, 0, 0, 0, indiaLocation())
	cases := []struct {
		name   string
		setup  func(t *testing.T, u uint) models.Budget
		amount float64
	}{
		{"came in under the usual", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcMonthOf(t, u, "2026-11", "Dinner", 3, 2700)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 1500},
		{"nothing logged is not money freed", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcMonthOf(t, u, "2026-11", "Petrol", 1, 1500, withCategory("Transport"))
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 0},
		{"over the usual frees nothing", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcMonthOf(t, u, "2026-11", "Dinner", 3, 4500)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 0},
		{"under ₹100 is noise", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcMonthOf(t, u, "2026-11", "Dinner", 3, 4150)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 0},
		{"pledged after the month", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcMonthOf(t, u, "2026-11", "Dinner", 3, 2700)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, moneyCheckTestNow)
		}, 0},
		{"archived goal", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", false, models.GoalStatusArchived)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 0},
		{"achieved goal", func(t *testing.T, u uint) models.Budget {
			goal := mcGoal(t, u, "Goa", false, models.GoalStatusAchieved)
			return mcPledge(t, u, goal.ID, "Food", 4200, 1000, november)
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			budget := tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyFreed)
			if tc.amount == 0 {
				if len(findings) != 0 {
					t.Fatalf("findings = %+v", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Key != fmt.Sprintf("freed:%d:2026-11", budget.ID) ||
				findings[0].Amount != tc.amount || findings[0].Action["type"] != "set_aside" ||
				findings[0].Action["goal_id"] != *budget.GoalID || findings[0].Action["amount"] != tc.amount {
				t.Fatalf("findings = %+v", findings)
			}
		})
	}
}

func TestMoneyCheckLeftOver(t *testing.T) {
	salary := func(t *testing.T, u uint, amount float64) {
		mcEntry(t, u, "2026-11-01", "Salary", amount, withType("income"), withCategory("Salary"))
	}
	cases := []struct {
		name   string
		setup  func(t *testing.T, u uint)
		amount float64
	}{
		{"salary less spent, set aside and invested", func(t *testing.T, u uint) {
			mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			salary(t, u, 50000)
			mcEntry(t, u, "2026-11-03", "Rent", 30000, withCategory("Bills"))
			mcEntry(t, u, "2026-11-04", "Set aside", 5000, withPurpose(savingsPurposeType))
			mcEntry(t, u, "2026-11-05", "SIP", 3000, withPurpose("investment"))
			mcEntry(t, u, "2026-11-06", "Card bill", 20000, withPurpose(cardPaymentPurposeType))
		}, 12000},
		{"no income logged", func(t *testing.T, u uint) {
			mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcEntry(t, u, "2026-11-03", "Dinner", 300)
		}, 0},
		{"a refund is not earned", func(t *testing.T, u uint) {
			mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			mcEntry(t, u, "2026-11-01", "Refund", 9000, withType("income"), withCategory("Refund"))
		}, 0},
		{"no active goal", func(t *testing.T, u uint) {
			mcGoal(t, u, "Goa", false, models.GoalStatusArchived)
			mcGoal(t, u, "Bike", false, models.GoalStatusAchieved)
			salary(t, u, 50000)
		}, 0},
		{"under ₹500", func(t *testing.T, u uint) {
			mcGoal(t, u, "Goa", true, models.GoalStatusActive)
			salary(t, u, 20000)
			mcEntry(t, u, "2026-11-03", "Rent", 19700, withCategory("Bills"))
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyLeftOver)
			if tc.amount == 0 {
				if len(findings) != 0 {
					t.Fatalf("findings = %+v", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Key != "leftover:2026-11" || findings[0].Amount != tc.amount ||
				findings[0].Severity != "info" || findings[0].Action["goal_name"] != "Goa" || findings[0].Action["amount"] != tc.amount {
				t.Fatalf("findings = %+v", findings)
			}
		})
	}
}

func TestGoalPledgesAndLeaksOverHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	goal := createTestGoal(t, router, token, map[string]any{"name": "Goa", "target_amount": 60000, "monthly_amount": 5000})
	// Food: ₹4,000, ₹4,000, ₹4,200, then ₹6,000 in November.
	mcMonthOf(t, user.ID, "2026-08", "Groceries", 2, 4000)
	mcMonthOf(t, user.ID, "2026-09", "Groceries", 2, 4000)
	mcMonthOf(t, user.ID, "2026-10", "Groceries", 2, 4200)
	mcMonthOf(t, user.ID, "2026-11", "Dinner", 8, 6000)
	mcEntry(t, user.ID, "2026-12-05", "Dinner", 300)
	mcMonthOf(t, user.ID, "2026-10", "Clothes", 1, 3000, withCategory("Shopping"))
	mcMonthOf(t, user.ID, "2026-11", "Clothes", 1, 3000, withCategory("Shopping"))
	goalPath := fmt.Sprintf("/v1/goals/%d", goal.ID)

	// The goal screen: no pledges yet, November's Food creep sized against Goa.
	detail := performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, goalPath, token, nil, http.StatusOK)
	if len(detail.Pledges) != 0 || len(detail.Leaks) != 1 || detail.Leaks[0].Key != "creep:food:2026-11" ||
		detail.Leaks[0].GoalShare == nil || detail.Leaks[0].GoalShare.Percent != 40 {
		t.Fatalf("detail = %+v", detail)
	}

	// Validation.
	for _, bad := range []struct {
		category string
		amount   float64
		field    string
	}{
		{"", 500, "category"},
		{"Food", 0, "pledge_amount"},
		{"Gadgets", 500, "category"}, // no history
		{"Food", 4200, "pledge_amount"},
	} {
		body := performJSONRequest[map[string]any](t, router, http.MethodPost, goalPath+"/pledges", token,
			map[string]any{"category": bad.category, "pledge_amount": bad.amount}, http.StatusUnprocessableEntity)
		if _, ok := body["fields"].(map[string]any)[bad.field]; !ok {
			t.Fatalf("%+v: %v", bad, body)
		}
	}
	_, otherToken := createBillingTestUserSession(t)
	performJSONRequest[map[string]any](t, router, http.MethodPost, goalPath+"/pledges", otherToken,
		map[string]any{"category": "Food", "pledge_amount": 500}, http.StatusNotFound)

	type pledgeResponse struct {
		Budget models.Budget `json:"budget"`
		Pledge GoalPledge    `json:"pledge"`
	}
	// No budget yet: one is made at the usual (median of Sep–Nov, ₹4,200) less ₹1,000.
	created := performJSONRequest[pledgeResponse](t, router, http.MethodPost, goalPath+"/pledges", token,
		map[string]any{"category": "Food", "pledge_amount": 1000}, http.StatusCreated)
	if created.Budget.Name != "Food" || created.Budget.LimitAmount != mcRupees(3200) || created.Budget.GoalID == nil ||
		*created.Budget.GoalID != goal.ID || *created.Budget.PledgeBaseline != mcRupees(4200) {
		t.Fatalf("budget = %+v", created.Budget)
	}
	if created.Pledge != (GoalPledge{BudgetID: created.Budget.ID, Category: "Food", PledgeAmount: mcRupees(1000),
		Baseline: mcRupees(4200), LimitAmount: mcRupees(3200), SpentThisMonth: mcRupees(300)}) {
		t.Fatalf("pledge = %+v", created.Pledge)
	}

	// An existing budget is lowered, never raised.
	high := models.Budget{UserID: user.ID, Name: "Clothes", Period: "monthly", Category: "Shopping",
		LimitAmount: mcRupees(5000), Currency: "INR", AlertThresholdPercent: 80, Active: true}
	if err := database.DB.Create(&high).Error; err != nil {
		t.Fatal(err)
	}
	lowered := performJSONRequest[pledgeResponse](t, router, http.MethodPost, goalPath+"/pledges", token,
		map[string]any{"category": "shopping", "pledge_amount": 500}, http.StatusCreated)
	if lowered.Budget.ID != high.ID || lowered.Budget.Name != "Clothes" || lowered.Budget.LimitAmount != mcRupees(2500) {
		t.Fatalf("lowered = %+v", lowered.Budget)
	}
	database.DB.Model(&high).Update("limit_amount", mcRupees(1000))
	kept := performJSONRequest[pledgeResponse](t, router, http.MethodPost, goalPath+"/pledges", token,
		map[string]any{"category": "Shopping", "pledge_amount": 200}, http.StatusCreated)
	// A new pledge for the same goal replaces the old one, so the limit
	// follows it: the usual ₹3,000 less ₹200.
	if kept.Budget.ID != high.ID || kept.Budget.LimitAmount != mcRupees(2800) || *kept.Budget.PledgeAmount != mcRupees(200) {
		t.Fatalf("kept = %+v", kept.Budget)
	}

	// Pledged in December: November's money is not "freed" by it.
	detail = performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, goalPath, token, nil, http.StatusOK)
	if len(detail.Pledges) != 2 || len(detail.Leaks) != 1 || detail.Leaks[0].Kind != moneyCheckKindCreep {
		t.Fatalf("detail = %+v", detail)
	}
	// A decided leak leaves the goal screen.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "creep:food:2026-11", "decision": "dismissed"}, http.StatusOK)
	detail = performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, goalPath, token, nil, http.StatusOK)
	if len(detail.Leaks) != 0 {
		t.Fatalf("leaks = %+v", detail.Leaks)
	}

	// Drop a pledge and keep the budget; drop one and delete it.
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("%s/pledges/%d?keep_budget=true", goalPath, high.ID), token, nil, http.StatusOK)
	var after models.Budget
	if err := database.DB.First(&after, high.ID).Error; err != nil || after.GoalID != nil || after.PledgeAmount != nil || after.PledgeBaseline != nil {
		t.Fatalf("kept budget = %+v, %v", after, err)
	}
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("%s/pledges/%d", goalPath, high.ID), token, nil, http.StatusNotFound)
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("%s/pledges/%d?keep_budget=false", goalPath, created.Budget.ID), otherToken, nil, http.StatusNotFound)
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("%s/pledges/%d?keep_budget=false", goalPath, created.Budget.ID), token, nil, http.StatusOK)
	var count int64
	database.DB.Model(&models.Budget{}).Where("id = ?", created.Budget.ID).Count(&count)
	if count != 0 {
		t.Fatal("keep_budget=false deletes the budget")
	}

	// The usual the user was shown starts the budget when it is lower than
	// today's baseline (which can include the month that crept up).
	again := performJSONRequest[pledgeResponse](t, router, http.MethodPost, goalPath+"/pledges", token,
		map[string]any{"category": "Food", "pledge_amount": 1000, "usual": 4000}, http.StatusCreated)
	if again.Budget.LimitAmount != mcRupees(3000) || *again.Budget.PledgeBaseline != mcRupees(4000) {
		t.Fatalf("budget from the shown usual = %+v", again.Budget)
	}

	// Deleting the goal keeps its pledge budgets as plain budgets.
	performJSONRequest[map[string]any](t, router, http.MethodDelete, goalPath, token, nil, http.StatusOK)
	var orphan models.Budget
	if err := database.DB.First(&orphan, again.Budget.ID).Error; err != nil || orphan.GoalID != nil || orphan.PledgeAmount != nil {
		t.Fatalf("budget after goal delete = %+v, %v", orphan, err)
	}
}

func TestMoneyCheckListsLeaksWithTheRest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	mcEntry(t, user.ID, "2026-11-01", "Salary", 50000, withType("income"), withCategory("Salary"))
	mcMonthOf(t, user.ID, "2026-11", "Chai", 20, 600)

	check := performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check", token, nil, http.StatusOK)
	if got := strings.Join(mcKeys(check.Findings), ","); got != "repeat:chai:2026-11,leftover:2026-11" {
		t.Fatalf("findings = %s", got)
	}
	if check.Checked[len(check.Checked)-1] != "leaks" {
		t.Fatalf("checked = %v", check.Checked)
	}
	// The server finds the snapshot by the month in the key.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "leftover:2026-11", "decision": "fixed"}, http.StatusOK)
	var saved models.MoneyCheckDecision
	if err := database.DB.Where("user_id = ? AND finding_key = ?", user.ID, "leftover:2026-11").First(&saved).Error; err != nil ||
		saved.Month != "2026-11" || saved.Finding == nil {
		t.Fatalf("saved = %+v, %v", saved, err)
	}
}

// "Left over" is a prompt, not a problem: it goes after the real findings
// however many rupees it holds.
func TestLeftOverSortsLast(t *testing.T) {
	findings := []MoneyCheckFinding{
		{Key: "leftover:2026-11", Kind: moneyCheckKindLeftOver, Amount: 40000},
		{Key: "dup:1:2", Kind: moneyCheckKindDuplicate, Amount: 486},
		{Key: "fee:2026-11", Kind: moneyCheckKindFees, Amount: 750},
	}
	sortMoneyCheckFindings(findings)
	if findings[0].Key != "fee:2026-11" || findings[2].Key != "leftover:2026-11" {
		t.Fatalf("order = %v", mcKeys(findings))
	}
}

// Moving a pledged budget to another category ends the pledge.
func TestBudgetCategoryChangeEndsThePledge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	goal := mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	budget := mcPledge(t, user.ID, goal.ID, "Food", 4000, 1000, time.Now().UTC())
	performJSONRequest[map[string]any](t, router, http.MethodPut, fmt.Sprintf("/v1/budgets/%d", budget.ID), token,
		map[string]any{"name": "Shopping", "period": "monthly", "category": "Shopping", "limit_amount": 3000}, http.StatusOK)
	var after models.Budget
	database.DB.First(&after, budget.ID)
	if after.GoalID != nil || after.PledgeAmount != nil {
		t.Fatalf("pledge carried to another category: %+v", after)
	}
}

// With no month before to cut from, a repeat leak only points it out: the
// server would refuse a pledge for want of history.
func TestRepeatWithoutHistoryOffersNoPledge(t *testing.T) {
	useSmokeDatabase(t)
	user := moneyCheckTestUser(t)
	mcMonthOf(t, user.ID, "2026-11", "Chai", 20, 600)
	findings := mcFindings(t, user.ID, checkMoneyRepeats)
	if len(findings) != 1 || findings[0].Action["type"] != "review_entries" {
		t.Fatalf("findings = %+v", findings)
	}
}

// Money a pledge freed is offered once: left over leaves it out.
func TestLeftOverLeavesOutFreedMoney(t *testing.T) {
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	user := moneyCheckTestUser(t)
	goal := mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	mcEntry(t, user.ID, "2026-11-01", "Salary", 20000, withType("income"), withCategory("Salary"))
	mcMonthOf(t, user.ID, "2026-11", "Dinner", 3, 2700)
	mcPledge(t, user.ID, goal.ID, "Food", 4200, 1000, time.Date(2026, time.November, 2, 10, 0, 0, 0, indiaLocation()))
	findings := mcFindings(t, user.ID, checkMoneyLeftOver)
	// ₹20,000 − ₹2,700 spent − ₹1,500 already offered as freed.
	if len(findings) != 1 || findings[0].Amount != 15800 {
		t.Fatalf("left over = %+v", findings)
	}
}

// The push counts problems, not prompts: a salary and a goal alone never
// make "things worth a look".
func TestPushCountLeavesOutPrompts(t *testing.T) {
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	user := moneyCheckTestUser(t)
	mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	mcEntry(t, user.ID, "2026-11-01", "Salary", 50000, withType("income"), withCategory("Salary"))
	open, err := countOpenMoneyCheckFindings(user.ID, "2026-11", indiaLocation(), moneyCheckTestNow)
	if err != nil || open != 0 {
		t.Fatalf("open = %d, %v", open, err)
	}
}

// A category pledged to one goal is not quietly moved to another.
func TestPledgeRefusesAnotherGoalsCategory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	first := mcGoal(t, user.ID, "Goa", true, models.GoalStatusActive)
	second := mcGoal(t, user.ID, "Phone", false, models.GoalStatusActive)
	mcMonthOf(t, user.ID, "2026-09", "Dinner", 2, 4000)
	mcMonthOf(t, user.ID, "2026-10", "Dinner", 2, 4000)
	mcMonthOf(t, user.ID, "2026-11", "Dinner", 2, 4000)
	mcPledge(t, user.ID, first.ID, "Food", 4000, 1000, moneyCheckTestNow)
	body := performJSONRequest[map[string]any](t, router, http.MethodPost, fmt.Sprintf("/v1/goals/%d/pledges", second.ID), token,
		map[string]any{"category": "Food", "pledge_amount": 500}, http.StatusConflict)
	if body["error"] != "pledged_to_another_goal" {
		t.Fatalf("body = %v", body)
	}
}
