package http

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

func TestRecurringOverviewIsReachableWithASessionToken(t *testing.T) {
	if !skipsStaticBearer("/v1/recurring") {
		t.Fatal("/v1/recurring must accept the app's session token, or it answers 401 in every deployed environment")
	}
}

func TestInferRecurringKindFilesWhatOlderClientsCreate(t *testing.T) {
	cases := []struct {
		tag, purpose string
		instalments  int
		want         string
	}{
		{"EMI", "normal_spend", 0, recurringKindLoan},
		{"Subscription", "normal_spend", 24, recurringKindLoan},
		{"Investment", "", 0, recurringKindInvestment},
		{"General", "investment", 0, recurringKindInvestment},
		{"Subscription", "normal_spend", 0, recurringKindSubscription},
	}
	for _, test := range cases {
		if got := inferRecurringKind(test.tag, test.purpose, test.instalments); got != test.want {
			t.Errorf("inferRecurringKind(%q, %q, %d) = %q, want %q", test.tag, test.purpose, test.instalments, got, test.want)
		}
	}
}

func TestSubscriptionUpdateWithoutLoanFieldsKeepsThem(t *testing.T) {
	stored := models.Subscription{
		Kind: recurringKindLoan, Lender: "HDFC", Principal: rupees(300000), AnnualRatePct: 12, LoanType: "car",
	}
	// What the current app sends when it renames an item: no loan fields.
	input := subscriptionInput{Name: "Car loan EMI", Amount: rupees(9965), NextDueDate: "2026-11-05", TransactionTag: "EMI"}
	input.apply(&stored)

	if stored.Kind != recurringKindLoan || stored.Lender != "HDFC" || stored.Principal != rupees(300000) ||
		stored.AnnualRatePct != 12 || stored.LoanType != "car" {
		t.Fatalf("an older client's edit must not wipe loan details: %+v", stored)
	}
}

func TestNewInvestmentDefaultsItsTagAndPurpose(t *testing.T) {
	kind := "sip"
	var created models.Subscription
	subscriptionInput{Name: "Index fund", Amount: rupees(5000), NextDueDate: "2026-11-10", Kind: &kind}.apply(&created)
	if created.Kind != recurringKindInvestment || created.TransactionTag != "Investment" || created.PurposeType != "investment" {
		t.Fatalf("unexpected defaults: kind=%q tag=%q purpose=%q", created.Kind, created.TransactionTag, created.PurposeType)
	}
}

func TestRecurringInputRejectsImpossibleLoanDetails(t *testing.T) {
	rate, loanType, start := 75.0, "yacht", "05-11-2026"
	fields := subscriptionInput{
		Name: "Loan", Amount: rupees(1000), NextDueDate: "2026-11-05",
		AnnualRatePct: &rate, LoanType: &loanType, StartDate: &start,
	}.validate()
	for _, field := range []string{"annual_rate_pct", "loan_type", "start_date"} {
		if fields[field] == "" {
			t.Errorf("expected a validation error for %s, got %v", field, fields)
		}
	}
}

func TestLoanScheduleFigures(t *testing.T) {
	loan := models.Subscription{
		Kind: recurringKindLoan, Amount: rupees(9965), BillingInterval: subscriptionIntervalMonthly,
		NextDueDate: "2026-11-05", TotalInstalments: 36, InstalmentsPaid: 12,
		Principal: rupees(300000), AnnualRatePct: 12,
	}
	schedule := computeRecurringSchedule(loan, mustDate(t, "2026-10-20"))

	if schedule.RemainingInstalments != 24 || schedule.EndDate != "2028-10-05" || schedule.Completed {
		t.Fatalf("unexpected schedule: %+v", schedule)
	}
	if schedule.OutstandingPrincipal == nil || *schedule.OutstandingPrincipal != models.Money(21166637) {
		t.Fatalf("outstanding = %v, want ₹2,11,666.37", schedule.OutstandingPrincipal)
	}
	if *schedule.TotalInterest != rupees(9965*36-300000) || *schedule.AmountPaid != rupees(9965*12) {
		t.Fatalf("interest %v / paid %v", *schedule.TotalInterest, *schedule.AmountPaid)
	}

	loan.InstalmentsPaid = 36
	loan.LastChargedDate = "2028-10-05"
	done := computeRecurringSchedule(loan, mustDate(t, "2028-10-06"))
	if !done.Completed || *done.OutstandingPrincipal != 0 || done.EndDate != "2028-10-05" {
		t.Fatalf("a finished loan should read as completed: %+v", done)
	}
}

func TestMonthlyEquivalentAcrossIntervals(t *testing.T) {
	cases := map[string]models.Money{
		subscriptionIntervalYearly:    rupees(1200),
		subscriptionIntervalQuarterly: rupees(300),
		subscriptionIntervalMonthly:   rupees(100),
	}
	for interval, amount := range cases {
		if got := monthlyEquivalent(amount, interval); got != rupees(100) {
			t.Errorf("%s: %v, want ₹100", interval, got)
		}
	}
}

// The gap this closes (audit I1): "invested so far" was the amount times the
// scheduled dates since the start, so a skipped month, a changed amount and
// everything paid before Finnri were all wrong. It now counts what was really
// confirmed, plus the figure the user gave for before.
func TestInvestmentCountsConfirmedPaymentsNotScheduledDates(t *testing.T) {
	sip := models.Subscription{
		Kind: recurringKindInvestment, Amount: rupees(5000), BillingInterval: subscriptionIntervalMonthly,
		StartDate: "2026-01-10", LastChargedDate: "2026-10-10",
	}
	today := mustDate(t, "2026-10-20")
	// Nothing confirmed and nothing given: no figure, not ₹50,000.
	none := computeRecurringSchedule(sip, today)
	if none.InvestedSoFar != nil || none.PaymentsScheduled != 10 || none.PaymentsConfirmed != 0 {
		t.Fatalf("with nothing confirmed: %+v", none)
	}

	// Seven of the ten confirmed, one of them after a step-up to ₹6,000,
	// and ₹1,20,000 already in before tracking started on 2026-03-31.
	sip.InvestedBefore = rupees(120000)
	sip.InvestedBeforeOn = "2026-03-31"
	for _, due := range []string{"2026-02-10", "2026-03-10", "2026-04-10", "2026-05-10", "2026-07-10", "2026-08-10"} {
		sip.ConfirmedPayments = append(sip.ConfirmedPayments, models.ConfirmedPayment{DueDate: due, Amount: rupees(5000)})
	}
	sip.ConfirmedPayments = append(sip.ConfirmedPayments, models.ConfirmedPayment{DueDate: "2026-10-10", Amount: rupees(6000)})
	got := computeRecurringSchedule(sip, today)
	// Feb and Mar are inside the ₹1,20,000; Apr, May, Jul, Aug at ₹5,000 and
	// Oct at ₹6,000 come on top.
	if got.InvestedSoFar == nil || *got.InvestedSoFar != rupees(120000+4*5000+6000) {
		t.Fatalf("invested so far = %v", got.InvestedSoFar)
	}
	if got.PaymentsConfirmed != 7 || got.PaymentsScheduled != 10 {
		t.Fatalf("paid %d of %d", got.PaymentsConfirmed, got.PaymentsScheduled)
	}
}

// Audit N1: start a loan from what the lender's app shows today. The figure
// rolls forward with each EMI confirmed after that day.
func TestLoanOutstandingStartsFromWhatTheLenderShows(t *testing.T) {
	outstanding := rupees(400000)
	loan := models.Subscription{
		Kind: recurringKindLoan, Amount: rupees(12000), BillingInterval: subscriptionIntervalMonthly,
		NextDueDate: "2027-01-05", TotalInstalments: 48, InstalmentsPaid: 8,
		// The figure was typed when 6 EMIs were counted; 2 have been since.
		OutstandingPaidBase: 6,
		Principal:           rupees(500000), AnnualRatePct: 12,
		OutstandingAmount: &outstanding, OutstandingOn: "2026-11-01",
		ConfirmedPayments: []models.ConfirmedPayment{
			{DueDate: "2026-10-05", Amount: rupees(12000)}, // before the figure: already in it
			{DueDate: "2026-11-05", Amount: rupees(12000)},
			{DueDate: "2026-12-05", Amount: rupees(12000)},
		},
	}
	got := computeRecurringSchedule(loan, mustDate(t, "2026-12-11"))
	want := outstandingPrincipal(rupees(400000), 12, rupees(12000), 2)
	if got.OutstandingPrincipal == nil || *got.OutstandingPrincipal != want || got.OutstandingSource != "entered" {
		t.Fatalf("outstanding = %v (%s), want %v", got.OutstandingPrincipal, got.OutstandingSource, want)
	}
	if got.TotalInterest == nil || *got.TotalInterest != rupees(12000*48-500000) {
		t.Fatalf("total interest = %v", got.TotalInterest)
	}

	// Without the lender's figure it is worked out as before.
	loan.OutstandingAmount = nil
	worked := computeRecurringSchedule(loan, mustDate(t, "2026-12-11"))
	if worked.OutstandingSource != "worked_out" || *worked.OutstandingPrincipal != outstandingPrincipal(rupees(500000), 12, rupees(12000), 8) {
		t.Fatalf("worked out = %+v", worked)
	}
}

func TestListRecurringSummarisesActiveItemsByKind(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	user := createBudgetTestUser(t)
	future := time.Now().AddDate(0, 0, 20).Format(apiDateLayout)
	soon := time.Now().AddDate(0, 0, 3).Format(apiDateLayout)
	for _, item := range []models.Subscription{
		{UserID: user.ID, Name: "Car loan", Kind: recurringKindLoan, Amount: rupees(9965), BillingInterval: "monthly", NextDueDate: future, Status: "active", TotalInstalments: 36, InstalmentsPaid: 12},
		{UserID: user.ID, Name: "Index SIP", Kind: recurringKindInvestment, Amount: rupees(5000), BillingInterval: "monthly", NextDueDate: soon, Status: "active"},
		{UserID: user.ID, Name: "Prime", Kind: recurringKindSubscription, Amount: rupees(1499), BillingInterval: "yearly", NextDueDate: future, Status: "active"},
		{UserID: user.ID, Name: "Old gym", Kind: recurringKindSubscription, Amount: rupees(999), BillingInterval: "monthly", NextDueDate: future, Status: "cancelled"},
	} {
		if err := database.DB.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}
	server := &Server{cfg: &config.Config{}}
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = httptest.NewRequest("GET", "/v1/recurring", nil)
	ctx.Set("userID", user.ID)

	server.listRecurring(ctx)

	if response.Code != 200 {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var overview recurringOverview
	if err := json.Unmarshal(response.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if len(overview.Items) != 4 || overview.CardEMIs == nil {
		t.Fatalf("all items listed, card EMIs as an array: %+v", overview)
	}
	summary := overview.Summary
	if summary.ActiveCount != 3 {
		t.Fatalf("cancelled items are not committed spend: %+v", summary)
	}
	wantMonthly := rupees(9965) + rupees(5000) + models.Money(12492) // ₹1,499 a year ≈ ₹124.92 a month
	if summary.MonthlyTotal != wantMonthly || summary.ByKind[recurringKindInvestment] != rupees(5000) {
		t.Fatalf("monthly total = %v (by kind %v), want %v", summary.MonthlyTotal, summary.ByKind, wantMonthly)
	}
	if summary.NextDue == nil || summary.NextDue.Name != "Index SIP" {
		t.Fatalf("next due should be the SIP in 3 days: %+v", summary.NextDue)
	}
}
