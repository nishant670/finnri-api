package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/payments"
)

func moneyWriteRequest(t *testing.T, router http.Handler, path, token, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Idempotency-Key", key)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func assertReplay(t *testing.T, first, repeat *httptest.ResponseRecorder) {
	t.Helper()
	if first.Code != 201 || repeat.Code != 200 || repeat.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("unexpected write %d %s and replay %d %s", first.Code, first.Body, repeat.Code, repeat.Body)
	}
}

func TestSplitBillKeySurvivesDeletionAndRejectsDifferentPayload(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	_, token := createPaidBillingTestUserSession(t)
	friend := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]string{"name": "Friend"}, http.StatusCreated)
	payload := map[string]any{
		"title": "Dinner", "total_amount": "100", "date": "2026-07-12",
		"participants": []map[string]any{{
			"friend_id": friend.ID, "share_amount": "50", "direction": splitDirectionFriendOwesUser,
		}},
	}
	const path = "/v1/split/bills"
	first := moneyWriteRequest(t, router, path, token, "bill-one", payload)
	assertReplay(t, first, moneyWriteRequest(t, router, path, token, "bill-one", payload))

	payload["title"] = "Lunch"
	if repeat := moneyWriteRequest(t, router, path, token, "bill-one", payload); repeat.Code != 409 {
		t.Fatalf("different bill should conflict: %s", repeat.Body)
	}
	payload["title"] = "Dinner"
	var bill models.SplitBill
	if err := json.Unmarshal(first.Body.Bytes(), &bill); err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]string](t, router, http.MethodDelete, fmt.Sprintf("%s/%d", path, bill.ID), token, nil, http.StatusOK)
	if repeat := moneyWriteRequest(t, router, path, token, "bill-one", payload); repeat.Code != 409 ||
		!strings.Contains(repeat.Body.String(), "idempotency_key_deleted") {
		t.Fatalf("deleted bill should not come back: %s", repeat.Body)
	}
}

func TestPostgresParallelSettlementKeyWritesOnce(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t)
	user, token := createPaidBillingTestUserSession(t)
	friend := performJSONRequest[models.SplitFriend](t, router, http.MethodPost, "/v1/split/friends", token,
		map[string]string{"name": "Friend"}, http.StatusCreated)
	payload := map[string]any{
		"friend_id": friend.ID, "amount": "25", "direction": settlementDirectionFriendPaidUser, "date": "2026-07-12",
	}
	responses := make(chan int, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 2 {
		wg.Go(func() {
			<-start
			response := moneyWriteRequest(t, router, "/v1/split/settlements", token, "settlement-one", payload)
			responses <- response.Code
		})
	}
	close(start)
	wg.Wait()
	first, second := <-responses, <-responses
	if min(first, second) != 200 || max(first, second) != 201 {
		t.Fatalf("unexpected settlement codes %d, %d", first, second)
	}
	var count int64
	if err := database.DB.Model(&models.SplitSettlement{}).Where("user_id = ?", user.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("wanted one settlement, got %d (%v)", count, err)
	}
}

func TestCardPaymentKeyAndRollback(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t)
	server := &Server{}
	router.POST("/v1/statements/:id/payments", AuthMiddleware(), server.recordCardStatementPayment)
	router.DELETE("/v1/statements/:id/payments/:paymentId", AuthMiddleware(), server.deleteCardStatementPayment)
	user, token := createPaidBillingTestUserSession(t)
	card := createTestCard(t, user.ID)
	bank := models.Account{UserID: user.ID, Type: "bank", Name: "Bank"}
	statement := models.CardStatement{
		UserID: user.ID, AccountID: card.ID, TotalDue: testMoney("400"), Status: statementStatusUnpaid,
		CycleStart: "2026-07-01", CycleEnd: "2026-07-31", StatementDate: "2026-07-31", DueDate: "2026-08-14",
	}
	if err := database.DB.Create(&bank).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.Create(&statement).Error; err != nil {
		t.Fatal(err)
	}
	failInsert := true
	if err := database.DB.Callback().Create().Before("gorm:create").Register("test:fail_payment", func(tx *gorm.DB) {
		if failInsert && tx.Statement.Table == "card_statement_payments" {
			tx.AddError(errors.New("test payment insert failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/v1/statements/%d/payments", statement.ID)
	payload := map[string]any{"amount": "100", "from_account_id": bank.ID, "paid_on": "2026-08-07"}
	if failed := moneyWriteRequest(t, router, path, token, "payment-one", payload); failed.Code != 500 {
		t.Fatalf("expected injected failure, got %d %s", failed.Code, failed.Body)
	}
	countDebits := func() int64 {
		var count int64
		if err := database.DB.Model(&models.Entry{}).Where("account_id = ?", bank.ID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	if countDebits() != 0 {
		t.Fatal("bank debit escaped the rolled back payment")
	}
	failInsert = false
	first := moneyWriteRequest(t, router, path, token, "payment-one", payload)
	assertReplay(t, first, moneyWriteRequest(t, router, path, token, "payment-one", payload))
	var response cardStatementResponse
	if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if countDebits() != 1 || response.PaidAmount != testMoney("100") || len(response.Payments) != 1 {
		t.Fatal("expected a single payment, bank debit and correct statement total")
	}
	performJSONRequest[cardStatementResponse](t, router, http.MethodDelete,
		fmt.Sprintf("%s/%d", path, response.Payments[0].ID), token, nil, http.StatusOK)
	if repeat := moneyWriteRequest(t, router, path, token, "payment-one", payload); repeat.Code != 409 || countDebits() != 0 {
		t.Fatalf("retry recreated a deleted payment: %d %s", repeat.Code, repeat.Body)
	}
}

func TestPostgresCaptureEventsShareOnePassAndGrant(t *testing.T) {
	usePostgresEntryKeyDB(t)
	router := smokeRouter(t, withRazorpay(newFakeRazorpay(t)))
	user, token := createBillingTestUserSession(t)
	seedPurchasablePlan(t, "audit-monthly", "monthly", 14900, 3600)
	order := startCheckout(t, router, token, "audit-monthly", http.StatusCreated)
	body := captureBody(order.OrderID, "pay_concurrent", 14900)
	stale := models.PaymentWebhookEvent{
		Provider: payments.ProviderRazorpay, EventID: "evt_capture", EventType: "payment.captured",
		Status: "received", UpdatedAt: time.Now().Add(-2 * legacyWebhookClaimAge),
	}
	if err := database.DB.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for id, event := range map[string]string{"evt_capture": "payment.captured", "evt_order": "order.paid"} {
		wg.Go(func() {
			<-start
			results <- postWebhook(t, router, strings.Replace(body, "payment.captured", event, 1), id).Code
		})
	}
	close(start)
	wg.Wait()
	if first, second := <-results, <-results; first != 200 || second != 200 {
		t.Fatalf("unexpected webhook codes %d, %d", first, second)
	}
	for _, model := range []any{&models.UserSubscription{}, &models.CreditGrant{}} {
		query := database.DB.Model(model).Where("user_id = ?", user.ID)
		if _, ok := model.(*models.CreditGrant); ok {
			query = query.Where("subscription_id IS NOT NULL")
		}
		var count int64
		if err := query.Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("expected one %T, got %d (%v)", model, count, err)
		}
	}
	if err := database.DB.First(&stale, stale.ID).Error; err != nil || stale.Status == "received" {
		t.Fatal("stale claim was not finalized")
	}
}

func TestWebhookCreditGrantFailureRollsBackCapture(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, withRazorpay(newFakeRazorpay(t)))
	user, token := createBillingTestUserSession(t)
	seedPurchasablePlan(t, "monthly", "monthly", 14900, 3600)
	order := startCheckout(t, router, token, "monthly", http.StatusCreated)
	failGrant := true
	if err := database.DB.Callback().Create().Before("gorm:create").Register("test:fail_grant", func(tx *gorm.DB) {
		if failGrant && tx.Statement.Table == "credit_grants" {
			tx.AddError(errors.New("test grant insert failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	body := captureBody(order.OrderID, "pay_retry", 14900)
	var logs bytes.Buffer
	func() {
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)
		if response := postWebhook(t, router, body, "evt_retry"); response.Code != 500 {
			t.Fatalf("expected failed grant, got %d %s", response.Code, response.Body)
		}
	}()
	output := logs.String()
	if strings.Count(output, `"operation":"webhook_processing_failed"`) != 1 ||
		!strings.Contains(output, `"route":"/v1/billing/webhook"`) ||
		!strings.Contains(output, `"error_kind":"*errors.errorString"`) {
		t.Fatalf("expected one webhook processing failure with a safe error kind, got %q", output)
	}
	if strings.Contains(output, "evt_retry") || strings.Contains(output, "test grant insert failure") {
		t.Fatal("webhook failure log contains the event ID or raw cause")
	}
	if payment := loadPayment(t, order.OrderID); payment.Status != models.PaymentStatusCreated {
		t.Fatal("capture survived a rolled back credit grant")
	}
	failGrant = false
	if response := postWebhook(t, router, body, "evt_retry"); response.Code != 200 ||
		!strings.Contains(response.Body.String(), "processed") {
		t.Fatalf("failed capture did not retry: %d %s", response.Code, response.Body)
	}
	if _, found, err := currentUserSubscription(user.ID); err != nil || !found {
		t.Fatalf("missing processed subscription: %v", err)
	}
}
