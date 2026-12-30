package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finnri/internal/ai"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// madeUpLetter is a letter in the shape banks print, with invented figures:
// ₹60,000.40 at 1.33% a month for six months, every month rounded to the
// rupee, and extra days' interest in the first.
func madeUpLetter(t *testing.T, first string) map[string]any {
	t.Helper()
	start, err := time.Parse(apiDateLayout, first)
	if err != nil {
		t.Fatal(err)
	}
	const emi = 10472.0
	balance := 60000.40
	rows := []map[string]any{}
	for month := range 6 {
		interest := math.Round(balance * 0.0133)
		principal := emi - interest
		if month == 0 {
			interest += 480
		}
		if month == 5 {
			principal = math.Round(balance)
		}
		balance -= principal
		rows = append(rows, map[string]any{
			"number": month + 1, "date": start.AddDate(0, month, 0).Format(apiDateLayout),
			"principal": principal, "interest": interest, "instalment": principal + interest,
		})
	}
	return map[string]any{
		"is_emi_document": true, "issuer": "Example Bank", "card_last4": "4321",
		"loan_amount": 60000.40, "tenure_months": 6, "emi_amount": emi, "monthly_rate_pct": 1.33,
		"emi_excludes_gst": true, "gst_pct": 18, "processing_fee": 299,
		"converted_on": start.AddDate(0, -1, 5).Format(apiDateLayout), "schedule": rows,
	}
}

func readFacts(t *testing.T, letter map[string]any, text string) (emiLetterReading, bool) {
	t.Helper()
	raw, err := json.Marshal(letter)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := decodeEMILetter(raw)
	if err != nil {
		t.Fatal(err)
	}
	return interpretEMILetter(facts, text)
}

func TestEMILetterKeepsTheBanksOwnMonths(t *testing.T) {
	reading, ok := readFacts(t, madeUpLetter(t, "2026-12-16"), "")
	if !ok || reading.ScheduleSource != emiScheduleFromLetter || len(reading.Warnings) != 0 {
		t.Fatalf("reading %#v", reading)
	}
	first, second := reading.Schedule[0], reading.Schedule[1]
	// ₹798 and ₹480 of interest, and 18% of it.
	if first.Interest != rupees(1278) || first.Charges != models.Money(23004) || first.Amount != first.Principal+first.Interest+first.Charges {
		t.Fatalf("first month %#v", first)
	}
	if second.Date != "2027-01-16" || *reading.AnnualRatePct != 15.96 || reading.EMIAmount != rupees(10472) {
		t.Fatalf("second %#v, rate %v", second, *reading.AnnualRatePct)
	}
	if reading.FeeWithGST != models.Money(35282) || reading.FirstInstallment != "2026-12-16" {
		t.Fatalf("fee %s first %s", reading.FeeWithGST, reading.FirstInstallment)
	}
}

// No two banks send the same thing. Each of these is one difference from the
// letter above.
func TestEMILetterOtherLayouts(t *testing.T) {
	rows := func(letter map[string]any) []map[string]any { return letter["schedule"].([]map[string]any) }
	for name, test := range map[string]struct {
		change func(map[string]any)
		source string
		check  func(emiLetterReading) bool
	}{
		"no table": {func(l map[string]any) { l["schedule"] = nil; l["first_emi_on"] = "2026-12-16" }, emiScheduleWorkedOut,
			func(r emiLetterReading) bool { return len(r.Schedule) == 6 && r.Schedule[5].Date == "2027-05-16" }},
		"no table and no rate": {func(l map[string]any) {
			l["schedule"], l["monthly_rate_pct"], l["first_emi_on"] = nil, nil, "2026-12-16"
		}, emiScheduleWorkedOut, func(r emiLetterReading) bool { return math.Abs(*r.AnnualRatePct-15.96) < 0.3 }},
		"a yearly rate": {func(l map[string]any) { l["monthly_rate_pct"], l["annual_rate_pct"] = nil, 15.96 }, emiScheduleFromLetter,
			func(r emiLetterReading) bool { return *r.AnnualRatePct == 15.96 }},
		"a monthly rate read as yearly": {func(l map[string]any) { l["monthly_rate_pct"], l["annual_rate_pct"] = nil, 1.33 }, emiScheduleFromLetter,
			func(r emiLetterReading) bool { return math.Abs(*r.AnnualRatePct-15.96) < 0.3 }},
		"no cost": {func(l map[string]any) {
			l["schedule"], l["monthly_rate_pct"], l["first_emi_on"] = nil, nil, "2026-12-16"
			l["loan_amount"], l["emi_amount"], l["emi_excludes_gst"], l["gst_pct"] = 60000, 10000, nil, nil
		}, emiScheduleWorkedOut, func(r emiLetterReading) bool {
			return *r.AnnualRatePct == 0 && r.GSTPct == 0 && r.Schedule[0].Amount == rupees(10000)
		}},
		"no principal column": {func(l map[string]any) {
			for _, row := range rows(l) {
				row["principal"] = nil
			}
		}, emiScheduleFromLetter, func(r emiLetterReading) bool { return r.Schedule[1].Principal > 0 }},
		"instalments with GST in them": {func(l map[string]any) {
			for _, row := range rows(l) {
				row["instalment"] = math.Round((row["principal"].(float64)+row["interest"].(float64)*1.18)*100) / 100
			}
		}, emiScheduleFromLetter, func(r emiLetterReading) bool { return r.Schedule[0].Interest == rupees(1278) }},
		"dates only for the first": {func(l map[string]any) {
			l["first_emi_on"] = "2026-12-16"
			for _, row := range rows(l) {
				row["date"] = nil
			}
		}, emiScheduleFromLetter, func(r emiLetterReading) bool { return r.Schedule[1].Date == "2027-01-16" }},
		"no totals above the table": {func(l map[string]any) { l["loan_amount"], l["tenure_months"], l["emi_amount"] = nil, nil, nil }, emiScheduleFromLetter,
			func(r emiLetterReading) bool {
				return r.Principal == rupees(60000) && r.TenureMonths == 6 && r.EMIAmount == rupees(10472)
			}},
		"GST included": {func(l map[string]any) { l["emi_excludes_gst"] = false }, emiScheduleFromLetter,
			func(r emiLetterReading) bool { return r.GSTPct == 0 && r.Schedule[0].Charges == 0 }},
		"GST not mentioned": {func(l map[string]any) { l["emi_excludes_gst"], l["gst_pct"] = nil, nil }, emiScheduleFromLetter,
			func(r emiLetterReading) bool { return r.GSTPct == 0 && len(r.Warnings) == 1 }},
		"a row missing": {func(l map[string]any) { l["schedule"] = rows(l)[:5]; l["first_emi_on"] = "2026-12-16" }, emiScheduleWorkedOut,
			func(r emiLetterReading) bool { return len(r.Schedule) == 6 && len(r.Warnings) == 1 }},
		"a principal misread": {func(l map[string]any) {
			rows(l)[2]["principal"], rows(l)[2]["instalment"] = 996.0, nil
			l["first_emi_on"] = "2026-12-16"
		}, emiScheduleWorkedOut, func(r emiLetterReading) bool { return r.Schedule[2].Principal > rupees(9000) }},
		"day and month swapped": {func(l map[string]any) { rows(l)[1]["date"] = "2027-08-16"; l["first_emi_on"] = "2026-12-16" }, emiScheduleWorkedOut,
			func(r emiLetterReading) bool { return r.Schedule[1].Date == "2027-01-16" }},
		"no dates at all": {func(l map[string]any) {
			l["converted_on"] = nil
			for _, row := range rows(l) {
				row["date"] = nil
			}
		}, "", func(r emiLetterReading) bool { return r.Principal > 0 && r.TenureMonths == 6 && len(r.Schedule) == 0 }},
		"amount only": {func(l map[string]any) {
			l["schedule"], l["tenure_months"], l["emi_amount"], l["monthly_rate_pct"] = nil, nil, nil, nil
		}, "", func(r emiLetterReading) bool { return r.Principal > 0 && len(r.Warnings) > 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			letter := madeUpLetter(t, "2026-12-16")
			test.change(letter)
			reading, ok := readFacts(t, letter, "")
			if !ok || reading.ScheduleSource != test.source || !test.check(reading) {
				t.Fatalf("ok %v: %#v", ok, reading)
			}
		})
	}
}

func TestEMILetterRefusesWhatIsNotOne(t *testing.T) {
	letter := madeUpLetter(t, "2026-12-16")
	letter["is_emi_document"], letter["schedule"] = false, nil
	if _, ok := readFacts(t, letter, ""); ok {
		t.Fatal("a bill was taken for an EMI")
	}
	if _, ok := readFacts(t, map[string]any{"is_emi_document": true}, ""); ok {
		t.Fatal("nothing at all was taken for an EMI")
	}
	// A PDF's amounts must be printed in it.
	letter = madeUpLetter(t, "2026-12-16")
	reading, ok := readFacts(t, letter, "Loan amount 60,000.40 EMI 10,472.00")
	if !ok || reading.Principal != models.Money(6000040) || reading.ScheduleSource == emiScheduleFromLetter || reading.ProcessingFee != 0 {
		t.Fatalf("unprinted amounts were kept: %#v", reading)
	}
}

type fixtureLetterReader struct {
	fixtureParser
	letter *[]byte
	text   *string
}

func (p fixtureLetterReader) ReadEMILetterText(_ context.Context, text, _ string) ([]byte, ai.Usage, error) {
	*p.text = text
	return *p.letter, ai.Usage{}, nil
}

func (p fixtureLetterReader) ReadEMILetterImages(context.Context, []ai.StatementImage, string) ([]byte, ai.Usage, error) {
	return *p.letter, ai.Usage{}, nil
}

type emiLetterFixture struct {
	emiPayerFixture
	letter []byte
	text   string
}

func newEMILetterFixture(t *testing.T) *emiLetterFixture {
	return newEMILetterFixtureOn(t, func(t *testing.T) { useSmokeDatabase(t) })
}

func newEMILetterFixtureOn(t *testing.T, useDatabase func(*testing.T)) *emiLetterFixture {
	t.Helper()
	f := &emiLetterFixture{emiPayerFixture: newEMIPayerFixtureOn(t, useDatabase)}
	server := &Server{
		cfg:    &config.Config{ReqTimeoutSec: 2, TZDefault: "Asia/Kolkata", MaxUploadMB: 1},
		parser: fixtureLetterReader{letter: &f.letter, text: &f.text},
	}
	api := f.router.Group("/v1", AuthMiddleware())
	api.POST("/emi-letters/read", server.readEMILetter)
	api.POST("/emi-plans/:id/letter", server.addEMIPlanLetter)
	if err := database.DB.Model(&f.card).Update("last4", "4321").Error; err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *emiLetterFixture) read(t *testing.T, letter map[string]any, field string, data []byte, status int) emiLetterReadResponse {
	t.Helper()
	f.letter, _ = json.Marshal(letter)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, "letter")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(data)
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/v1/emi-letters/read", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+f.ownerToken)
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	if response.Code != status {
		t.Fatalf("status %d, want %d: %s", response.Code, status, response.Body.String())
	}
	var read emiLetterReadResponse
	_ = json.Unmarshal(response.Body.Bytes(), &read)
	return read
}

// uploaded puts a file on the server as the owner's.
func (f *emiLetterFixture) uploaded(t *testing.T, name string) string {
	t.Helper()
	if err := database.DB.Create(&models.Upload{Name: name, UserID: &f.owner.ID, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	return "https://finnri.example/uploads/" + name
}

const letterFileName = "0123456789abcdef0123456789abcdef.png"

func (read emiLetterReadResponse) planBody(title string, files ...string) map[string]any {
	return map[string]any{
		"title": title, "principal": read.Principal, "annual_rate_pct": *read.AnnualRatePct,
		"tenure_months": read.TenureMonths, "purchased_on": read.PurchasedOn, "first_installment": read.FirstInstallment,
		"schedule": read.Schedule, "emi_amount": read.EMIAmount, "gst_pct": read.GSTPct,
		"fee_with_gst": read.FeeWithGST, "letter_files": files,
	}
}

// The whole way through: read, create, say who pays. The friend's months are
// the card's to the paisa, and the letter stays the owner's.
func TestEMILetterBecomesAPlanAFriendPays(t *testing.T) {
	f := newEMILetterFixture(t)
	first := time.Now().AddDate(0, 1, 0).Format("2006-01") + "-16"
	letter := madeUpLetter(t, first)
	bought := time.Now().AddDate(0, 0, -5).Format(apiDateLayout)
	purchase := createCardSpend(t, f.owner.ID, f.card.ID, bought, "60000.40")

	read := f.read(t, letter, "images", receiptTestPNG, http.StatusOK)
	if read.AccountID == nil || *read.AccountID != f.card.ID || read.SourceEntry == nil || read.SourceEntry.ID != purchase.ID ||
		read.ExistingPlan != nil || read.CreditsCharged == nil || *read.CreditsCharged != 25 {
		t.Fatalf("read %#v", read)
	}

	body := read.planBody("Phone", f.uploaded(t, letterFileName))
	body["source_entry_id"] = purchase.ID
	target := fmt.Sprintf("/v1/accounts/%d/emi-plans", f.card.ID)
	plan := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost, target, f.ownerToken, body, http.StatusCreated)
	if len(plan.Installments) != 6 || plan.MonthlyAmount != rupees(10472) || len(plan.LetterFiles) != 1 {
		t.Fatalf("plan %#v", plan)
	}
	month := plan.Installments[0]
	if month.ChargesPart != read.Schedule[0].Charges+read.FeeWithGST || month.Amount != read.Schedule[0].Amount+read.FeeWithGST {
		t.Fatalf("first month %#v", month)
	}
	if countRows(t, &models.Entry{}, "id = ?", purchase.ID) != 0 {
		t.Fatal("the purchase still counts beside its EMI")
	}
	// Only principal holds the limit.
	if plan.Progress.BlockedPrincipal != rupees(60000) {
		t.Fatalf("blocked %s", plan.Progress.BlockedPrincipal)
	}
	again := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost, target, f.ownerToken, body, http.StatusOK)
	if again.ID != plan.ID {
		t.Fatal("a save sent twice made two EMIs")
	}

	paid := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", plan.ID),
		f.ownerToken, map[string]any{"friend_id": f.friend.ID, "follow_card": true}, http.StatusCreated)
	for index, due := range paid.Payer.Dues {
		if due.Amount != plan.Installments[index].Amount {
			t.Fatalf("month %d: friend owes %s, card bills %s", index+1, due.Amount, plan.Installments[index].Amount)
		}
	}
	requests := emiNotificationsOfType(t, f.rahul.ID, emiNotificationRequest)
	if len(requests) != 1 || !strings.Contains(requests[0].Body, "about ₹10,472 a month") {
		t.Fatalf("request %#v", requests)
	}
	view := performJSONRequest[map[string]any](t, f.router, http.MethodGet,
		fmt.Sprintf("/v1/split/emi-requests/%d", paid.Payer.ID), f.rahulToken, nil, http.StatusOK)
	if encoded, _ := json.Marshal(view); strings.Contains(string(encoded), letterFileName) {
		t.Fatal("the friend was shown the owner's letter")
	}
	if !userCanReadUpload(f.owner.ID, letterFileName) || userCanReadUpload(f.rahul.ID, letterFileName) {
		t.Fatal("the letter is for its owner only")
	}
	if references, err := uploadReferences(letterFileName); err != nil || len(references) != 1 || references[0].Scope != uploadScopeEMILetter {
		t.Fatalf("the clean-up would take the letter: %v %v", references, err)
	}

	// An app from before the switch, changing only the date, leaves the amounts.
	performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", plan.ID),
		f.ownerToken, map[string]any{"friend_id": f.friend.ID, "monthly_amount": rupees(10472), "pay_by_day": 20}, http.StatusOK)
	if due := f.payer(t, plan.ID); !due.FollowCard {
		t.Fatal("a date change turned following the card off")
	}
	performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", plan.ID),
		f.ownerToken, map[string]any{"friend_id": f.friend.ID, "monthly_amount": rupees(9000)}, http.StatusOK)
	if due := f.payer(t, plan.ID); due.FollowCard {
		t.Fatal("a typed amount did not win")
	}
}

func (f *emiLetterFixture) payer(t *testing.T, planID uint) models.EMIPlanPayer {
	t.Helper()
	payer, err := loadEMIPayerForPlan(database.DB, planID)
	if err != nil || payer == nil {
		t.Fatal(err)
	}
	return *payer
}

// An EMI already typed in is found and corrected, not added again.
func TestEMILetterCorrectsAPlanAddedByHand(t *testing.T) {
	f := newEMILetterFixture(t)
	first := time.Now().AddDate(0, 1, 0).Format("2006-01") + "-16"
	byHand := createEMIPlanOf(t, f.owner.ID, f.card, "Phone", 60000, 6, first)
	performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut, fmt.Sprintf("/v1/emi-plans/%d/payer", byHand.ID),
		f.ownerToken, map[string]any{"friend_id": f.friend.ID}, http.StatusCreated)
	f.accept(t, f.payer(t, byHand.ID).ID)
	// One month has gone by.
	if err := database.DB.Model(&models.CardEMIInstallment{}).Where("plan_id = ? AND seq = 1", byHand.ID).
		Update("status", emiInstallmentBilled).Error; err != nil {
		t.Fatal(err)
	}

	read := f.read(t, madeUpLetter(t, first), "images", receiptTestPNG, http.StatusOK)
	if read.ExistingPlan == nil || read.ExistingPlan.ID != byHand.ID || read.ExistingPlan.HasLetter {
		t.Fatalf("existing plan %#v", read.ExistingPlan)
	}
	body := read.planBody("Phone", f.uploaded(t, letterFileName))
	body["update_months"] = true
	plan := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/emi-plans/%d/letter", byHand.ID), f.ownerToken, body, http.StatusOK)
	if plan.Installments[0].Amount != rupees(10000) || plan.Installments[1].Amount != read.Schedule[1].Amount {
		t.Fatalf("months %#v", plan.Installments[:2])
	}
	if payer := f.payer(t, byHand.ID); !payer.FollowCard || payer.MonthlyAmount != rupees(10472) {
		t.Fatalf("payer %#v", payer)
	}
	if due := dueBySeq(t, plan.Payer.Dues, 2); due.Amount != plan.Installments[1].Amount {
		t.Fatalf("friend's second month %#v", due)
	}
	if got := emiNotificationsOfType(t, f.rahul.ID, emiNotificationChanged); len(got) != 1 {
		t.Fatalf("a friend who had agreed was not told: %#v", got)
	}

	// A letter for another number of months is not this EMI's.
	body["schedule"], body["tenure_months"] = nil, 9
	short := body
	short["schedule"] = read.Schedule[:5]
	performJSONRequest[map[string]any](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/emi-plans/%d/letter", byHand.ID), f.ownerToken, short, http.StatusUnprocessableEntity)
	performJSONRequest[map[string]any](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/emi-plans/%d/letter", byHand.ID), f.rahulToken, body, http.StatusNotFound)
	// Somebody else's file cannot be named.
	body["schedule"], body["letter_files"] = read.Schedule, []string{"https://finnri.example/uploads/" + letterFileName}
	other := createTestCard(t, f.rahul.ID)
	performJSONRequest[map[string]any](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/accounts/%d/emi-plans", other.ID), f.rahulToken, body, http.StatusUnprocessableEntity)
}

func TestEMILetterReadIsFreeWhenItFindsNothing(t *testing.T) {
	f := newEMILetterFixture(t)
	f.read(t, map[string]any{"is_emi_document": false}, "images", receiptTestPNG, http.StatusUnprocessableEntity)
	var event models.AIUsageEvent
	if err := database.DB.Order("id DESC").First(&event).Error; err != nil {
		t.Fatal(err)
	}
	if event.FinalCredits != 0 {
		t.Fatalf("charged %d for nothing", event.FinalCredits)
	}
}

func TestEMILetterPDFMasksTheCard(t *testing.T) {
	f := newEMILetterFixture(t)
	path := filepath.Join(t.TempDir(), "letter.pdf")
	if err := writeTextPDF(t, path, "BT /F1 12 Tf 72 720 Td (Card 4111 1111 1111 4321 Loan 60,000.40 EMI 10,472.00) Tj ET"); err != nil {
		t.Skipf("could not build a test PDF: %v", err)
	}
	pdf, _ := os.ReadFile(path)
	letter := madeUpLetter(t, "2026-12-16")
	letter["schedule"] = nil
	read := f.read(t, letter, "file", pdf, http.StatusOK)
	if strings.Contains(f.text, "4111") || !strings.Contains(f.text, "4321") {
		t.Fatalf("the model was sent %q", f.text)
	}
	if read.Principal != models.Money(6000040) || read.FirstInstallment != "" {
		t.Fatalf("read %#v", read)
	}
}

// Every deployed environment has a static bearer; a user route missing from
// this list answers 401 there and passes every other test.
func TestEMIRoutesUseTheUsersOwnSession(t *testing.T) {
	for _, path := range []string{"/v1/emi-adjustments", "/v1/emi-adjustments/1/accept", "/v1/emi-adjustment-months/1/undo",
		"/v1/emi-letters/read", "/v1/emi-plans/1/letter"} {
		if !skipsStaticBearer(path) {
			t.Errorf("%s would answer 401 when AUTH_BEARER is set", path)
		}
	}
}

func TestPostgresEMILetter(t *testing.T) {
	f := newEMILetterFixtureOn(t, usePostgresEntryKeyDB)
	first := time.Now().AddDate(0, 1, 0).Format("2006-01") + "-16"
	read := f.read(t, madeUpLetter(t, first), "images", receiptTestPNG, http.StatusOK)
	file := f.uploaded(t, letterFileName)
	plan := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost, fmt.Sprintf("/v1/accounts/%d/emi-plans", f.card.ID),
		f.ownerToken, read.planBody("Phone", file), http.StatusCreated)
	if !userCanReadUpload(f.owner.ID, letterFileName) {
		t.Fatal("the letter cannot be opened")
	}
	if references, err := uploadReferences(letterFileName); err != nil || len(references) != 1 {
		t.Fatalf("references %v %v", references, err)
	}
	body := read.planBody("Phone", file)
	body["update_months"] = true
	performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPost, fmt.Sprintf("/v1/emi-plans/%d/letter", plan.ID),
		f.ownerToken, body, http.StatusOK)
	var letters []models.StringArray
	if err := database.DB.Model(&models.CardEMIPlan{}).Where("id = ?", plan.ID).Pluck("letter_files", &letters).Error; err != nil || len(letters[0]) != 1 {
		t.Fatalf("letters %v %v", letters, err)
	}
}
