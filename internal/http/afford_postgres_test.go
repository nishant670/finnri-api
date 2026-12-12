package http

import (
	"net/http"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The afford check's queries (entries, split bills with participants,
// recurring items, card EMIs and their payers, budgets, account balances) on
// PostgreSQL, through the endpoint.
func TestPostgresAffordCheck(t *testing.T) {
	usePostgresEntryKeyDB(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	auth := performJSONRequest[AuthResponse](
		t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": "pg-afford"}, http.StatusOK,
	)
	afSeedUser(t, auth.User.ID)

	body := map[string]any{
		"item": map[string]any{"name": "MacBook", "kind": "laptop", "price": 90000},
		"pay":  map[string]any{"mode": "emi", "monthly": 30000, "months": 3},
	}
	afAssertSeeded(t, performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford", auth.Token, body, http.StatusOK))

	bank := models.Account{UserID: auth.User.ID, Name: "HDFC", Type: "bank", Balance: mcRupees(50000), BalanceTracked: true}
	if err := database.DB.Create(&bank).Error; err != nil {
		t.Fatal(err)
	}
	mcEntry(t, auth.User.ID, "2026-12-02", "Shoes", 2000, func(e *models.Entry) { e.AccountID = &bank.ID })
	full := performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford?tz=Asia/Kolkata", auth.Token, map[string]any{
		"item": map[string]any{"name": "MacBook", "price": 90000},
		"pay":  map[string]any{"mode": "full", "start": "2027-03"},
	}, http.StatusOK)
	if full.Cash == nil || full.Cash.Total != 48000 || full.Cash.ShortBy != 42000 || full.SaveUp == nil || full.SaveUp.Months != 2 {
		t.Fatalf("cash = %+v save up %+v", full.Cash, full.SaveUp)
	}

	// A debit card linked to the bank holds nothing of its own: its spending
	// comes off the bank's cash, and the card is not a second pot.
	card := models.Account{UserID: auth.User.ID, Name: "HDFC Debit", Type: "debit_card", LinkedAccountID: &bank.ID}
	if err := database.DB.Create(&card).Error; err != nil {
		t.Fatal(err)
	}
	mcEntry(t, auth.User.ID, "2026-12-03", "Groceries", 1000, func(e *models.Entry) { e.AccountID = &card.ID })
	linked := performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford?tz=Asia/Kolkata", auth.Token, map[string]any{
		"item": map[string]any{"name": "MacBook", "price": 90000},
		"pay":  map[string]any{"mode": "full", "start": "2027-03"},
	}, http.StatusOK)
	if linked.Cash == nil || linked.Cash.Total != 47000 || len(linked.Cash.Accounts) != 1 {
		t.Fatalf("cash with a linked debit card = %+v", linked.Cash)
	}
}
