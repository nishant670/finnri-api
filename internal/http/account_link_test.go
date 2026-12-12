package http

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

func createTestAccount(t *testing.T, router *gin.Engine, token string, body map[string]any) models.Account {
	t.Helper()
	return performJSONRequest[models.Account](t, router, http.MethodPost, "/v1/accounts", token, body, http.StatusCreated)
}

func updateTestAccount(t *testing.T, router *gin.Engine, token string, id uint, body map[string]any) models.Account {
	t.Helper()
	return performJSONRequest[models.Account](t, router, http.MethodPut,
		fmt.Sprintf("/v1/accounts/%d", id), token, body, http.StatusOK)
}

func listedAccount(t *testing.T, router *gin.Engine, token string, id uint) accountWithSummary {
	t.Helper()
	accounts := performJSONRequest[[]accountWithSummary](t, router, http.MethodGet, "/v1/accounts", token, nil, http.StatusOK)
	for _, account := range accounts {
		if account.ID == id {
			return account
		}
	}
	t.Fatalf("account %d is not in the list", id)
	return accountWithSummary{}
}

func wantRunningBalance(t *testing.T, account accountWithSummary, want float64) {
	t.Helper()
	if account.Summary.RunningBalance == nil || *account.Summary.RunningBalance != want {
		t.Fatalf("%s running balance = %v, want %v", account.Name, account.Summary.RunningBalance, want)
	}
}

// The device report this exists for: ICICI Bank and its debit card each showed
// ₹1,13,535 and Money added them to ₹2,27,070. Linked, the card holds nothing,
// the bank account's figure does not move, and the card's spends come off it.
func TestLinkedDebitCardSpendsComeOffItsBankAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{
		"type": "bank", "name": "ICICI Bank", "last4": "8992", "current_balance": 113535,
	})
	card := createTestAccount(t, router, token, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "last4": "1136", "current_balance": 113535,
	})
	// Logged against the card before anyone said where it pays from.
	seedLedgerEntry(t, user.ID, card.ID, "expense", 200000)

	linked := updateTestAccount(t, router, token, card.ID, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "last4": "1136", "linked_account_id": bank.ID,
	})
	if linked.LinkedAccountID == nil || *linked.LinkedAccountID != bank.ID {
		t.Fatalf("linked_account_id = %v, want %d", linked.LinkedAccountID, bank.ID)
	}
	if linked.Balance != 0 || linked.BalanceTracked {
		t.Fatalf("a linked card must hold no balance, got %s tracked=%v", linked.Balance, linked.BalanceTracked)
	}

	// Linking moves nothing: the bank balance the user typed still stands.
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 113535)
	if got := listedAccount(t, router, token, card.ID); got.Summary.RunningBalance != nil {
		t.Fatalf("a linked card must not report a balance, got %v", *got.Summary.RunningBalance)
	}

	// A spend on the card from now on comes off the bank account.
	seedLedgerEntry(t, user.ID, card.ID, "expense", 50000)
	got := listedAccount(t, router, token, bank.ID)
	wantRunningBalance(t, got, 113035)
	if got.Summary.Linked == nil || got.Summary.Linked.Accounts != 1 || got.Summary.Linked.LifetimeSpent != 2500 {
		t.Fatalf("linked ways = %+v, want 1 account and ₹2,500 spent", got.Summary.Linked)
	}
	// The bank account's own figures stay its own, so adding accounts up
	// never counts the card's spends twice.
	if got.Summary.LifetimeSpent != 0 || got.Summary.EntriesTotal != 0 {
		t.Fatalf("bank own lifetime spent = %v entries = %d, want 0 and 0", got.Summary.LifetimeSpent, got.Summary.EntriesTotal)
	}
	// The card still knows what went through it.
	if cardNow := listedAccount(t, router, token, card.ID); cardNow.Summary.LifetimeSpent != 2500 {
		t.Fatalf("card lifetime spent = %v, want 2500", cardNow.Summary.LifetimeSpent)
	}

	// Unlinking moves nothing either, and the card comes back with no balance.
	unlinked := updateTestAccount(t, router, token, card.ID, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "last4": "1136", "linked_account_id": 0,
	})
	if unlinked.LinkedAccountID != nil {
		t.Fatalf("linked_account_id = %v after unlinking, want none", *unlinked.LinkedAccountID)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 113035)
	if got := listedAccount(t, router, token, card.ID); got.Summary.RunningBalance != nil {
		t.Fatalf("an unlinked card with no balance entered must not report one, got %v", *got.Summary.RunningBalance)
	}
	// From here the card's spends are its own again.
	seedLedgerEntry(t, user.ID, card.ID, "expense", 10000)
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 113035)
}

// An older app does not know the field. It sends the whole account back on
// every edit, balance included, and must neither unlink the card nor give it a
// balance again.
func TestAnOlderClientsEditKeepsTheLinkAndNoBalance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "HDFC Bank", "current_balance": 50000})
	upi := createTestAccount(t, router, token, map[string]any{
		"type": "upi", "name": "GPay", "linked_account_id": bank.ID,
	})

	renamed := updateTestAccount(t, router, token, upi.ID, map[string]any{
		"type": "upi", "name": "Google Pay", "balance": 750,
	})
	if renamed.LinkedAccountID == nil || *renamed.LinkedAccountID != bank.ID {
		t.Fatalf("an edit without the field unlinked the account: %v", renamed.LinkedAccountID)
	}
	if renamed.Balance != 0 || renamed.BalanceTracked {
		t.Fatalf("an edit gave a linked account a balance: %s tracked=%v", renamed.Balance, renamed.BalanceTracked)
	}
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 50000)
}

// Someone who kept their balance on "UPI" and none on the bank account must
// not lose the figure by linking: the money was the bank account's all along.
func TestLinkingCarriesALoneBalanceToTheBankAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "Kotak"})
	upi := createTestAccount(t, router, token, map[string]any{"type": "upi", "name": "PhonePe", "current_balance": 20000})
	seedLedgerEntry(t, user.ID, upi.ID, "expense", 150000)  // ₹1,500 by UPI
	seedLedgerEntry(t, user.ID, bank.ID, "income", 1000000) // ₹10,000 into the bank

	if before := listedAccount(t, router, token, bank.ID); before.Summary.RunningBalance != nil {
		t.Fatalf("the bank account should start without a balance, got %v", *before.Summary.RunningBalance)
	}
	updateTestAccount(t, router, token, upi.ID, map[string]any{
		"type": "upi", "name": "PhonePe", "linked_account_id": bank.ID,
	})
	// What UPI showed the moment before: 20,000 − 1,500.
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 18500)
}

// Moving a card from one bank account to another leaves both balances where
// they were.
func TestRelinkingMovesNeitherBankBalance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	first := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "SBI", "current_balance": 40000})
	second := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "Axis", "current_balance": 9000})
	card := createTestAccount(t, router, token, map[string]any{
		"type": "debit_card", "name": "Debit", "linked_account_id": first.ID,
	})
	seedLedgerEntry(t, user.ID, card.ID, "expense", 300000)
	wantRunningBalance(t, listedAccount(t, router, token, first.ID), 37000)

	updateTestAccount(t, router, token, card.ID, map[string]any{
		"type": "debit_card", "name": "Debit", "linked_account_id": second.ID,
	})
	wantRunningBalance(t, listedAccount(t, router, token, first.ID), 37000)
	wantRunningBalance(t, listedAccount(t, router, token, second.ID), 9000)

	seedLedgerEntry(t, user.ID, card.ID, "expense", 100000)
	wantRunningBalance(t, listedAccount(t, router, token, first.ID), 37000)
	wantRunningBalance(t, listedAccount(t, router, token, second.ID), 8000)
}

// "Balance today" on a bank account is what the bank says it holds, linked
// card spends already gone from it.
func TestBankBalanceIsWorkedBackAcrossItsLinkedWays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 10000})
	card := createTestAccount(t, router, token, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "linked_account_id": bank.ID,
	})
	seedLedgerEntry(t, user.ID, card.ID, "expense", 250000)

	got := performJSONRequest[accountWithSummary](t, router, http.MethodPost,
		fmt.Sprintf("/v1/accounts/%d/balance", bank.ID), token,
		map[string]any{"current_balance": 42000}, http.StatusOK)
	wantRunningBalance(t, got, 42000)
	wantRunningBalance(t, listedAccount(t, router, token, bank.ID), 42000)

	// The card itself takes no balance, by either door.
	performJSONRequest[map[string]any](t, router, http.MethodPost,
		fmt.Sprintf("/v1/accounts/%d/balance", card.ID), token,
		map[string]any{"current_balance": 100}, http.StatusUnprocessableEntity)
	performJSONRequest[map[string]any](t, router, http.MethodPut,
		fmt.Sprintf("/v1/accounts/%d", card.ID), token,
		map[string]any{"type": "debit_card", "name": "ICICI Debit", "current_balance": 100},
		http.StatusUnprocessableEntity)
}

func TestAccountLinkIsOnlyFromAWayToPayToTheUsersOwnBankAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)
	stranger, _ := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank"})
	creditCard := createTestAccount(t, router, token, map[string]any{"type": "credit_card", "name": "OneCard"})
	upi := createTestAccount(t, router, token, map[string]any{"type": "upi", "name": "GPay", "linked_account_id": bank.ID})
	theirBank := seedLedgerAccount(t, stranger.ID, "bank")

	refused := func(name string, body map[string]any, field string) {
		t.Helper()
		response := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/accounts", token, body, http.StatusUnprocessableEntity)
		fields, _ := response["fields"].(map[string]any)
		if _, ok := fields[field]; !ok {
			t.Fatalf("%s: fields = %v, want %q refused", name, response["fields"], field)
		}
	}
	refused("a wallet cannot link", map[string]any{"type": "wallet", "name": "Paytm", "linked_account_id": bank.ID}, "linked_account_id")
	refused("a bank account cannot link", map[string]any{"type": "bank", "name": "Second", "linked_account_id": bank.ID}, "linked_account_id")
	refused("not to a credit card", map[string]any{"type": "upi", "name": "UPI", "linked_account_id": creditCard.ID}, "linked_account_id")
	refused("not to another way to pay", map[string]any{"type": "debit_card", "name": "Debit", "linked_account_id": upi.ID}, "linked_account_id")
	refused("not to someone else's account", map[string]any{"type": "upi", "name": "UPI", "linked_account_id": theirBank.ID}, "linked_account_id")
	refused("not to an account that does not exist", map[string]any{"type": "upi", "name": "UPI", "linked_account_id": 999999}, "linked_account_id")
	refused("no balance on a linked account", map[string]any{
		"type": "upi", "name": "UPI", "linked_account_id": bank.ID, "current_balance": 10,
	}, "current_balance")

	// A bank account cannot become something else while ways to pay hang off it.
	response := performJSONRequest[map[string]any](t, router, http.MethodPut,
		fmt.Sprintf("/v1/accounts/%d", bank.ID), token,
		map[string]any{"type": "wallet", "name": "ICICI Bank"}, http.StatusUnprocessableEntity)
	if fields, _ := response["fields"].(map[string]any); fields["type"] == nil {
		t.Fatalf("fields = %v, want type refused", response["fields"])
	}

	// A linked account that changes into a type with no link drops it.
	changed := updateTestAccount(t, router, token, upi.ID, map[string]any{"type": "wallet", "name": "GPay"})
	if changed.LinkedAccountID != nil {
		t.Fatalf("a wallet kept a link: %v", *changed.LinkedAccountID)
	}
}

func TestDeletingABankAccountUnlinksItsWaysToPay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "current_balance": 5000})
	card := createTestAccount(t, router, token, map[string]any{
		"type": "debit_card", "name": "ICICI Debit", "linked_account_id": bank.ID,
	})
	seedLedgerEntry(t, user.ID, card.ID, "expense", 10000)

	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/accounts/%d", bank.ID), token, nil, http.StatusOK)

	var stored models.Account
	if err := database.DB.First(&stored, card.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.LinkedAccountID != nil {
		t.Fatalf("the card still points at a deleted account: %v", *stored.LinkedAccountID)
	}
}

// One default per payment method: making a bank account the default used to
// take the flag off the user's favourite card.
func TestDefaultIsPerPaymentMethod(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)

	isDefault := func(id uint) bool {
		t.Helper()
		return listedAccount(t, router, token, id).IsDefault
	}

	// The very first account is the default, as before.
	card := createTestAccount(t, router, token, map[string]any{"type": "credit_card", "name": "OneCard"})
	if !card.IsDefault {
		t.Fatal("the first account should be the default")
	}
	bank := createTestAccount(t, router, token, map[string]any{"type": "bank", "name": "ICICI Bank", "is_default": true})
	if !isDefault(card.ID) || !isDefault(bank.ID) {
		t.Fatalf("card default = %v, bank default = %v; want both", isDefault(card.ID), isDefault(bank.ID))
	}

	// A second default among bank accounts replaces the first. A debit card is
	// paid through Bank Account too, so it shares that default.
	debit := createTestAccount(t, router, token, map[string]any{"type": "debit_card", "name": "ICICI Debit", "is_default": true})
	if isDefault(bank.ID) || !isDefault(debit.ID) || !isDefault(card.ID) {
		t.Fatalf("bank = %v, debit = %v, card = %v; want false, true, true",
			isDefault(bank.ID), isDefault(debit.ID), isDefault(card.ID))
	}
	updateTestAccount(t, router, token, bank.ID, map[string]any{"type": "bank", "name": "ICICI Bank", "is_default": true})
	if !isDefault(bank.ID) || isDefault(debit.ID) || !isDefault(card.ID) {
		t.Fatalf("bank = %v, debit = %v, card = %v; want true, false, true",
			isDefault(bank.ID), isDefault(debit.ID), isDefault(card.ID))
	}

	// Turning the flag off is honoured, and touches no other method.
	updateTestAccount(t, router, token, bank.ID, map[string]any{"type": "bank", "name": "ICICI Bank", "is_default": false})
	if isDefault(bank.ID) || !isDefault(card.ID) {
		t.Fatalf("bank = %v, card = %v; want false, true", isDefault(bank.ID), isDefault(card.ID))
	}

	// Deleting a default passes it to the oldest account paid the same way.
	second := createTestAccount(t, router, token, map[string]any{"type": "credit_card", "name": "HDFC Card"})
	performJSONRequest[map[string]any](t, router, http.MethodDelete,
		fmt.Sprintf("/v1/accounts/%d", card.ID), token, nil, http.StatusOK)
	if !isDefault(second.ID) || isDefault(bank.ID) {
		t.Fatalf("second card = %v, bank = %v; want true, false", isDefault(second.ID), isDefault(bank.ID))
	}
}

func TestAccountDefaultGroupFollowsThePaymentMode(t *testing.T) {
	for accountType, want := range map[string][]string{
		"bank":        {"bank", "debit_card"},
		"debit_card":  {"bank", "debit_card"},
		"credit_card": {"credit_card"},
		"upi":         {"upi"},
		"wallet":      {"wallet"},
		"cash":        {"cash"},
		"other":       {"other"},
	} {
		got := models.AccountDefaultGroup(accountType)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("default group for %s = %v, want %v", accountType, got, want)
		}
	}
}
