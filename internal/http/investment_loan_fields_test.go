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

	for name, test := range map[string]struct {
		body  map[string]any
		field string
	}{
		"negative before":    {map[string]any{"invested_before": -1}, "invested_before"},
		"return too high":    {map[string]any{"expected_return_pct": 51}, "expected_return_pct"},
		"bad until":          {map[string]any{"invest_until": "31/12/2030"}, "invest_until"},
		"until before start": {map[string]any{"start_date": "2026-01-01", "invest_until": "2025-12-31"}, "invest_until"},
		"negative owed":      {map[string]any{"outstanding_amount": -5}, "outstanding_amount"},
		"bad owed date":      {map[string]any{"outstanding_on": "yesterday"}, "outstanding_on"},
	} {
		request := map[string]any{"name": "X", "kind": "investment", "amount": 100, "billing_interval": "monthly", "next_due_date": "2026-12-10"}
		for key, value := range test.body {
			request[key] = value
		}
		problem := performJSONRequest[struct{ Fields map[string]string }](t, router, http.MethodPost, "/v1/subscriptions", token, request, http.StatusUnprocessableEntity)
		if problem.Fields[test.field] == "" || len(problem.Fields) != 1 {
			t.Fatalf("%s: fields = %v, want only %s", name, problem.Fields, test.field)
		}
	}

	// Marked paid without writing a transaction is still money put in.
	unlogged := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", sip.ID), token, map[string]any{"paid_date": updated.NextDueDate}, http.StatusOK)
	if unlogged.Schedule.InvestedSoFar == nil || *unlogged.Schedule.InvestedSoFar != rupees(70000) || unlogged.Schedule.PaymentsConfirmed != 2 {
		t.Fatalf("after an unlogged payment: %+v", unlogged.Schedule)
	}

	// A figure with no date is as of today, so payments inside it are not
	// counted again.
	undated := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "RD", "kind": "investment", "amount": 2000, "billing_interval": "monthly", "next_due_date": "2027-01-10",
		"invested_before": 24000,
	}, http.StatusCreated)
	if undated.InvestedBeforeOn != time.Now().In(indiaLocation()).Format(apiDateLayout) {
		t.Fatalf("invested_before_on = %q", undated.InvestedBeforeOn)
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
	// An EMI marked paid by hand, not written to the transactions, still
	// comes off the lender's figure.
	paid := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", loan.ID), token, map[string]any{"paid_date": "2027-01-05"}, http.StatusOK)
	want := outstandingPrincipal(rupees(350000), 9.5, rupees(13776), 1)
	if paid.Schedule.OutstandingPrincipal == nil || *paid.Schedule.OutstandingPrincipal != want || paid.Schedule.RemainingInstalments != 29 {
		t.Fatalf("after one EMI: %v left, %d to go, want %v", paid.Schedule.OutstandingPrincipal, paid.Schedule.RemainingInstalments, want)
	}
	// Renaming it sends the same lender's figure back (the app sends every
	// field): the EMI already counted still comes off.
	renamed := performJSONRequest[subscriptionResponse](t, router, http.MethodPut,
		fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, map[string]any{
			"name": "Car loan (HDFC)", "amount": 13776, "billing_interval": "monthly", "next_due_date": paid.NextDueDate,
			"total_instalments": 30, "annual_rate_pct": 9.5, "outstanding_amount": 350000, "outstanding_on": "2026-12-11",
		}, http.StatusOK)
	if renamed.Schedule.OutstandingPrincipal == nil || *renamed.Schedule.OutstandingPrincipal != want {
		t.Fatalf("after a rename: %v left, want %v", renamed.Schedule.OutstandingPrincipal, want)
	}
	// A new figure from the lender starts counting again from there.
	refigured := performJSONRequest[subscriptionResponse](t, router, http.MethodPut,
		fmt.Sprintf("/v1/subscriptions/%d", loan.ID), token, map[string]any{
			"name": "Car loan (HDFC)", "amount": 13776, "billing_interval": "monthly", "next_due_date": paid.NextDueDate,
			"total_instalments": 30, "annual_rate_pct": 9.5, "outstanding_amount": 340000, "outstanding_on": "2027-01-06",
		}, http.StatusOK)
	if refigured.Schedule.OutstandingPrincipal == nil || *refigured.Schedule.OutstandingPrincipal != rupees(340000) {
		t.Fatalf("after a new lender's figure: %v left", refigured.Schedule.OutstandingPrincipal)
	}
}

// A payment marked paid without a transaction is inside a later "already
// invested" figure, so it stops being added on top of it.
func TestAlreadyInvestedFigureHoldsUnloggedPayments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createPaidBillingTestUserSession(t)
	sip := performJSONRequest[subscriptionResponse](t, router, http.MethodPost, "/v1/subscriptions", token, map[string]any{
		"name": "Flexi cap SIP", "kind": "investment", "amount": 5000, "billing_interval": "monthly",
		"next_due_date": "2026-12-05", "start_date": "2026-06-05",
	}, http.StatusCreated)
	paid := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", sip.ID), token, map[string]any{"paid_date": "2026-12-05"}, http.StatusOK)
	if paid.Schedule.InvestedSoFar == nil || *paid.Schedule.InvestedSoFar != rupees(5000) {
		t.Fatalf("after one unlogged payment: %+v", paid.Schedule)
	}
	body := map[string]any{
		"name": "Flexi cap SIP", "amount": 5000, "billing_interval": "monthly", "next_due_date": paid.NextDueDate,
		"invested_before": 100000, "invested_before_on": "2026-12-06",
	}
	updated := performJSONRequest[subscriptionResponse](t, router, http.MethodPut,
		fmt.Sprintf("/v1/subscriptions/%d", sip.ID), token, body, http.StatusOK)
	if updated.Schedule.InvestedSoFar == nil || *updated.Schedule.InvestedSoFar != rupees(100000) || updated.Schedule.PaymentsConfirmed != 1 {
		t.Fatalf("already invested 1,00,000 counted the December payment again: %+v", updated.Schedule)
	}
	// The same figure saved again changes nothing; a later unlogged payment adds.
	performJSONRequest[subscriptionResponse](t, router, http.MethodPut, fmt.Sprintf("/v1/subscriptions/%d", sip.ID), token, body, http.StatusOK)
	again := performJSONRequest[subscriptionResponse](t, router, http.MethodPost,
		fmt.Sprintf("/v1/subscriptions/%d/mark-paid", sip.ID), token, map[string]any{"paid_date": paid.NextDueDate}, http.StatusOK)
	if again.Schedule.InvestedSoFar == nil || *again.Schedule.InvestedSoFar != rupees(105000) {
		t.Fatalf("after a later unlogged payment: %+v", again.Schedule)
	}
}
