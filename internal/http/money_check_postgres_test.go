package http

import (
	"net/http"
	"strings"
	"testing"

	"finnri/internal/database"
	"finnri/internal/models"
)

// money_check_decisions, its CHECKs and unique key come from runtime SQL,
// which SQLite never runs. This proves them on PostgreSQL, along with the
// check's own queries and the upsert with its JSON snapshot.
func TestPostgresMoneyCheckSchemaAndFlow(t *testing.T) {
	usePostgresEntryKeyDB(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	auth := performJSONRequest[AuthResponse](
		t, router, http.MethodPost, "/v1/auth/guest", "", map[string]string{"device_id": "pg-money-check"}, http.StatusOK,
	)
	userID := auth.User.ID

	// One of every check, so each query runs on PostgreSQL.
	mcEntry(t, userID, "2026-11-03", "Swiggy", 486, withMerchant("Swiggy"))
	mcEntry(t, userID, "2026-11-03", "Swiggy", 486, withMerchant("Swiggy"))
	mcEntry(t, userID, "2026-11-12", "Late fee", 700)
	mcSubscriptionWithPayment(t, userID, 499, 649, subscriptionOccurrenceConfirmed)
	for _, date := range []string{"2026-08-03", "2026-09-03", "2026-10-03"} {
		mcEntry(t, userID, date, "Airtel broadband", 799, withMerchant("Airtel"), withCategory("Bills"))
	}
	card := models.Account{UserID: userID, Name: "Regalia", Type: "credit_card", AnnualFee: mcRupees(2500), FeeMonth: "November"}
	if err := database.DB.Create(&card).Error; err != nil {
		t.Fatal(err)
	}
	friend := models.SplitFriend{UserID: userID, Name: "Rahul"}
	if err := database.DB.Create(&friend).Error; err != nil {
		t.Fatal(err)
	}
	mcSplitBill(t, userID, friend.ID, "2026-10-01", 500)

	check := performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check", auth.Token, nil, http.StatusOK)
	kinds := map[string]bool{}
	for _, finding := range check.Findings {
		kinds[finding.Kind] = true
	}
	for _, kind := range []string{moneyCheckKindFees, moneyCheckKindDuplicate, moneyCheckKindPriceRise, moneyCheckKindMissing, moneyCheckKindOwed} {
		if !kinds[kind] {
			t.Fatalf("missing %s in %v", kind, mcKeys(check.Findings))
		}
	}
	if check.FeesYTD != 3200 {
		t.Fatalf("fees_ytd = %v", check.FeesYTD)
	}

	// The upsert, with a snapshot, twice.
	dup := check.Findings[0].Key
	for _, decision := range []string{"dismissed", "fixed"} {
		performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", auth.Token,
			map[string]any{"key": dup, "decision": decision}, http.StatusOK)
	}
	var saved models.MoneyCheckDecision
	if err := database.DB.Where("user_id = ? AND finding_key = ?", userID, dup).First(&saved).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Decision != "fixed" || saved.Month != "2026-11" || saved.Finding == nil || !strings.Contains(*saved.Finding, dup) {
		t.Fatalf("saved = %+v", saved)
	}

	// The database refuses what the handler refuses.
	for name, statement := range map[string]string{
		"bad decision":           "INSERT INTO money_check_decisions (user_id, finding_key, decision) VALUES (?, 'x', 'maybe')",
		"snoozed without a date": "INSERT INTO money_check_decisions (user_id, finding_key, decision) VALUES (?, 'y', 'snoozed')",
		"same key twice":         "INSERT INTO money_check_decisions (user_id, finding_key, decision) VALUES (?, '" + dup + "', 'dismissed')",
	} {
		if err := database.DB.Exec(statement, userID).Error; err == nil {
			t.Fatalf("%s: expected the database to refuse it", name)
		}
	}

	// The user key cascades.
	other := moneyCheckTestUser(t)
	if err := database.DB.Exec("INSERT INTO money_check_decisions (user_id, finding_key, decision) VALUES (?, 'z', 'dismissed')", other.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Exec("DELETE FROM users WHERE id = ?", other.ID).Error; err != nil {
		t.Fatalf("delete user: %v", err)
	}
	var left int64
	database.DB.Model(&models.MoneyCheckDecision{}).Where("user_id = ?", other.ID).Count(&left)
	if left != 0 {
		t.Fatalf("%d decisions outlived their user", left)
	}
}
