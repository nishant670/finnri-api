package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// On real PostgreSQL (TEST_POSTGRES_DSN): migration 0092's column, CHECK and
// foreign key apply, the handlers' writes satisfy them, and the database
// itself refuses what the handlers refuse. SQLite applies none of these.
func TestPostgresAccountLinkSchemaAndFlow(t *testing.T) {
	usePostgresEntryKeyDB(t)
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 113535})
	card := createTestAccount(t, router, token, map[string]any{"type": "debit_card", "name": "ICICI Debit", "current_balance": 113535})
	seedLedgerEntry(t, user.ID, card.ID, "expense", 200000)
	updateTestAccount(t, router, token, card.ID, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "linked_account_id": bank.ID,
	})
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 113535)
	seedLedgerEntry(t, user.ID, card.ID, "expense", 50000)
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 113035)

	// The CHECK: only a debit card or UPI account may link, and not to itself.
	wallet := seedLedgerAccount(t, user.ID, "wallet")
	if err := database.DB.Model(&models.Account{}).Where("id = ?", wallet.ID).
		Update("linked_account_id", bank.ID).Error; err == nil {
		t.Fatal("the CHECK let a wallet link to a bank account")
	}
	if err := database.DB.Model(&models.Account{}).Where("id = ?", card.ID).
		Update("linked_account_id", card.ID).Error; err == nil {
		t.Fatal("the CHECK let an account link to itself")
	}

	// The foreign key unlinks rather than blocks, even past the handler.
	if err := database.DB.Exec("DELETE FROM accounts WHERE id = ?", bank.ID).Error; err != nil {
		t.Fatalf("deleting a bank account with a linked card: %v", err)
	}
	var stored models.Account
	if err := database.DB.First(&stored, card.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.LinkedAccountID != nil {
		t.Fatalf("the card still points at a deleted account: %v", *stored.LinkedAccountID)
	}

	// And through the handler, on a second pair.
	second := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "HDFC Bank"})
	upi := createTestAccount(t, router, token, map[string]any{"type": "upi", "name": "GPay", "linked_account_id": second.ID})
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/accounts/%d", second.ID), token, nil, http.StatusOK)
	if got := listedAccount(t, router, token, upi.ID); got.LinkedAccountID != nil {
		t.Fatalf("GPay still points at a deleted account: %v", *got.LinkedAccountID)
	}
}
