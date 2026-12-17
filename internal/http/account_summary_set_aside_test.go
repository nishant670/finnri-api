package http

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Money put away for a goal is not money spent. The phone that found this:
// after a ₹3,429 set-aside Home and Insights stayed at ₹2,690 spent, while
// Accounts read "Spent this month ₹6,119" and the Cash row "₹3,579 spent".
func TestSummariseAccountLeavesSetAsidesOutOfSpentButNotTheBalance(t *testing.T) {
	totals := accountLedgerTotals{
		SpentThisMonth: 3579, SetAsideThisMonth: 3429,
		LifetimeSpent: 5579, LifetimeSetAside: 3429,
		LifetimeReceived: 1000,
	}
	summary := summariseAccount(
		models.Account{Type: "cash", Balance: mustMoney(t, "10000")},
		totals, nil, cardStatementContext{}, testToday,
	)
	if summary.SpentThisMonth != 150 {
		t.Fatalf("spent this month = %v, want 150 (3579 less the 3429 set aside)", summary.SpentThisMonth)
	}
	if summary.LifetimeSpent != 2150 {
		t.Fatalf("lifetime spent = %v, want 2150 (5579 less the 3429 set aside)", summary.LifetimeSpent)
	}
	// The set-aside still left the account.
	if summary.RunningBalance == nil || *summary.RunningBalance != 5421 {
		t.Fatalf("running balance = %v, want 5421 (10000 + 1000 - 5579)", summary.RunningBalance)
	}

	// On a card the set-aside is still owed.
	card := summariseAccount(
		models.Account{Type: "credit_card", CreditLimit: mustMoney(t, "100000")},
		totals, nil, cardStatementContext{}, testToday,
	)
	if card.SpentThisMonth != 150 {
		t.Fatalf("card spent this month = %v, want 150", card.SpentThisMonth)
	}
	if card.Outstanding == nil || *card.Outstanding != 4579 {
		t.Fatalf("card outstanding = %v, want 4579 (5579 charged - 1000 paid)", card.Outstanding)
	}
}

func TestLinkedWaysLeaveSetAsidesOutOfSpentButNotTheBankBalance(t *testing.T) {
	bankID, debitID := uint(1), uint(2)
	accounts := []models.Account{
		{ID: bankID, Type: "bank", Balance: mustMoney(t, "20000"), BalanceTracked: true},
		{ID: debitID, Type: "debit_card", LinkedAccountID: &bankID},
	}
	totals := map[uint]accountLedgerTotals{
		debitID: {SpentThisMonth: 1500, SetAsideThisMonth: 1000, LifetimeSpent: 1500, LifetimeSetAside: 1000},
	}
	summary := summariseAccount(accounts[0], totals[bankID], linkedWaysFor(bankID, accounts, totals), cardStatementContext{}, testToday)
	if summary.Linked == nil || summary.Linked.SpentThisMonth != 500 || summary.Linked.LifetimeSpent != 500 {
		t.Fatalf("linked ways = %+v, want ₹500 spent this month and lifetime", summary.Linked)
	}
	if summary.RunningBalance == nil || *summary.RunningBalance != 18500 {
		t.Fatalf("bank running balance = %v, want 18500 (20000 - 1500)", summary.RunningBalance)
	}
}

// End to end, through the real query: a set-aside does not raise the
// account's spent figures, a normal expense does, the balance drops for both,
// and the accounts screen still agrees with Insights about the account.
func TestListAccountsLeavesSetAsidesOutOfSpent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	cash := createTestAccount(t, router, token, map[string]any{
		"type": "cash", "name": "Cash", "current_balance": 10000,
	})
	monthStart, monthEnd := monthToDateWindow(time.Now())
	entry := func(amount, purpose string) {
		t.Helper()
		row := models.Entry{
			UserID: user.ID, AccountID: &cash.ID, Title: "entry", Type: "expense", Category: "Other",
			Amount: mustMoney(t, amount), Date: monthEnd, Currency: "INR", Source: "manual", PurposeType: purpose,
		}
		if purpose == savingsPurposeType {
			row.Tag, row.Category = "Savings", "Savings"
		}
		if err := database.DB.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}

	entry("150", "")
	before := listedAccount(t, router, token, cash.ID)
	if before.Summary.SpentThisMonth != 150 || before.Summary.LifetimeSpent != 150 {
		t.Fatalf("after a ₹150 expense spent = %v / %v, want 150 / 150", before.Summary.SpentThisMonth, before.Summary.LifetimeSpent)
	}
	wantRunningBalance(t, before, 9850)

	entry("3429", savingsPurposeType)
	after := listedAccount(t, router, token, cash.ID)
	if after.Summary.SpentThisMonth != 150 {
		t.Fatalf("spent this month after a set-aside = %v, want 150", after.Summary.SpentThisMonth)
	}
	if after.Summary.LifetimeSpent != 150 {
		t.Fatalf("lifetime spent after a set-aside = %v, want 150", after.Summary.LifetimeSpent)
	}
	wantRunningBalance(t, after, 6421)

	entry("200", "normal_spend")
	again := listedAccount(t, router, token, cash.ID)
	if again.Summary.SpentThisMonth != 350 || again.Summary.LifetimeSpent != 350 {
		t.Fatalf("spent after another ₹200 expense = %v / %v, want 350 / 350", again.Summary.SpentThisMonth, again.Summary.LifetimeSpent)
	}
	wantRunningBalance(t, again, 6221)

	dashboard := performJSONRequest[DashboardResponse](
		t, router, http.MethodGet,
		fmt.Sprintf("/v1/dashboard?start_date=%s&end_date=%s&tz=Asia/Kolkata", monthStart, monthEnd),
		token, nil, http.StatusOK,
	)
	var dashboardAmount float64
	for _, account := range dashboard.AccountSpending {
		if account.AccountID != nil && *account.AccountID == cash.ID {
			dashboardAmount = account.Amount
		}
	}
	if dashboardAmount != again.Summary.SpentThisMonth {
		t.Fatalf("accounts screen says %v, Insights says %v for the same account", again.Summary.SpentThisMonth, dashboardAmount)
	}
}
