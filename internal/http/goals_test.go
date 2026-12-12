package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

func goalTestMonth() (string, string) {
	today := goalToday()
	return today.Format("2006-01"), today.Format("2006-01-02")
}

func createTestGoal(t *testing.T, router *gin.Engine, token string, body map[string]any) GoalView {
	t.Helper()
	return performJSONRequest[GoalView](t, router, http.MethodPost, "/v1/goals", token, body, http.StatusCreated)
}

func TestGoalCreateValidatesAndPinsTheFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)
	month, _ := goalTestMonth()

	bad := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/goals", token,
		map[string]any{"name": " ", "target_amount": 0, "kind": "yacht"}, http.StatusUnprocessableEntity)
	fields := bad["fields"].(map[string]any)
	for _, field := range []string{"name", "target_amount", "kind", "target_date"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("expected a %s error, got %v", field, fields)
		}
	}
	past := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/goals", token,
		map[string]any{"name": "Old", "target_amount": 1000, "target_date": "2020-01"}, http.StatusUnprocessableEntity)
	if _, ok := past["fields"].(map[string]any)["target_date"]; !ok {
		t.Fatalf("a past month is refused, got %v", past)
	}

	goa := createTestGoal(t, router, token, map[string]any{
		"name": "  Goa   trip ", "emoji": "🏖️", "kind": "trip", "target_amount": 30000, "target_date": month,
	})
	if goa.Name != "Goa trip" || !goa.Pinned || goa.TargetDate == nil || len(*goa.TargetDate) != 10 {
		t.Fatalf("goal = %+v", goa)
	}
	if goa.Progress.MonthNeeded != models.Money(3000000) || goa.Progress.State != goalStateOnTrack {
		t.Fatalf("a goal due this month needs all of it now: %+v", goa.Progress)
	}
	fund := createTestGoal(t, router, token, map[string]any{
		"name": "Emergency fund", "kind": "emergency", "target_amount": 100000, "monthly_amount": 5000,
	})
	if fund.Pinned {
		t.Fatal("only the first goal is pinned")
	}

	// Pinning the second unpins the first.
	performJSONRequest[GoalView](t, router, http.MethodPatch, fmt.Sprintf("/v1/goals/%d", fund.ID), token,
		map[string]any{"pinned": true}, http.StatusOK)
	list := performJSONRequest[struct{ Goals []GoalView }](t, router, http.MethodGet, "/v1/goals", token, nil, http.StatusOK)
	if len(list.Goals) != 2 || list.Goals[0].ID != fund.ID || !list.Goals[0].Pinned || list.Goals[1].Pinned {
		t.Fatalf("list = %+v", list.Goals)
	}
	// Archiving the pinned goal hands the pin on and drops it from the list.
	performJSONRequest[GoalView](t, router, http.MethodPatch, fmt.Sprintf("/v1/goals/%d", fund.ID), token,
		map[string]any{"status": "archived"}, http.StatusOK)
	list = performJSONRequest[struct{ Goals []GoalView }](t, router, http.MethodGet, "/v1/goals", token, nil, http.StatusOK)
	if len(list.Goals) != 1 || list.Goals[0].ID != goa.ID || !list.Goals[0].Pinned {
		t.Fatalf("after archive = %+v", list.Goals)
	}

	// Another user cannot see or touch it.
	_, otherToken := createBillingTestUserSession(t)
	performJSONRequest[map[string]any](t, router, http.MethodGet, fmt.Sprintf("/v1/goals/%d", goa.ID), otherToken, nil, http.StatusNotFound)
}

func TestSetAsideCountsTowardsTheGoalAndIsNotSpent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	month, today := goalTestMonth()

	goa := createTestGoal(t, router, token, map[string]any{
		"name": "Goa", "target_amount": 30000, "target_date": month, "starting_amount": 1000,
	})

	// Salary 50,000, lunch 500, set aside 8,000, take out 1,000.
	for _, body := range []map[string]any{
		{"title": "Salary", "type": "income", "amount": 50000, "category": "Salary", "date": today, "mode": "UPI"},
		{"title": "Lunch", "type": "expense", "amount": 500, "category": "Food & Drinks", "date": today, "mode": "UPI"},
		{"title": "Set aside for Goa", "type": "expense", "amount": 8000, "category": "Savings", "tag": "Savings",
			"purpose_type": "savings", "goal_id": goa.ID, "date": today, "mode": "UPI"},
		{"title": "Took out of Goa", "type": "income", "amount": 1000, "category": "Savings",
			"purpose_type": "savings", "goal_id": goa.ID, "date": today, "mode": "UPI"},
	} {
		performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", token, body, http.StatusCreated)
	}

	detail := performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, fmt.Sprintf("/v1/goals/%d", goa.ID), token, nil, http.StatusOK)
	if detail.Goal.Progress.Saved != models.Money(800000) || detail.Goal.Progress.MonthSetAside != models.Money(700000) {
		t.Fatalf("saved = 1,000 + 8,000 − 1,000; got %+v", detail.Goal.Progress)
	}
	if len(detail.Months) != goalHistoryMonths || detail.Months[goalHistoryMonths-1].SetAside != models.Money(700000) {
		t.Fatalf("months = %+v", detail.Months)
	}

	summary, err := loadDashboardSummary(user.ID, today, today)
	if err != nil {
		t.Fatal(err)
	}
	if summary.TotalSpent != 500 || summary.TotalIncome != 50000 || summary.TotalSetAside != 7000 || summary.MoneyOut != 7500 {
		t.Fatalf("summary = %+v", summary)
	}

	// Any spelling of the purpose is stored as savings, so the rollups see it.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", token, map[string]any{
		"title": "Set aside again", "type": "expense", "amount": 100, "category": "Savings", "tag": "Savings",
		"purpose_type": " Savings", "goal_id": goa.ID, "date": today, "mode": "UPI",
	}, http.StatusCreated)
	var spelled models.Entry
	database.DB.Where("user_id = ? AND title = ?", user.ID, "Set aside again").First(&spelled)
	if spelled.PurposeType != "savings" {
		t.Fatalf("purpose stored as %q", spelled.PurposeType)
	}
	database.DB.Delete(&spelled)

	// An overall budget is not used up by money set aside.
	spend, err := budgetPeriodSpend(database.DB, user.ID, models.Budget{}, today, today)
	if err != nil {
		t.Fatal(err)
	}
	if spend != models.Money(50000) {
		t.Fatalf("budget spend = %v, want only the lunch", spend)
	}

	// A goal on an ordinary expense is refused.
	refused := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", token, map[string]any{
		"title": "Shoes", "type": "expense", "amount": 2000, "category": "Shopping", "goal_id": goa.ID, "date": today, "mode": "UPI",
	}, http.StatusUnprocessableEntity)
	if _, ok := refused["fields"].(map[string]any)["goal_id"]; !ok {
		t.Fatalf("refused = %v", refused)
	}

	// A set-aside is never split, and never part of an event.
	splitRefused := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", token, map[string]any{
		"title": "Shared savings", "type": "expense", "amount": 900, "category": "Savings", "tag": "Savings",
		"purpose_type": "savings", "date": today, "mode": "UPI",
		"split": map[string]any{"participants": []map[string]any{{"friend": map[string]any{"name": "Asha"}, "share_amount": 450, "direction": "friend_owes_user"}}},
	}, http.StatusUnprocessableEntity)
	if _, ok := splitRefused["fields"].(map[string]any)["split"]; !ok {
		t.Fatalf("split refused for another reason: %v", splitRefused)
	}
	if entryFitsEvent("expense", "savings") {
		t.Fatal("a set-aside cannot belong to an event")
	}

	// Editing a set-aside into an ordinary expense takes it off the goal.
	var setAside models.Entry
	database.DB.Where("user_id = ? AND title = ?", user.ID, "Set aside for Goa").First(&setAside)
	performJSONRequest[map[string]any](t, router, http.MethodPut, fmt.Sprintf("/v1/entries/%d", setAside.ID), token,
		map[string]any{"purpose_type": "normal_spend", "tag": "General"}, http.StatusOK)
	database.DB.First(&setAside, setAside.ID)
	if setAside.GoalID != nil {
		t.Fatal("an ordinary expense cannot count towards a goal")
	}

	// Deleting the goal keeps the take-out and unlinks it.
	deleted := performJSONRequest[map[string]any](t, router, http.MethodDelete, fmt.Sprintf("/v1/goals/%d", goa.ID), token, nil, http.StatusOK)
	if deleted["unlinked"].(float64) != 1 {
		t.Fatalf("deleted = %v", deleted)
	}
	var linked int64
	database.DB.Model(&models.Entry{}).Where("goal_id IS NOT NULL").Count(&linked)
	if linked != 0 {
		t.Fatal("entries still point at a deleted goal")
	}
}

func TestLinkedInvestmentInstalmentsCountTowardsTheGoal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createPaidBillingTestUserSession(t)
	month, today := goalTestMonth()

	house := createTestGoal(t, router, token, map[string]any{"name": "House", "target_amount": 500000, "monthly_amount": 10000})
	_ = month

	// Only an investment may link.
	refused := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "Netflix", "amount": "649.00", "billing_interval": "monthly", "next_due_date": today,
		"payment_mode": "UPI", "goal_id": house.ID,
	}, http.StatusUnprocessableEntity)
	if _, ok := refused["fields"].(map[string]any)["goal_id"]; !ok {
		t.Fatalf("refused = %v", refused)
	}

	sip := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "Index fund SIP", "amount": "5000.00", "billing_interval": "monthly", "next_due_date": today,
		"payment_mode": "UPI", "kind": "investment", "transaction_tag": "Investment",
		"goal_id": house.ID, "log_payment_on": today,
	}, http.StatusCreated)

	var occurrence models.SubscriptionOccurrence
	if err := database.DB.Where("subscription_id = ?", sip.ID).First(&occurrence).Error; err != nil {
		t.Fatal(err)
	}
	var entry models.Entry
	database.DB.First(&entry, occurrence.EntryID)
	if entry.GoalID == nil || *entry.GoalID != house.ID {
		t.Fatalf("the instalment should carry the goal, got %+v", entry.GoalID)
	}
	detail := performJSONRequest[GoalDetailResponse](t, router, http.MethodGet, fmt.Sprintf("/v1/goals/%d", house.ID), token, nil, http.StatusOK)
	if detail.Goal.Progress.Saved != models.Money(500000) || len(detail.Investments) != 1 {
		t.Fatalf("detail = %+v", detail)
	}

	// Deleting the goal unlinks the SIP and keeps it.
	performJSONRequest[map[string]any](t, router, http.MethodDelete, fmt.Sprintf("/v1/goals/%d", house.ID), token, nil, http.StatusOK)
	var schedule models.Subscription
	database.DB.First(&schedule, sip.ID)
	if schedule.GoalID != nil {
		t.Fatal("the SIP still points at a deleted goal")
	}
}

func TestEditingASplitExpenseIntoASetAsideMustDropTheSplit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	_, today := goalTestMonth()

	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", token, map[string]any{
		"title": "Dinner", "type": "expense", "amount": 900, "category": "Food & Drinks", "date": today, "mode": "UPI",
		"split": map[string]any{"participants": []map[string]any{{"friend": map[string]any{"name": "Asha"}, "share_amount": 450, "direction": "friend_owes_user"}}},
	}, http.StatusCreated)
	var dinner models.Entry
	database.DB.Where("user_id = ? AND title = ?", user.ID, "Dinner").First(&dinner)
	path := fmt.Sprintf("/v1/entries/%d", dinner.ID)

	// Without dropping the split, Asha would still owe half of a set-aside.
	refused := performJSONRequest[map[string]any](t, router, http.MethodPut, path, token,
		map[string]any{"purpose_type": "savings", "tag": "Savings", "category": "Savings"}, http.StatusUnprocessableEntity)
	if _, ok := refused["fields"].(map[string]any)["split"]; !ok {
		t.Fatalf("refused for another reason: %v", refused)
	}

	// What the app sends: the split goes in the same request.
	performJSONRequest[map[string]any](t, router, http.MethodPut, path, token,
		map[string]any{"purpose_type": "savings", "tag": "Savings", "category": "Savings", "split": nil}, http.StatusOK)
	var bills int64
	database.DB.Model(&models.SplitBill{}).Where("entry_id = ?", dinner.ID).Count(&bills)
	if bills != 0 {
		t.Fatalf("split bills left on the set-aside: %d", bills)
	}
}
