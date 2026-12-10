package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Through the API: the new investment fields save and read back, "invested so
// far" moves only when a payment is confirmed, an update that leaves a field
// out keeps it, and null clears the expected return.
func TestInvestmentFieldsAndConfirmedPaymentsThroughTheAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	bank := models.Account{UserID: user.ID, Name: "SBI Savings", Type: "bank"}
	if err := database.DB.Create(&bank).Error; err != nil {
		t.Fatal(err)
	}

	sip := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "Nifty index SIP", "kind": "investment", "amount": 5000, "billing_interval": "monthly",
		"next_due_date": "2026-11-10", "start_date": "2025-11-10", "payment_mode": "Bank Account",
		"invested_before": 60000, "invested_before_on": "2026-10-31",
		"expected_return_pct": 12, "invest_until": "2030-12-31",
	}, http.StatusCreated)
	if sip.InvestedBefore != rupees(60000) || sip.InvestedBeforeOn != "2026-10-31" || sip.InvestUntil != "2030-12-31" ||
		sip.ExpectedReturnPct == nil || *sip.ExpectedReturnPct != 12 {
		t.Fatalf("created = %+v", sip.Subscription)
	}
	// Only what was said to be in already; the twelve scheduled dates are
	// counted as due, not as paid.
	if sip.Schedule.InvestedSoFar == nil || *sip.Schedule.InvestedSoFar != rupees(60000) || sip.Schedule.PaymentsConfirmed != 0 {
		t.Fatalf("schedule = %+v", sip.Schedule)
	}

	paid := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", sip.ID), token, map[string]any{
			"paid_date": "2026-11-10", "log_transaction": true, "account_id": bank.ID, "payment_mode": "Bank Account",
		}, http.StatusOK)
	if paid.Schedule.InvestedSoFar == nil || *paid.Schedule.InvestedSoFar != rupees(65000) || paid.Schedule.PaymentsConfirmed != 1 {
		t.Fatalf("after one confirmed payment: %+v", paid.Schedule)
	}
	listed := performJSONRequest[[]subscriptionResponse](t, router, http.MethodGet, "/v1/subscriptions", token, nil, http.StatusOK)
	if len(listed) != 1 || listed[0].Schedule.InvestedSoFar == nil || *listed[0].Schedule.InvestedSoFar != rupees(65000) {
		t.Fatalf("listed = %+v", listed)
	}

	// An update without the new fields keeps them; null clears the return.
	updated := performJSONRequest[subscriptionResponse](t, router, http.MethodPut,
		fmt.Sprintf("/v1/subscriptions/%d", sip.ID), token, map[string]any{
			"name": "Nifty index SIP", "amount": 5000, "billing_interval": "monthly",
			"next_due_date": paid.NextDueDate, "payment_mode": "Bank Account", "expected_return_pct": nil,
		}, http.StatusOK)
	if updated.InvestedBefore != rupees(60000) || updated.InvestUntil != "2030-12-31" || updated.ExpectedReturnPct != nil {
		t.Fatalf("updated = %+v", updated.Subscription)
	}

	for name, body := range map[string]map[string]any{
		"negative before":    {"invested_before": -1},
		"return too high":    {"expected_return_pct": 51},
		"bad until":          {"invest_until": "31/12/2030"},
		"until before start": {"start_date": "2026-01-01", "invest_until": "2025-12-31"},
		"negative owed":      {"outstanding_amount": -5},
		"bad owed date":      {"outstanding_on": "yesterday"},
	} {
		request := map[string]any{"name": "X", "kind": "investment", "amount": 100, "billing_interval": "monthly", "next_due_date": "2026-12-10"}
		for key, value := range body {
			request[key] = value
		}
		performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/subscriptions", token, request, http.StatusUnprocessableEntity)
		_ = name
	}
}

// A loan started from the lender's figure reads it back and reports where its
// outstanding came from.
func TestLoanFromTheLendersFigureThroughTheAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createPaidBillingTestUserSession(t)
	loan := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "Car loan", "kind": "loan", "amount": 13776, "billing_interval": "monthly", "next_due_date": "2027-01-05",
		"total_instalments": 30, "instalments_paid": 0, "annual_rate_pct": 9.5,
		"outstanding_amount": 350000, "outstanding_on": "2026-12-11",
	}, http.StatusCreated)
	if loan.OutstandingAmount == nil || *loan.OutstandingAmount != rupees(350000) || loan.OutstandingOn != "2026-12-11" {
		t.Fatalf("loan = %+v", loan.Subscription)
	}
	if loan.Schedule.OutstandingPrincipal == nil || *loan.Schedule.OutstandingPrincipal != rupees(350000) ||
		loan.Schedule.OutstandingSource != "entered" || loan.Schedule.RemainingInstalments != 30 {
		t.Fatalf("schedule = %+v", loan.Schedule)
	}
}
