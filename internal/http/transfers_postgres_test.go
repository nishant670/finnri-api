package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// On real PostgreSQL (TEST_POSTGRES_DSN): migration 0099's table, CHECKs and
// keys apply, the handlers' writes and the balance sums run on them, and the
// database itself refuses what the handlers refuse. SQLite applies none of
// these.
func TestPostgresTransfersSchemaAndFlow(t *testing.T) {
	usePostgresEntryKeyDB(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 10000})
	cash := createTestAccount(t, router, token, map[string]any{"type": "cash", "name": "Cash", "current_balance": 200})
	created := decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "pg-1", map[string]any{
		"from_account_id": bank.ID, "to_account_id": cash.ID, "amount": 2500.5, "date": "2026-12-01", "note": "ATM",
	}), http.StatusCreated)
	if created.Date != "2026-12-01" || created.Amount != 250050 {
		t.Fatalf("created = %+v", created)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 7499.5)
	wantRunningBalance(t, listedAccount(t, router, token, cash.ID), 2700.5)
	list := performJSONRequest[struct{ Transfers []models.Transfer }](t, router, http.MethodGet,
		fmt.Sprintf("/v1/transfers?account_id=%d&from=2026-12-01&to=2026-12-31", cash.ID), token, nil, http.StatusOK)
	if len(list.Transfers) != 1 || list.Transfers[0].Date != "2026-12-01" {
		t.Fatalf("list = %+v", list.Transfers)
	}

	// The CHECKs.
	if err := database.DB.Create(&models.Transfer{UserID: user.ID, FromAccountID: bank.ID, ToAccountID: cash.ID, Amount: 0, Date: "2026-12-01"}).Error; err == nil {
		t.Fatal("the CHECK let a ₹0 transfer in")
	}
	if err := database.DB.Create(&models.Transfer{UserID: user.ID, FromAccountID: bank.ID, ToAccountID: bank.ID, Amount: 100, Date: "2026-12-01"}).Error; err == nil {
		t.Fatal("the CHECK let an account transfer to itself")
	}
	// The keys: an account that does not exist is refused.
	if err := database.DB.Create(&models.Transfer{UserID: user.ID, FromAccountID: bank.ID, ToAccountID: 999999, Amount: 100, Date: "2026-12-01"}).Error; err == nil {
		t.Fatal("the foreign key let a transfer point at no account")
	}

	// The keys refuse to delete an account a transfer still names, even past
	// the handler; deleting the transfers first (as deleting the user does)
	// lets the accounts go.
	if err := database.DB.Exec("DELETE FROM accounts WHERE id = ?", cash.ID).Error; err == nil {
		t.Fatal("an account with a transfer was deleted")
	}
	if err := database.DB.Where("user_id = ?", user.ID).Delete(&models.Transfer{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Exec("DELETE FROM accounts WHERE user_id = ?", user.ID).Error; err != nil {
		t.Fatalf("deleting accounts once their transfers are gone: %v", err)
	}
}
