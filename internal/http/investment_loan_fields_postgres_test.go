package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// On real PostgreSQL (TEST_POSTGRES_DSN): migration 0100's columns and
// CHECKs apply, and the confirmed-payments query (a DATE due_date joined to
// entries) runs there. SQLite applies none of the CHECKs.
func TestPostgresInvestmentAndLoanFields(t *testing.T) {
	usePostgresEntryKeyDB(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	bank := models.Account{UserID: user.ID, Name: "SBI Savings", Type: "bank"}
	if err := database.DB.Create(&bank).Error; err != nil {
		t.Fatal(err)
	}
	sip := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "PPF", "kind": "investment", "amount": 12500, "billing_interval": "monthly",
		"next_due_date": "2026-11-05", "payment_mode": "Bank Account",
		"invested_before": 150000, "invested_before_on": "2026-10-31", "expected_return_pct": 7.1,
	}, http.StatusCreated)
	paid := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", sip.ID), token, map[string]any{
			"paid_date": "2026-11-05", "log_transaction": true, "account_id": bank.ID, "payment_mode": "Bank Account",
		}, http.StatusOK)
	if paid.Schedule.InvestedSoFar == nil || *paid.Schedule.InvestedSoFar != rupees(162500) {
		t.Fatalf("invested so far on Postgres = %v", paid.Schedule.InvestedSoFar)
	}

	for name, update := range map[string]map[string]any{
		"negative before": {"invested_before": -1},
		"return above 50": {"expected_return_pct": 60},
		"negative owed":   {"outstanding_amount": -1},
	} {
		if err := database.DB.Model(&models.Subscription{}).Where("id = ?", sip.ID).Updates(update).Error; err == nil {
			t.Fatalf("the CHECK let %s in", name)
		}
	}
}
