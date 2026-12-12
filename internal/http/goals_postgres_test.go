package http

import (
	"fmt"
	"net/http"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The goals table, its CHECKs and the SET NULL keys come from runtime SQL,
// which SQLite never runs. This proves them on PostgreSQL.
func TestPostgresGoalsSchemaAndDelete(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	auth := performJSONRequest[AuthResponse](
		t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": "pg-goals"}, http.StatusOK,
	)
	month, today := goalTestMonth()

	// Guests can create goals (D10).
	goal := performJSONRequest[GoalView](t, router, http.MethodPost, "/v1/goals", auth.Token,
		map[string]any{"name": "Goa", "target_amount": 30000, "target_date": month}, http.StatusCreated)
	second := performJSONRequest[GoalView](t, router, http.MethodPost, "/v1/goals", auth.Token,
		map[string]any{"name": "Phone", "target_amount": 60000, "monthly_amount": 5000}, http.StatusCreated)
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/entries", auth.Token, map[string]any{
		"title": "Set aside", "type": "expense", "amount": 2500, "category": "Savings", "tag": "Savings",
		"purpose_type": "savings", "goal_id": goal.ID, "date": today, "mode": "UPI",
	}, http.StatusCreated)

	// The database itself refuses what the handlers refuse.
	userID := auth.User.ID
	for name, statement := range map[string]string{
		"no plan":     "INSERT INTO goals (user_id, name, target_amount) VALUES (?, 'x', 100)",
		"bad kind":    "INSERT INTO goals (user_id, name, kind, target_amount, monthly_amount) VALUES (?, 'x', 'yacht', 100, 10)",
		"zero target": "INSERT INTO goals (user_id, name, target_amount, monthly_amount) VALUES (?, 'x', 0, 10)",
		"two pinned":  "INSERT INTO goals (user_id, name, target_amount, monthly_amount, pinned) VALUES (?, 'x', 100, 10, TRUE)",
		"bad status":  "INSERT INTO goals (user_id, name, target_amount, monthly_amount, status) VALUES (?, 'x', 100, 10, 'lost')",
	} {
		if err := database.DB.Exec(statement, userID).Error; err == nil {
			t.Fatalf("%s: expected the database to refuse it", name)
		}
	}

	// Deleting the goal straight in SQL sets the links to NULL instead of
	// failing or deleting the entry.
	if err := database.DB.Exec("DELETE FROM goals WHERE id = ?", goal.ID).Error; err != nil {
		t.Fatalf("delete goal: %v", err)
	}
	var entry models.Entry
	if err := database.DB.Where("user_id = ? AND title = ?", userID, "Set aside").First(&entry).Error; err != nil {
		t.Fatalf("the set-aside must survive its goal: %v", err)
	}
	if entry.GoalID != nil {
		t.Fatal("goal_id should be NULL after the goal is deleted")
	}

	// The handler delete path works on PostgreSQL too.
	performJSONRequest[map[string]any](t, router, http.MethodDelete, fmt.Sprintf("/v1/goals/%d", second.ID), auth.Token, nil, http.StatusOK)
}
