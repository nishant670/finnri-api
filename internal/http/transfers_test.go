package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

func transferRequest(t *testing.T, router *gin.Engine, method, target, token, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, target, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func decodeTransfer(t *testing.T, response *httptest.ResponseRecorder, want int) models.Transfer {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d, want %d, body = %s", response.Code, want, response.Body.String())
	}
	var transfer models.Transfer
	if err := json.Unmarshal(response.Body.Bytes(), &transfer); err != nil {
		t.Fatal(err)
	}
	return transfer
}

// rawJSON is a GET's body as generic JSON, to compare whole responses.
func rawJSON(t *testing.T, router *gin.Engine, token, target string) any {
	t.Helper()
	return performJSONRequest[any](t, router, http.MethodGet, target, token, nil, http.StatusOK)
}

// The gap this closes: moving money between your own accounts had no home,
// and logging it as a spend or as income bent every total. A transfer moves
// both balances by the same amount and leaves every spending and income
// figure exactly as it was.
func TestTransferMovesBothBalancesAndNoTotal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{
		"type": "bank", "name": "ICICI Bank", "last4": "8992", "current_balance": 50000,
	})
	wallet := createTestAccount(t, router, token, map[string]any{
		"type": "wallet", "name": "Paytm", "current_balance": 500,
	})
	today := time.Now().In(indiaLocation()).Format(apiDateLayout)
	// Some real spending and income this month, so the totals are not all zero.
	for _, entry := range []models.Entry{
		{Type: "expense", Amount: 120000, Category: "Food", Title: "Dinner"},
		{Type: "income", Amount: 5000000, Category: "Salary", Title: "Salary"},
	} {
		entry.UserID, entry.AccountID, entry.Date = user.ID, &bank.ID, today
		if err := database.DB.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 50000-1200+50000)

	targets := []string{
		"/v1/dashboard",
		"/v1/insights",
		"/v1/entries",
		"/v1/reports/transactions/summary",
		"/v1/money-check",
	}
	before := map[string]any{}
	for _, target := range targets {
		before[target] = rawJSON(t, router, token, target)
	}
	spentBefore := listedAccount(t, router, token, bank.ID).Summary

	created := decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "t-1", map[string]any{
		"from_account_id": bank.ID, "to_account_id": wallet.ID, "amount": 2000, "date": today, "note": " Top  up ",
	}), http.StatusCreated)
	if created.Amount != 200000 || created.Date != today || created.Note != "Top up" {
		t.Fatalf("created = %+v", created)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 98800-2000)
	wantRunningBalance(t, listedAccount(t, router, token, wallet.ID), 500+2000)

	for _, target := range targets {
		if after := rawJSON(t, router, token, target); !reflect.DeepEqual(before[target], after) {
			t.Fatalf("%s changed after a transfer:\nbefore %v\nafter  %v", target, before[target], after)
		}
	}
	spentAfter := listedAccount(t, router, token, bank.ID).Summary
	if spentAfter.SpentThisMonth != spentBefore.SpentThisMonth || spentAfter.ReceivedThisMonth != spentBefore.ReceivedThisMonth ||
		spentAfter.LifetimeSpent != spentBefore.LifetimeSpent || spentAfter.EntriesTotal != spentBefore.EntriesTotal {
		t.Fatalf("account figures moved: before %+v after %+v", spentBefore, spentAfter)
	}

	// A retried send returns the same transfer and moves nothing twice.
	replayed := decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "t-1", map[string]any{
		"from_account_id": bank.ID, "to_account_id": wallet.ID, "amount": 2000, "date": today, "note": " Top  up ",
	}), http.StatusOK)
	if replayed.ID != created.ID {
		t.Fatalf("replay made transfer %d, want %d", replayed.ID, created.ID)
	}
	wantRunningBalance(t, listedAccount(t, router, token, wallet.ID), 2500)

	// Edit: the amount and the direction follow.
	updated := decodeTransfer(t, transferRequest(t, router, http.MethodPut, fmt.Sprintf("/v1/transfers/%d", created.ID), token, "", map[string]any{
		"from_account_id": wallet.ID, "to_account_id": bank.ID, "amount": 300, "date": today,
	}), http.StatusOK)
	if updated.FromAccountID != wallet.ID || updated.Note != "" {
		t.Fatalf("updated = %+v", updated)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 98800+300)
	wantRunningBalance(t, listedAccount(t, router, token, wallet.ID), 500-300)

	// Typing today's balance still works back to the right opening.
	performJSONRequest[accountWithSummary](t, router, http.MethodPost, fmt.Sprintf("/v1/accounts/%d/balance", wallet.ID), token,
		map[string]any{"current_balance": 1000}, http.StatusOK)
	wantRunningBalance(t, listedAccount(t, router, token, wallet.ID), 1000)

	// Listed on both accounts' pages.
	for _, id := range []uint{bank.ID, wallet.ID} {
		list := performJSONRequest[struct{ Transfers []models.Transfer }](t, router, http.MethodGet,
			fmt.Sprintf("/v1/transfers?account_id=%d", id), token, nil, http.StatusOK)
		if len(list.Transfers) != 1 || list.Transfers[0].ID != created.ID {
			t.Fatalf("transfers for %d = %+v", id, list.Transfers)
		}
	}

	// An account with a transfer cannot be deleted out from under it.
	if response := performRawRequest(t, router, http.MethodDelete, fmt.Sprintf("/v1/accounts/%d", wallet.ID), token, nil); response.Code != http.StatusConflict {
		t.Fatalf("delete account with a transfer = %d %s", response.Code, response.Body.String())
	}

	// Delete: both balances go back.
	if response := performRawRequest(t, router, http.MethodDelete, fmt.Sprintf("/v1/transfers/%d", created.ID), token, nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", response.Code, response.Body.String())
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 98800)
	wantRunningBalance(t, listedAccount(t, router, token, wallet.ID), 1000+300)
	if response := performRawRequest(t, router, http.MethodDelete, fmt.Sprintf("/v1/transfers/%d", created.ID), token, nil); response.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", response.Code)
	}
	// The key now names a deleted transfer: no silent second one.
	if response := transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "t-1", map[string]any{
		"from_account_id": bank.ID, "to_account_id": wallet.ID, "amount": 2000, "date": today, "note": " Top  up ",
	}); response.Code != http.StatusConflict {
		t.Fatalf("reused key after delete = %d", response.Code)
	}
}

func TestTransferEndsMustHoldMoney(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)
	_, otherToken := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 1000})
	cash := createTestAccount(t, router, token, map[string]any{"type": "cash", "name": "Cash"})
	card := createTestAccount(t, router, token, map[string]any{"type": "credit_card", "name": "HDFC Millennia", "credit_limit": 100000})
	payLater := createTestAccount(t, router, token, map[string]any{"type": "credit_card", "credit_kind": "pay_later", "name": "LazyPay", "credit_limit": 20000})
	debit := createTestAccount(t, router, token, map[string]any{"type": "debit_card", "name": "ICICI Debit", "linked_account_id": bank.ID})
	theirs := createTestAccount(t, router, otherToken, map[string]any{"type": "bank", "name": "Someone else"})

	for name, test := range map[string]struct {
		body  map[string]any
		field string
		text  string
	}{
		"credit card":    {map[string]any{"from_account_id": bank.ID, "to_account_id": card.ID}, "to_account_id", "Pay bill"},
		"pay later":      {map[string]any{"from_account_id": payLater.ID, "to_account_id": bank.ID}, "from_account_id", "pay later"},
		"linked debit":   {map[string]any{"from_account_id": debit.ID, "to_account_id": cash.ID}, "from_account_id", "move money from ICICI Bank"},
		"same account":   {map[string]any{"from_account_id": bank.ID, "to_account_id": bank.ID}, "to_account_id", "different"},
		"someone else's": {map[string]any{"from_account_id": bank.ID, "to_account_id": theirs.ID}, "to_account_id", "not one of your"},
		"missing end":    {map[string]any{"to_account_id": bank.ID}, "from_account_id", "required"},
		"zero amount":    {map[string]any{"from_account_id": bank.ID, "to_account_id": cash.ID, "amount": 0}, "amount", "greater than zero"},
		"bad date":       {map[string]any{"from_account_id": bank.ID, "to_account_id": cash.ID, "date": "11/12/2026"}, "date", "date like"},
		"note too long":  {map[string]any{"from_account_id": bank.ID, "to_account_id": cash.ID, "note": strings.Repeat("a", 201)}, "note", "200"},
	} {
		body := map[string]any{"amount": 100, "date": "2026-12-01"}
		for key, value := range test.body {
			body[key] = value
		}
		response := transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "", body)
		var problem struct {
			Error  string
			Fields map[string]string
		}
		_ = json.Unmarshal(response.Body.Bytes(), &problem)
		if response.Code != http.StatusUnprocessableEntity || problem.Error != "invalid_transfer" ||
			!strings.Contains(problem.Fields[test.field], test.text) {
			t.Fatalf("%s: %d %s", name, response.Code, response.Body.String())
		}
	}

	// Another user's transfer is not found, not changed.
	mine := decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "", map[string]any{
		"from_account_id": bank.ID, "to_account_id": cash.ID, "amount": 100, "date": "2026-12-01",
	}), http.StatusCreated)
	if response := performRawRequest(t, router, http.MethodGet, fmt.Sprintf("/v1/transfers/%d", mine.ID), otherToken, nil); response.Code != http.StatusNotFound {
		t.Fatalf("other user's get = %d", response.Code)
	}
	if response := performRawRequest(t, router, http.MethodDelete, fmt.Sprintf("/v1/transfers/%d", mine.ID), otherToken, nil); response.Code != http.StatusNotFound {
		t.Fatalf("other user's delete = %d", response.Code)
	}

	// An end of a transfer cannot turn into a credit card: card figures never
	// read transfers, so the moved money would vanish from both sides.
	problem := performJSONRequest[struct{ Fields map[string]string }](t, router, http.MethodPut,
		fmt.Sprintf("/v1/accounts/%d", cash.ID), token, map[string]any{"type": "credit_card", "name": "Cash"}, http.StatusUnprocessableEntity)
	if !strings.Contains(problem.Fields["type"], "transfers") {
		t.Fatalf("type change fields = %v", problem.Fields)
	}
}

// A debit card that was a transfer end before it was linked: its transfers
// roll into the bank's balance with its entries, and linking does not move
// the bank's figure.
func TestTransfersOfALaterLinkedCardRollIntoItsBank(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 10000})
	debit := createTestAccount(t, router, token, map[string]any{"type": "debit_card", "name": "ICICI Debit"})
	cash := createTestAccount(t, router, token, map[string]any{"type": "cash", "name": "Cash", "current_balance": 0})
	// Saved straight to the table: the API would refuse it once linked, and
	// this is the "before linking" history.
	if err := database.DB.Create(&models.Transfer{UserID: user.ID, FromAccountID: debit.ID, ToAccountID: cash.ID, Amount: 50000, Date: "2026-12-01"}).Error; err != nil {
		t.Fatal(err)
	}
	updateTestAccount(t, router, token, debit.ID, map[string]any{"type": "debit_card", "name": "ICICI Debit", "linked_account_id": bank.ID})
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 10000)
	// Deleting the old transfer gives the ₹500 back to the bank's pot.
	var transfer models.Transfer
	database.DB.Where("user_id = ?", user.ID).First(&transfer)
	if response := performRawRequest(t, router, http.MethodDelete, fmt.Sprintf("/v1/transfers/%d", transfer.ID), token, nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", response.Code)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 10500)
}
