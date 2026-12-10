package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The pledge columns' CHECKs and the SET NULL key to goals come from runtime
// SQL (migration 0094), which SQLite never runs. This proves them on
// PostgreSQL, with the pledge endpoint and every leak query.
func TestPostgresGoalPledgesSchemaAndLeaks(t *testing.T) {
	usePostgresEntryKeyDB(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	auth := performJSONRequest[AuthResponse](
		t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": "pg-goal-pledges"}, http.StatusOK,
	)
	userID := auth.User.ID
	goal := performJSONRequest[GoalView](t, router, http.MethodPost, "/v1/goals", auth.Token,
		map[string]any{"name": "Goa", "target_amount": 60000, "monthly_amount": 5000}, http.StatusCreated)

	// One of each leak.
	for _, month := range []string{"2026-08", "2026-09", "2026-10"} {
		mcMonthOf(t, userID, month, "Groceries", 2, 4000)
	}
	mcMonthOf(t, userID, "2026-11", "Dinner", 8, 6000)
	mcMonthOf(t, userID, "2026-11", "Chai", 20, 600)
	mcEntry(t, userID, "2026-11-01", "Salary", 50000, withType("income"), withCategory("Salary"))
	// Shopping logged under the usual: money freed (nothing logged would not be).
	mcMonthOf(t, userID, "2026-11", "Kurta", 1, 1200, withCategory("Shopping"))
	freed := mcPledge(t, userID, goal.ID, "Shopping", 3000, 500, moneyCheckTestNow.AddDate(0, -1, -5))

	check := performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check", auth.Token, nil, http.StatusOK)
	kinds := map[string]bool{}
	for _, finding := range check.Findings {
		kinds[finding.Kind] = true
	}
	for _, kind := range []string{moneyCheckKindCreep, moneyCheckKindRepeat, moneyCheckKindFreed, moneyCheckKindLeftOver} {
		if !kinds[kind] {
			t.Fatalf("missing %s in %v", kind, mcKeys(check.Findings))
		}
	}

	// The pledge endpoint, and the goal screen with pledges and leaks.
	performJSONRequest[map[string]any](t, router, http.MethodPost, fmt.Sprintf("/v1/goals/%d/pledges", goal.ID), auth.Token,
		map[string]any{"category": "Food", "pledge_amount": 1000}, http.StatusCreated)
	detail := performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, fmt.Sprintf("/v1/goals/%d", goal.ID), auth.Token, nil, http.StatusOK)
	if len(detail.Pledges) != 2 || len(detail.Leaks) != 4 {
		t.Fatalf("detail pledges=%+v leaks=%v", detail.Pledges, mcKeys(detail.Leaks))
	}

	// The database refuses what the handler never writes.
	for name, statement := range map[string]string{
		"zero pledge":       "UPDATE budgets SET pledge_amount = 0 WHERE id = ?",
		"negative baseline": "UPDATE budgets SET pledge_baseline = -1 WHERE id = ?",
		"missing goal":      "UPDATE budgets SET goal_id = 999999 WHERE id = ?",
	} {
		if err := database.DB.Exec(statement, freed.ID).Error; err == nil {
			t.Fatalf("%s: expected the database to refuse it", name)
		} else if name == "missing goal" && !strings.Contains(err.Error(), "fk_budgets_goal") {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// Deleting the goal straight in SQL keeps the budget and clears the link.
	if err := database.DB.Exec("DELETE FROM goals WHERE id = ?", goal.ID).Error; err != nil {
		t.Fatalf("delete goal: %v", err)
	}
	var budget models.Budget
	if err := database.DB.First(&budget, freed.ID).Error; err != nil {
		t.Fatalf("the budget must survive its goal: %v", err)
	}
	if budget.GoalID != nil {
		t.Fatal("goal_id should be NULL after the goal is deleted")
	}
}
