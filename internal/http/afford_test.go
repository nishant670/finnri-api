package http

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The check runs on 10 Dec 2026 (pinMoneyCheckClock): the window is
// Sep–Nov 2026 and next month is Jan 2027.

func afMonth(t *testing.T, value string) affordMonth {
	t.Helper()
	month, ok := parseAffordMonth(value)
	if !ok {
		t.Fatalf("bad month %q", value)
	}
	return month
}

func afEntry(id uint, date, title string, amount float64, tweak ...func(*models.Entry)) models.Entry {
	entry := models.Entry{ID: id, Title: title, Type: "expense", Amount: mcRupees(amount), Category: "Shopping", Date: date, Source: models.EntrySourceManual}
	for _, apply := range tweak {
		apply(&entry)
	}
	return entry
}

func afIncome(entry *models.Entry) { entry.Type = "income"; entry.Category = "Salary" }

// afFacts is a month with `entries` rows, spending `spend` and the given
// everyday categories (rupees).
func afFacts(t *testing.T, month string, entries int, spend float64, everyday map[string]float64) affordMonthFacts {
	t.Helper()
	facts := affordMonthFacts{Month: afMonth(t, month), Entries: entries, Logged: entries, Spend: mcRupees(spend),
		Everyday: map[string]models.Money{}, Fixed: map[string]models.Money{}, Names: map[string]string{}}
	for name, amount := range everyday {
		facts.Everyday[leakCategoryKey(name)] = mcRupees(amount)
		facts.Names[leakCategoryKey(name)] = name
	}
	return facts
}

func moneyPtr(rupees float64) *models.Money {
	amount := mcRupees(rupees)
	return &amount
}

func TestAffordMonthArithmetic(t *testing.T) {
	month := afMonth(t, "2026-12")
	if (month+1).String() != "2027-01" || (month-11).String() != "2026-01" {
		t.Fatalf("month arithmetic: %s %s", month+1, month-11)
	}
	if afMonth(t, "2028-02").lastDay() != "2028-02-29" || afMonth(t, "2027-02").lastDay() != "2027-02-28" || month.lastDay() != "2026-12-31" {
		t.Fatal("last days")
	}
	for _, bad := range []string{"2026-13", "2026-1", "26-01", "abcd-ef", ""} {
		if _, ok := parseAffordMonth(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
}

func TestSummariseAffordMonth(t *testing.T) {
	wallet := models.Account{ID: 7, Type: "wallet", Name: "Pluxee"}
	paytm := models.Account{ID: 8, Type: "wallet", Name: "Paytm"}
	hints := newAffordAccountHints([]models.Account{wallet, paytm})
	seven, eight := uint(7), uint(8)
	entries := []models.Entry{
		afEntry(1, "2026-11-02", "Swiggy", 1000, withCategory("Food & Drinks")),
		afEntry(2, "2026-11-03", "Dinner with Rahul", 3000, withCategory("Food & Drinks")), // a friend owes 1,500
		afEntry(3, "2026-11-04", "House rent", 30000, withCategory("Shopping")),
		afEntry(4, "2026-11-05", "Pharmacy", 800, withCategory("Health")),
		afEntry(5, "2026-11-05", "Netflix", 649, func(e *models.Entry) { e.Source = models.EntrySourceRecurring }),
		afEntry(6, "2026-11-06", "Bed EMI", 4000, func(e *models.Entry) { e.Tag = emiInstallmentTag }),
		afEntry(7, "2026-11-07", "Nifty ETF", 10000, func(e *models.Entry) { e.Tag = "Investment" }),
		afEntry(8, "2026-11-07", "Index SIP", 5000, func(e *models.Entry) { e.PurposeType = "investment"; e.Source = models.EntrySourceRecurring }),
		afEntry(9, "2026-11-08", "Goa goal", 2000, withPurpose(savingsPurposeType)),
		afEntry(10, "2026-11-01", "Salary", 100000, afIncome),
		afEntry(11, "2026-11-01", "Meal card", 2200, afIncome, func(e *models.Entry) { e.AccountID = &seven; e.Category = "Other" }),
		afEntry(12, "2026-11-01", "Wallet salary", 1000, afIncome, func(e *models.Entry) { e.AccountID = &eight }),
		afEntry(13, "2026-11-10", "Dividend", 500, afIncome, func(e *models.Entry) { e.Category = "Dividend" }),
		afEntry(14, "2026-11-10", "Refund", 700, afIncome, func(e *models.Entry) { e.Category = "Refund" }),
		afEntry(15, "2026-11-11", "Card bill", 9000, withPurpose(cardPaymentPurposeType)),
		afEntry(16, "2026-10-11", "October", 9000),
	}
	entries = append(entries,
		afEntry(17, "2026-11-12", "Home loan EMI", 25000, func(e *models.Entry) { e.Tag = emiInstallmentTag }),
		afEntry(18, "2026-11-13", "Client lunch", 2400, withCategory("Food & Drinks"), func(e *models.Entry) { e.Tag = "Refundable" }),
		afEntry(19, "2026-11-14", "Lent to Amit", 5000, func(e *models.Entry) { e.Tag = "Lending" }),
	)
	ctx := affordFactsContext{hints: hints, othersShare: map[uint]models.Money{2: mcRupees(1500)}, cardInstalments: map[uint]bool{6: true}}
	facts := summariseAffordMonth(afMonth(t, "2026-11"), entries, ctx)

	if facts.Entries != 18 {
		t.Fatalf("entries = %d", facts.Entries)
	}
	food := facts.Everyday[leakCategoryKey("Food & Drinks")]
	if food != mcRupees(2500) || facts.PaidForOthers != mcRupees(1500) {
		t.Fatalf("food %v at the user's share, paid for others %v", food, facts.PaidForOthers)
	}
	if facts.Fixed[affordRentKey] != mcRupees(30000) || facts.Fixed[leakCategoryKey("Health")] != mcRupees(800) {
		t.Fatalf("rent and essentials are fixed: %v", facts.Fixed)
	}
	if len(facts.Everyday) != 1 {
		t.Fatalf("recurring rows, EMIs and essentials are never everyday: %v", facts.Everyday)
	}
	if facts.Investing != mcRupees(10000) || facts.SetAside != mcRupees(2000) {
		t.Fatalf("one-off investing %v (not the SIP's row), set aside %v", facts.Investing, facts.SetAside)
	}
	if facts.Earned != mcRupees(100000) || facts.MealCard != mcRupees(3200) {
		t.Fatalf("earned %v (no dividend, refund or meal card), meal card %v", facts.Earned, facts.MealCard)
	}
	// Spend: everything under the rollup, the recurring rows and EMI too.
	if facts.LoggedEMI != mcRupees(25000) {
		t.Fatalf("a logged EMI with no card plan counts; the card instalment does not: %v", facts.LoggedEMI)
	}
	if want := mcRupees(1000 + 3000 + 30000 + 800 + 649 + 4000 + 25000 + 2400 + 5000); facts.Spend != want {
		t.Fatalf("spend = %v, want %v", facts.Spend, want)
	}
	if facts.OneOffSpend != mcRupees(7400) {
		t.Fatalf("only money that comes back is one-off; rent is not one-off sized: %v", facts.OneOffSpend)
	}

	// A move-in month: a deposit tagged Refundable and a big sofa.
	moveIn := summariseAffordMonth(afMonth(t, "2026-09"), []models.Entry{
		afEntry(1, "2026-09-01", "Deposit", 60000, func(e *models.Entry) { e.Tag = "Refundable" }),
		afEntry(2, "2026-09-02", "Sofa", 40000, withCategory("Shopping")),
		afEntry(3, "2026-09-03", "Groceries", 10000, withCategory("Food & Drinks")),
	}, affordFactsContext{hints: hints})
	if moveIn.OneOffSpend != mcRupees(100000) || moveIn.Spend != mcRupees(110000) {
		t.Fatalf("one-off %v of %v", moveIn.OneOffSpend, moveIn.Spend)
	}
}

func TestChooseAffordBaseline(t *testing.T) {
	normal := func(month string) affordMonthFacts { return afFacts(t, month, 40, 50000, nil) }
	thin := afFacts(t, "2026-09", 8, 9000, nil)
	oneOff := afFacts(t, "2026-09", 45, 150000, nil)
	oneOff.OneOffSpend = mcRupees(100000)
	empty := afFacts(t, "2026-09", 0, 0, nil)

	cases := []struct {
		name       string
		window     []affordMonthFacts
		include    []string
		exclude    []string
		wantUsed   []string
		wantLeft   map[string]string
		confidence string
	}{
		{"three ordinary months", []affordMonthFacts{normal("2026-09"), normal("2026-10"), normal("2026-11")}, nil, nil,
			[]string{"2026-09", "2026-10", "2026-11"}, map[string]string{}, affordConfidenceNormal},
		{"a thin month is left out", []affordMonthFacts{thin, normal("2026-10"), normal("2026-11")}, nil, nil,
			[]string{"2026-10", "2026-11"}, map[string]string{"2026-09": affordReasonThin}, affordConfidenceNormal},
		{"a move-in month is left out", []affordMonthFacts{oneOff, normal("2026-10"), normal("2026-11")}, nil, nil,
			[]string{"2026-10", "2026-11"}, map[string]string{"2026-09": affordReasonOneOff}, affordConfidenceNormal},
		{"include brings it back", []affordMonthFacts{oneOff, normal("2026-10"), normal("2026-11")}, []string{"2026-09"}, nil,
			[]string{"2026-09", "2026-10", "2026-11"}, map[string]string{}, affordConfidenceNormal},
		{"exclude leaves one month: early", []affordMonthFacts{empty, normal("2026-10"), normal("2026-11")}, nil, []string{"2026-10"},
			[]string{"2026-11"}, map[string]string{"2026-09": affordReasonThin, "2026-10": affordReasonExcluded}, affordConfidenceEarly},
		{"only one month logged: early", []affordMonthFacts{empty, afFacts(t, "2026-10", 0, 0, nil), normal("2026-11")}, nil, nil,
			[]string{"2026-11"}, map[string]string{"2026-09": affordReasonThin, "2026-10": affordReasonThin}, affordConfidenceEarly},
		{"nothing logged", []affordMonthFacts{empty, afFacts(t, "2026-10", 0, 0, nil), afFacts(t, "2026-11", 0, 0, nil)}, nil, nil,
			[]string{}, map[string]string{"2026-09": affordReasonThin, "2026-10": affordReasonThin, "2026-11": affordReasonThin}, affordConfidenceEarly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			include, exclude := map[affordMonth]bool{}, map[affordMonth]bool{}
			for _, month := range tc.include {
				include[afMonth(t, month)] = true
			}
			for _, month := range tc.exclude {
				exclude[afMonth(t, month)] = true
			}
			choice := chooseAffordBaseline(tc.window, include, exclude)
			used := []string{}
			for _, facts := range choice.Used {
				used = append(used, facts.Month.String())
			}
			if len(used) != len(tc.wantUsed) {
				t.Fatalf("used = %v, want %v", used, tc.wantUsed)
			}
			for index := range used {
				if used[index] != tc.wantUsed[index] {
					t.Fatalf("used = %v, want %v", used, tc.wantUsed)
				}
			}
			left := map[string]string{}
			for _, out := range choice.LeftOut {
				left[out.Month] = out.Reason
			}
			if len(left) != len(tc.wantLeft) {
				t.Fatalf("left out = %v, want %v", left, tc.wantLeft)
			}
			for month, reason := range tc.wantLeft {
				if left[month] != reason {
					t.Fatalf("left out = %v, want %v", left, tc.wantLeft)
				}
			}
			if choice.Confidence != tc.confidence || len(choice.Available) != len(tc.window) {
				t.Fatalf("confidence %s, available %v", choice.Confidence, choice.Available)
			}
		})
	}
}

func TestDetectAffordIncome(t *testing.T) {
	month := func(earned float64) affordMonthFacts {
		facts := afFacts(t, "2026-10", 40, 1, nil)
		facts.Earned = mcRupees(earned)
		return facts
	}
	logged := []affordMonthFacts{month(90000), month(100000), month(0)}
	cases := []struct {
		name      string
		override  *models.Money
		recurring models.Money
		used      []affordMonthFacts
		want      float64
		source    string
	}{
		{"override wins", moneyPtr(150000), mcRupees(120000), logged, 150000, affordIncomeOverride},
		{"recurring income plus what was logged by hand", nil, mcRupees(8000), logged, 98000, affordIncomeRecurring},
		{"recurring income alone", nil, mcRupees(120000), []affordMonthFacts{month(0)}, 120000, affordIncomeRecurring},
		{"logged median, a month without counts as zero", nil, 0, logged, 90000, affordIncomeLogged},
		{"none", nil, 0, []affordMonthFacts{month(0)}, 0, affordIncomeNone},
		{"no months at all", nil, 0, nil, 0, affordIncomeNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			income, source := detectAffordIncome(tc.override, tc.recurring, tc.used)
			if income != mcRupees(tc.want) || source != tc.source {
				t.Fatalf("income %v %s, want %v %s", income, source, tc.want, tc.source)
			}
		})
	}

	// The meal card offsets food, month by month, never below zero.
	sep := afFacts(t, "2026-09", 40, 1, map[string]float64{"Food & Drinks": 12000, "Shopping": 5000})
	sep.MealCard = mcRupees(2200)
	oct := afFacts(t, "2026-10", 40, 1, map[string]float64{"Food & Drinks": 1000})
	oct.MealCard = mcRupees(2200)
	rows := affordCategories([]affordMonthFacts{sep, oct}, func(f affordMonthFacts) map[string]models.Money { return f.Everyday }, true)
	for _, row := range rows {
		switch row.Name {
		case "Food & Drinks":
			if row.Values[0] != mcRupees(9800) || row.Values[1] != 0 {
				t.Fatalf("food after the meal card = %v", row.Values)
			}
		case "Shopping":
			if row.Values[0] != mcRupees(5000) || row.Values[1] != 0 {
				t.Fatalf("shopping is untouched: %v", row.Values)
			}
		}
	}
}

func TestAffordSuggestedCut(t *testing.T) {
	cases := []struct {
		name          string
		usual, lowest float64
		budget        *models.Money
		oneOff        bool
		want          float64
	}{
		{"usual less the lowest month", 18000, 12000, nil, false, 6000},
		{"capped at 40% of usual", 18000, 2000, nil, false, 7200},
		{"kept to ₹50 steps", 1000, 830, nil, false, 150},
		{"a lower budget wins", 18000, 12000, moneyPtr(15000), false, 3000},
		{"a higher budget is ignored", 18000, 12000, moneyPtr(20000), false, 6000},
		{"a one-off category: all of it", 8000, 0, nil, true, 8000},
		{"never below zero", 5000, 6000, nil, false, 0},
		{"nothing usual, nothing to cut", 0, 0, nil, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := affordSuggestedCut(mcRupees(tc.usual), mcRupees(tc.lowest), tc.budget, tc.oneOff); got != mcRupees(tc.want) {
				t.Fatalf("suggested = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildAffordEveryday(t *testing.T) {
	months := []affordMonth{afMonth(t, "2026-09"), afMonth(t, "2026-10"), afMonth(t, "2026-11")}
	rows := []affordCategoryMonths{
		{Key: "food & drinks", Name: "Food & Drinks", Values: []models.Money{mcRupees(18000), mcRupees(19000), mcRupees(12000)}},
		{Key: "home setup", Name: "Home setup", Values: []models.Money{mcRupees(24000), mcRupees(2000), mcRupees(1000)}},
		{Key: "shopping", Name: "Shopping", Values: []models.Money{mcRupees(5000), mcRupees(9000), mcRupees(7000)}},
		{Key: "travel", Name: "Travel", Values: []models.Money{0, 0, 0}},
	}
	cards := buildAffordEveryday(rows, months, map[string]models.Money{"shopping": mcRupees(6000)})
	if len(cards) != 3 {
		t.Fatalf("a category with no usual spend is not a card: %+v", cards)
	}
	byName := map[string]affordCategory{}
	for _, card := range cards {
		byName[card.Name] = card
	}
	food := byName["Food & Drinks"]
	if food.Usual != mcRupees(18000) || food.Lowest != mcRupees(12000) || food.LowestMonth.String() != "2026-11" || food.Suggested != mcRupees(6000) {
		t.Fatalf("food = %+v", food)
	}
	home := byName["Home setup"]
	if !home.OneOff || home.Suggested != home.Usual || home.Usual != mcRupees(2000) {
		t.Fatalf("home setup = %+v", home)
	}
	shop := byName["Shopping"]
	if shop.Budget == nil || *shop.Budget != mcRupees(6000) || shop.OverBudget == nil || *shop.OverBudget != mcRupees(3000) ||
		shop.OverMonth.String() != "2026-10" || shop.Suggested != mcRupees(1000) {
		t.Fatalf("shopping = %+v", shop)
	}
	if cards[0].Name != "Food & Drinks" {
		t.Fatalf("biggest room first: %s", cards[0].Name)
	}
}

// afCommitments: ₹1,00,000 income, ₹30,000 rent, a ₹4,000 phone EMI ending
// Jan, a ₹9,000 sofa EMI ending Feb, a ₹5,000 SIP, ₹18,000 food (lowest
// ₹12,000) and ₹9,000 shopping. Dec and Jan leave ₹25,000, Feb ₹29,000,
// Mar on ₹38,000.
func afLoaded(t *testing.T) affordLoaded {
	t.Helper()
	window := []affordMonthFacts{
		afFacts(t, "2026-09", 40, 60000, map[string]float64{"Food & Drinks": 18000, "Shopping": 9000}),
		afFacts(t, "2026-10", 40, 60000, map[string]float64{"Food & Drinks": 18000, "Shopping": 9000}),
		afFacts(t, "2026-11", 40, 55000, map[string]float64{"Food & Drinks": 12000, "Shopping": 9000}),
	}
	for index := range window {
		window[index].Earned = mcRupees(100000)
	}
	return affordLoaded{
		now:    afMonth(t, "2026-12"),
		window: window,
		base: affordCommitments{
			Fixed: []affordNamedAmount{{SubscriptionID: 3, Name: "Rent", Amount: mcRupees(30000)}},
			EMIs: []affordEMI{
				{Name: "Phone EMI", Amount: mcRupees(4000), LastMonth: afMonth(t, "2027-01")},
				{Name: "Sofa EMI", Amount: mcRupees(9000), LastMonth: afMonth(t, "2027-02")},
			},
			Investments: []affordInvestment{{SubscriptionID: 41, Name: "Index SIP", Amount: mcRupees(5000), Kind: "sip"}},
		},
		budgets: map[string]models.Money{},
	}
}

func afRequest(t *testing.T, mode string, edit func(*affordRequest)) affordPlanRequest {
	t.Helper()
	price := 90000.0
	input := affordRequest{}
	input.Item.Name, input.Item.Price, input.Pay.Mode = "MacBook", &price, mode
	if mode == affordModeEMI {
		monthly, months := 30000.0, 3
		input.Pay.Monthly, input.Pay.Months = &monthly, &months
	}
	if edit != nil {
		edit(&input)
	}
	request, fields := validateAffordRequest(input, afMonth(t, "2026-12"))
	if len(fields) > 0 {
		t.Fatalf("invalid request: %v", fields)
	}
	return request
}

func afBuild(t *testing.T, loaded affordLoaded, request affordPlanRequest) affordResponse {
	t.Helper()
	response, fields := buildAfford(request, loaded)
	if len(fields) > 0 {
		t.Fatalf("fields = %v", fields)
	}
	return response
}

func strOrNil(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func TestAffordTimelineAndVerdict(t *testing.T) {
	loaded := afLoaded(t)
	cut := func(amount float64) affordCutInput { return affordCutInput{Category: "Food & Drinks", Amount: &amount} }
	pause := func(months int) affordPauseInput {
		id := uint(41)
		return affordPauseInput{SubscriptionID: &id, Months: months}
	}

	cases := []struct {
		name        string
		edit        func(*affordRequest)
		rooms       []float64
		state       string
		gap         float64
		firstFit    string
		needed      bool
		laterStarts string
	}{
		{"short; EMIs ending lift later months", nil,
			[]float64{25000, 29000, 38000}, affordStateShort, 5000, "2027-03", true, "2027-03"},
		{"a cut makes it tight", func(r *affordRequest) { r.Cuts = []affordCutInput{cut(6000)} },
			[]float64{31000, 35000, 44000}, affordStateTight, 0, "2026-12", false, "<nil>"},
		{"a cut bigger than usual counts only usual", func(r *affordRequest) { r.Cuts = []affordCutInput{cut(50000)} },
			[]float64{43000, 47000, 56000}, affordStateFits, 0, "2026-12", false, "<nil>"},
		{"a later start fits", func(r *affordRequest) { r.StartOverride = "2027-03" },
			[]float64{38000, 38000, 38000}, affordStateFits, 0, "2027-03", false, "<nil>"},
		{"a 1-month pause still short in Feb", func(r *affordRequest) { r.Pauses = []affordPauseInput{pause(1)} },
			[]float64{30000, 29000, 38000}, affordStateShort, 1000, "2027-03", true, "2027-03"},
		{"a 2-month pause: tight, but the last option was needed", func(r *affordRequest) { r.Pauses = []affordPauseInput{pause(2)} },
			[]float64{30000, 34000, 38000}, affordStateTight, 0, "2027-03", true, "2027-03"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := afBuild(t, loaded, afRequest(t, affordModeEMI, tc.edit))
			if len(response.Timeline) != len(tc.rooms) {
				t.Fatalf("timeline = %+v", response.Timeline)
			}
			for index, room := range tc.rooms {
				if response.Timeline[index].Room != room {
					t.Fatalf("month %d room = %v, want %v (%+v)", index, response.Timeline[index].Room, room, response.Timeline)
				}
			}
			if response.Verdict.State != tc.state || response.Verdict.Gap != tc.gap {
				t.Fatalf("verdict = %+v", response.Verdict)
			}
			if strOrNil(response.Verdict.FirstFitMonth) != tc.firstFit || response.Ladder.LastOption.Needed != tc.needed ||
				strOrNil(response.Ladder.LastOption.LaterStartFits) != tc.laterStarts {
				t.Fatalf("first fit %s, needed %v, later %s", strOrNil(response.Verdict.FirstFitMonth),
					response.Ladder.LastOption.Needed, strOrNil(response.Ladder.LastOption.LaterStartFits))
			}
		})
	}

	// The default start is next month; the bar is that month before cuts.
	response := afBuild(t, loaded, afRequest(t, affordModeEMI, nil))
	if response.Start != "2027-01" || response.Need != 30000 {
		t.Fatalf("start %s need %v", response.Start, response.Need)
	}
	if m := response.Month; m.Income != 100000 || m.Fixed != 30000 || m.EMIs != 13000 || m.Investing != 5000 || m.Everyday != 27000 || m.Left != 25000 {
		t.Fatalf("month = %+v", m)
	}
	if ending := response.Timeline[0].Ending; len(ending) != 1 || ending[0].Name != "Phone EMI" {
		t.Fatalf("Jan ending = %+v", ending)
	}
	if ending := response.Timeline[1].Ending; len(ending) != 1 || ending[0].Name != "Sofa EMI" {
		t.Fatalf("Feb ending = %+v", ending)
	}
	ladder := response.Ladder
	if len(ladder.FreesUp) != 2 || ladder.FreesUp[0].LastMonth != "2027-01" || len(ladder.Fixed) != 1 || ladder.Fixed[0].Name != "Rent" {
		t.Fatalf("ladder = %+v", ladder)
	}
	if len(ladder.LastOption.Items) != 1 || ladder.LastOption.Items[0].Kind != "sip" || *ladder.LastOption.Items[0].SubscriptionID != 41 {
		t.Fatalf("last option = %+v", ladder.LastOption)
	}
	if len(ladder.Everyday) != 2 || ladder.Everyday[0].Category != "Food & Drinks" || ladder.Everyday[0].Suggested != 6000 {
		t.Fatalf("everyday = %+v", ladder.Everyday)
	}
}

func TestAffordVerdict(t *testing.T) {
	row := func(room, need float64) affordTimelineMonth {
		return affordTimelineMonth{Room: mcRupees(room), Need: mcRupees(need)}
	}
	cases := []struct {
		name  string
		rows  []affordTimelineMonth
		state string
		gap   float64
		spare float64
	}{
		{"10% to spare every month", []affordTimelineMonth{row(11000, 10000), row(20000, 10000)}, affordStateFits, 0, 1000},
		{"under 10% in one month", []affordTimelineMonth{row(10900, 10000), row(20000, 10000)}, affordStateTight, 0, 900},
		{"exactly zero is tight", []affordTimelineMonth{row(10000, 10000)}, affordStateTight, 0, 0},
		{"short by the worst month", []affordTimelineMonth{row(9000, 10000), row(4000, 10000), row(20000, 10000)}, affordStateShort, 6000, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verdict := affordVerdict(tc.rows)
			if verdict.State != tc.state || verdict.Gap != mcRupees(tc.gap) || verdict.Spare != mcRupees(tc.spare) {
				t.Fatalf("verdict = %+v", verdict)
			}
		})
	}
}

func TestAffordLastOptionRules(t *testing.T) {
	loaded := afLoaded(t)
	// Goal set-asides and one-off investing in every month.
	for index := range loaded.window {
		loaded.window[index].SetAside = mcRupees(2000)
		loaded.window[index].Investing = mcRupees(3000)
	}
	response := afBuild(t, loaded, afRequest(t, affordModeEMI, nil))
	if response.Month.Investing != 10000 || response.Month.SetAside != 2000 {
		t.Fatalf("investing counts SIP, extra and set-asides: %+v", response.Month)
	}
	items := response.Ladder.LastOption.Items
	if len(items) != 2 || items[1].Kind != affordPauseKindOneOff || items[1].SubscriptionID != nil || items[1].Amount != 3000 {
		t.Fatalf("set-asides are never offered as a pause: %+v", items)
	}
	// One-off investing can be paused; a goal set-aside or another id cannot.
	oneOff := afRequest(t, affordModeEMI, func(r *affordRequest) {
		r.Pauses = []affordPauseInput{{Kind: affordPauseKindOneOff, Months: 3}}
	})
	if paused := afBuild(t, loaded, oneOff); paused.Timeline[0].Room != response.Timeline[0].Room+3000 {
		t.Fatalf("one-off pause: %v vs %v", paused.Timeline[0].Room, response.Timeline[0].Room)
	}
	id := uint(999)
	bad := afRequest(t, affordModeEMI, func(r *affordRequest) { r.Pauses = []affordPauseInput{{SubscriptionID: &id, Months: 1}} })
	if _, fields := buildAfford(bad, loaded); fields["pauses"] == "" {
		t.Fatal("a pause naming nothing pausable is refused")
	}
	// Essentials are never cut: a cut on a fixed category counts nothing.
	loaded.window[0].Fixed[leakCategoryKey("Health")] = mcRupees(5000)
	loaded.window[0].Names[leakCategoryKey("Health")] = "Health"
	healthCut := afRequest(t, affordModeEMI, func(r *affordRequest) {
		amount := 5000.0
		r.Cuts = []affordCutInput{{Category: "Health", Amount: &amount}}
	})
	if cut := afBuild(t, loaded, healthCut); cut.Timeline[0].Room != response.Timeline[0].Room {
		t.Fatalf("health was cut: %v vs %v", cut.Timeline[0].Room, response.Timeline[0].Room)
	}
}

func TestAffordPayModes(t *testing.T) {
	loaded := afLoaded(t)

	t.Run("save up by a month", func(t *testing.T) {
		response := afBuild(t, loaded, afRequest(t, affordModeSaveUp, func(r *affordRequest) {
			price := 120000.0
			r.Item.Price, r.Pay.By = &price, "2027-06"
		}))
		// From this month (Dec) to June, both counted, as a goal counts them.
		if response.SaveUp == nil || response.SaveUp.Monthly != 17143 || response.SaveUp.Months != 7 || response.SaveUp.By != "2027-06" {
			t.Fatalf("save up = %+v", response.SaveUp)
		}
		if response.Need != 17143 || len(response.Timeline) != 7 || response.Verdict.State != affordStateFits || response.Cash != nil {
			t.Fatalf("response = %+v", response)
		}
	})
	t.Run("save up a monthly amount, rounded up", func(t *testing.T) {
		response := afBuild(t, loaded, afRequest(t, affordModeSaveUp, func(r *affordRequest) {
			price, monthly := 100000.0, 30000.0
			r.Item.Price, r.Pay.Monthly = &price, &monthly
		}))
		if response.SaveUp.Months != 4 || response.SaveUp.By != "2027-03" || response.Verdict.State != affordStateShort || response.Verdict.Gap != 5000 {
			t.Fatalf("save up = %+v verdict %+v", response.SaveUp, response.Verdict)
		}
	})
	t.Run("ceil to the rupee", func(t *testing.T) {
		if got := affordSaveMonthly(mcRupees(50000), 6); got != mcRupees(8334) {
			t.Fatalf("monthly = %v", got)
		}
	})

	withCash := loaded
	withCash.cash = []affordCashAccount{{Name: "HDFC", Balance: 150000}, {Name: "SBI", Balance: -2000}}
	full := func(price float64) affordResponse {
		return afBuild(t, withCash, afRequest(t, affordModeFull, func(r *affordRequest) { r.Item.Price = &price }))
	}
	t.Run("full: cash covers it", func(t *testing.T) {
		response := full(120000)
		if response.Cash == nil || response.Cash.Total != 150000 || len(response.Cash.Accounts) != 2 ||
			response.Verdict.State != affordStateFits || response.Verdict.Spare != 30000 || response.Start != "2026-12" || response.SaveUp != nil {
			t.Fatalf("response = %+v cash %+v", response.Verdict, response.Cash)
		}
	})
	t.Run("full: under 10% left is tight", func(t *testing.T) {
		if response := full(140000); response.Verdict.State != affordStateTight || response.Verdict.Spare != 10000 {
			t.Fatalf("verdict = %+v", response.Verdict)
		}
	})
	t.Run("full: short of cash saves the rest", func(t *testing.T) {
		response := full(200000)
		if response.Verdict.State != affordStateShort || response.Cash.ShortBy != 50000 {
			t.Fatalf("verdict = %+v cash %+v", response.Verdict, response.Cash)
		}
		if response.SaveUp == nil || response.SaveUp.Months != 6 || response.SaveUp.Monthly != 8334 || response.SaveUp.By != "2027-06" || response.Need != 8334 {
			t.Fatalf("save up = %+v", response.SaveUp)
		}
		// Buying in Mar saves ₹25,000 in Jan and Feb: Jan leaves exactly 0.
		if strOrNil(response.Verdict.FirstFitMonth) != "2027-03" || response.Ladder.LastOption.Needed {
			t.Fatalf("first fit %s needed %v", strOrNil(response.Verdict.FirstFitMonth), response.Ladder.LastOption.Needed)
		}
	})
}

func TestValidateAffordRequest(t *testing.T) {
	now := afMonth(t, "2026-12")
	ptr := func(value float64) *float64 { return &value }
	months := func(value int) *int { return &value }
	cases := []struct {
		name  string
		edit  func(*affordRequest)
		field string
	}{
		{"no name", func(r *affordRequest) { r.Item.Name = " " }, "item.name"},
		{"bad kind", func(r *affordRequest) { r.Item.Kind = "yacht" }, "item.kind"},
		{"no price", func(r *affordRequest) { r.Item.Price = nil }, "item.price"},
		{"bad mode", func(r *affordRequest) { r.Pay.Mode = "loan" }, "pay.mode"},
		{"emi without months", func(r *affordRequest) { r.Pay.Months = nil }, "pay.months"},
		{"emi months over 120", func(r *affordRequest) { r.Pay.Months = months(121) }, "pay.months"},
		{"emi without monthly", func(r *affordRequest) { r.Pay.Monthly = nil }, "pay.monthly"},
		{"start in the past", func(r *affordRequest) { r.Pay.Start = "2026-11" }, "pay.start"},
		{"bad start override", func(r *affordRequest) { r.StartOverride = "March" }, "start_override"},
		{"save up with neither", func(r *affordRequest) { r.Pay.Mode, r.Pay.Monthly = affordModeSaveUp, nil }, "pay.by"},
		{"save up too slowly", func(r *affordRequest) { r.Pay.Mode, r.Pay.Monthly = affordModeSaveUp, ptr(10) }, "pay.monthly"},
		{"save up by before start", func(r *affordRequest) { r.Pay.Mode, r.Pay.By, r.Pay.Start = affordModeSaveUp, "2027-01", "2027-03" }, "pay.by"},
		{"bad baseline month", func(r *affordRequest) { r.Baseline.ExcludeMonths = []string{"Aug"} }, "baseline.exclude_months"},
		{"zero income override", func(r *affordRequest) { r.Baseline.IncomeOverride = ptr(0) }, "baseline.income_override"},
		{"cut without a category", func(r *affordRequest) { r.Cuts = []affordCutInput{{Amount: ptr(100)}} }, "cuts"},
		{"cut without an amount", func(r *affordRequest) { r.Cuts = []affordCutInput{{Category: "Food"}} }, "cuts"},
		{"pause without months", func(r *affordRequest) { r.Pauses = []affordPauseInput{{Kind: "one_off"}} }, "pauses"},
		{"pause naming nothing", func(r *affordRequest) { r.Pauses = []affordPauseInput{{Months: 2}} }, "pauses"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := affordRequest{}
			input.Item.Name, input.Item.Price = "Phone", ptr(60000)
			input.Pay.Mode, input.Pay.Monthly, input.Pay.Months = affordModeEMI, ptr(10000), months(6)
			tc.edit(&input)
			if _, fields := validateAffordRequest(input, now); fields[tc.field] == "" {
				t.Fatalf("expected a %s error, got %v", tc.field, fields)
			}
		})
	}
	// "now" is this month; save up "by" beats a monthly amount.
	input := affordRequest{}
	input.Item.Name, input.Item.Price = "Phone", ptr(60000)
	input.Pay.Mode, input.Pay.Start, input.Pay.By, input.Pay.Monthly = affordModeSaveUp, "now", "2027-05", ptr(1)
	request, fields := validateAffordRequest(input, now)
	if len(fields) > 0 || request.start != now || request.by == nil || request.monthly != 0 {
		t.Fatalf("request %+v fields %v", request, fields)
	}
}

func TestAffordCheckEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	afSeedUser(t, user.ID)

	body := map[string]any{
		"item": map[string]any{"name": "MacBook", "kind": "laptop", "price": 90000},
		"pay":  map[string]any{"mode": "emi", "monthly": 30000, "months": 3},
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/plans/afford", "", body, http.StatusUnauthorized)
	bad := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/plans/afford", token,
		map[string]any{"item": map[string]any{"name": "x"}, "pay": map[string]any{"mode": "emi"}}, http.StatusUnprocessableEntity)
	if bad["error"] != "invalid_afford" {
		t.Fatalf("bad = %v", bad)
	}
	fields := bad["fields"].(map[string]any)
	for _, field := range []string{"item.price", "pay.monthly", "pay.months"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("missing %s in %v", field, fields)
		}
	}

	check := performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford", token, body, http.StatusOK)
	afAssertSeeded(t, check)

	// Other users' rows never count.
	_, otherToken := createBillingTestUserSession(t)
	other := performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford", otherToken, body, http.StatusOK)
	if other.Baseline.IncomeSource != affordIncomeNone || len(other.Ladder.Everyday) != 0 || other.Verdict.State != affordStateShort {
		t.Fatalf("other = %+v", other.Baseline)
	}
}

// afSeedUser logs three months: salary ₹1,00,000, rent ₹30,000, food and
// shopping, a ₹3,000 dinner of which a friend owes ₹1,500 (Nov), an active
// Netflix and SIP, a card EMI ending Jan and a Shopping budget.
func afSeedUser(t *testing.T, userID uint) {
	t.Helper()
	for _, month := range []string{"2026-09", "2026-10", "2026-11"} {
		mcEntry(t, userID, month+"-01", "Salary", 100000, func(e *models.Entry) { e.Type = "income"; e.Category = "Salary" })
		mcEntry(t, userID, month+"-02", "House rent", 30000, withCategory("Bills"))
		mcEntry(t, userID, month+"-05", "Groceries", 9000, withCategory("Food & Drinks"))
		mcEntry(t, userID, month+"-12", "Myntra", 9000, withCategory("Shopping"))
		for day := 10; day < 20; day++ {
			mcEntry(t, userID, month+"-"+string([]byte{'0' + byte(day/10), '0' + byte(day%10)}), "Chai", 100, withCategory("Food & Drinks"))
		}
	}
	dinner := mcEntry(t, userID, "2026-11-20", "Dinner", 3000, withCategory("Food & Drinks"))
	friend := models.SplitFriend{UserID: userID, Name: "Rahul"}
	if err := database.DB.Create(&friend).Error; err != nil {
		t.Fatal(err)
	}
	bill := models.SplitBill{UserID: userID, EntryID: &dinner.ID, Title: "Dinner", TotalAmount: mcRupees(3000), Date: "2026-11-20",
		Participants: []models.SplitParticipant{{UserID: userID, FriendID: friend.ID, ShareAmount: mcRupees(1500), Direction: splitDirectionFriendOwesUser}}}
	if err := database.DB.Create(&bill).Error; err != nil {
		t.Fatal(err)
	}
	for _, subscription := range []models.Subscription{
		{UserID: userID, Name: "Netflix", Amount: mcRupees(649), NextDueDate: "2026-12-20", Status: "active", Kind: "subscription", BillingInterval: "monthly"},
		{UserID: userID, Name: "Index SIP", Amount: mcRupees(5000), NextDueDate: "2026-12-05", Status: "active", Kind: "investment", BillingInterval: "monthly"},
	} {
		if err := database.DB.Create(&subscription).Error; err != nil {
			t.Fatal(err)
		}
	}
	card := models.Account{UserID: userID, Name: "Regalia", Type: "credit_card"}
	if err := database.DB.Create(&card).Error; err != nil {
		t.Fatal(err)
	}
	plan := models.CardEMIPlan{UserID: userID, AccountID: card.ID, Title: "Phone EMI", Principal: mcRupees(24000), TenureMonths: 6,
		MonthlyAmount: mcRupees(4000), PurchasedOn: "2026-07-15", FirstInstallment: "2026-08-15", Status: emiPlanActive}
	if err := database.DB.Create(&plan).Error; err != nil {
		t.Fatal(err)
	}
	for seq, due := range []string{"2026-08-15", "2026-09-15", "2026-10-15", "2026-11-15", "2026-12-15", "2027-01-15"} {
		status := emiInstallmentScheduled
		if seq < 4 {
			status = "paid"
		}
		installment := models.CardEMIInstallment{PlanID: plan.ID, UserID: userID, AccountID: card.ID, Seq: seq + 1, DueDate: due,
			Amount: mcRupees(4000), PrincipalPart: mcRupees(4000), Status: status}
		if err := database.DB.Create(&installment).Error; err != nil {
			t.Fatal(err)
		}
	}
	budget := models.Budget{UserID: userID, Name: "Shopping", Period: "monthly", Category: "Shopping", LimitAmount: mcRupees(8000), Active: true}
	if err := database.DB.Create(&budget).Error; err != nil {
		t.Fatal(err)
	}
}

func afAssertSeeded(t *testing.T, check affordResponse) {
	t.Helper()
	if len(check.Baseline.Months) != 3 || check.Baseline.Confidence != affordConfidenceNormal || check.Baseline.IncomeSource != affordIncomeLogged ||
		check.Baseline.PaidForOthers != 0 || check.Start != "2027-01" || check.BasedOn == "" {
		// Paid for others is the median over three months: ₹1,500 in one.
		t.Fatalf("baseline = %+v start %s", check.Baseline, check.Start)
	}
	// Income 1,00,000; fixed: rent 30,000; EMI 4,000 in Jan; SIP 5,000;
	// everyday: food 10,000, shopping 9,000, Netflix 649.
	m := check.Month
	if m.Income != 100000 || m.Fixed != 30000 || m.EMIs != 4000 || m.Investing != 5000 || m.Everyday != 19649 || m.Left != 41351 {
		t.Fatalf("month = %+v", m)
	}
	if len(check.Timeline) != 3 || check.Timeline[0].Ending[0].Name != "Phone EMI" || check.Timeline[1].Room != 45351 {
		t.Fatalf("timeline = %+v", check.Timeline)
	}
	if check.Verdict.State != affordStateFits || strOrNil(check.Verdict.FirstFitMonth) != "2026-12" {
		t.Fatalf("verdict = %+v", check.Verdict)
	}
	var shopping *affordEverydayView
	for index := range check.Ladder.Everyday {
		if check.Ladder.Everyday[index].Category == "Shopping" {
			shopping = &check.Ladder.Everyday[index]
		}
	}
	if shopping == nil || shopping.Budget == nil || *shopping.Budget != 8000 || shopping.Suggested != 1000 || shopping.OverBudget == nil {
		t.Fatalf("shopping = %+v", shopping)
	}
	if len(check.Ladder.Subscriptions) != 1 || check.Ladder.Subscriptions[0].Name != "Netflix" ||
		len(check.Ladder.LastOption.Items) != 1 || check.Ladder.LastOption.Needed || len(check.Ladder.FreesUp) != 1 {
		t.Fatalf("ladder = %+v", check.Ladder)
	}
}

func TestAffordRecurringItemsCountOnce(t *testing.T) {
	recurring := []affordRecurringItem{
		{Kind: recurringKindInvestment, Name: "Index fund SIP", Amount: mcRupees(15000), Monthly: mcRupees(15000)},
		{Kind: recurringKindBill, Name: "Rent", Amount: mcRupees(30000), Monthly: mcRupees(30000)},
		{Kind: recurringKindIncome, Name: "Tenant rent", Amount: mcRupees(8000), Monthly: mcRupees(8000)},
	}
	sip := func(id uint, day string) models.Entry {
		return afEntry(id, "2026-11-"+day, "SIP", 15000, func(e *models.Entry) { e.Tag = "Investment"; e.PurposeType = "investment" })
	}
	ctx := affordFactsContext{hints: newAffordAccountHints(nil), recurring: recurring}
	facts := summariseAffordMonth(afMonth(t, "2026-11"), []models.Entry{
		sip(1, "05"),
		afEntry(2, "2026-11-01", "House rent", 30500, withCategory("Bills")),
		afEntry(3, "2026-11-01", "Salary", 120000, afIncome),
		afEntry(4, "2026-11-03", "Tenant rent", 8000, afIncome, func(e *models.Entry) { e.Category = "Other" }),
		sip(5, "20"), // a second SIP that month is extra investing
	}, ctx)
	if facts.Investing != mcRupees(15000) {
		t.Fatalf("the logged SIP is the recurring one; only the second is extra: %v", facts.Investing)
	}
	if len(facts.Fixed) != 0 {
		t.Fatalf("logged rent is the recurring bill: %v", facts.Fixed)
	}
	if facts.Earned != mcRupees(120000) {
		t.Fatalf("salary counts, the recurring tenant rent's row does not: %v", facts.Earned)
	}
	if income, source := detectAffordIncome(nil, mcRupees(8000), []affordMonthFacts{facts}); income != mcRupees(128000) || source != affordIncomeRecurring {
		t.Fatalf("income = %v %s", income, source)
	}

	// A salary that is both recurring and logged counts once.
	salaried := affordFactsContext{hints: ctx.hints, recurring: []affordRecurringItem{
		{Kind: recurringKindIncome, Name: "Salary", Amount: mcRupees(120000), Monthly: mcRupees(120000)},
	}}
	month := summariseAffordMonth(afMonth(t, "2026-11"), []models.Entry{afEntry(1, "2026-11-01", "Salary credited", 118000, afIncome)}, salaried)
	if income, _ := detectAffordIncome(nil, mcRupees(120000), []affordMonthFacts{month}); income != mcRupees(120000) {
		t.Fatalf("salary counted twice: %v", income)
	}
	// A different amount is not the same payment.
	if affordAmountWithin(mcRupees(20000), mcRupees(15000), affordStandardBand) || !affordNamesMatch("SIP", "Index fund SIP") || affordNamesMatch("Gym", "Index fund SIP") {
		t.Fatal("matching rules")
	}
}

func TestAffordFixRoundRules(t *testing.T) {
	loaded := afLoaded(t)
	// Excluding every month is refused rather than read as an empty month.
	all := afRequest(t, affordModeEMI, func(r *affordRequest) { r.Baseline.ExcludeMonths = []string{"2026-09", "2026-10", "2026-11"} })
	if _, fields := buildAfford(all, loaded); fields["baseline.exclude_months"] == "" {
		t.Fatal("excluding every month must be refused")
	}

	// Logged EMIs are an EMI with no end: in every month, never "frees up".
	for index := range loaded.window {
		loaded.window[index].LoggedEMI = mcRupees(25000)
	}
	response := afBuild(t, loaded, afRequest(t, affordModeEMI, nil))
	if response.Month.EMIs != 38000 || response.Timeline[2].Room != 13000 || len(response.Ladder.FreesUp) != 2 {
		t.Fatalf("month %+v timeline %+v frees up %+v", response.Month, response.Timeline, response.Ladder.FreesUp)
	}

	// A subscription dropped twice is dropped once; a pause sent twice is
	// one pause, for the longer.
	loaded = afLoaded(t)
	loaded.base.Subscriptions = []affordNamedAmount{{SubscriptionID: 7, Name: "Netflix", Amount: mcRupees(649)}}
	base := afBuild(t, loaded, afRequest(t, affordModeEMI, nil))
	id, sip := uint(7), uint(41)
	twice := afBuild(t, loaded, afRequest(t, affordModeEMI, func(r *affordRequest) {
		r.Cuts = []affordCutInput{{SubscriptionID: &id}, {SubscriptionID: &id}}
		r.Pauses = []affordPauseInput{{SubscriptionID: &sip, Months: 1}, {SubscriptionID: &sip, Months: 2}}
	}))
	if twice.Timeline[0].Room != base.Timeline[0].Room+649+5000 || twice.Timeline[1].Room != base.Timeline[1].Room+649+5000 ||
		twice.Timeline[2].Room != base.Timeline[2].Room+649 {
		t.Fatalf("base %+v twice %+v", base.Timeline, twice.Timeline)
	}

	// Pay in full with enough cash: the last option follows the cash
	// verdict, even when the month itself runs short.
	loaded.cash = []affordCashAccount{{Name: "HDFC", Balance: 500000}}
	rich := afBuild(t, loaded, afRequest(t, affordModeFull, func(r *affordRequest) {
		low := 1000.0
		r.Baseline.IncomeOverride = &low
	}))
	if rich.Verdict.State != affordStateFits || rich.Ladder.LastOption.Needed || rich.Timeline[0].Room >= 0 {
		t.Fatalf("verdict %+v needed %v", rich.Verdict, rich.Ladder.LastOption.Needed)
	}

	// Pay in full next month: save this month only, never past the buy month.
	loaded.cash = []affordCashAccount{{Name: "HDFC", Balance: 80000}}
	next := afBuild(t, loaded, afRequest(t, affordModeFull, func(r *affordRequest) { r.Pay.Start = "2027-01" }))
	if next.SaveUp == nil || next.SaveUp.Months != 1 || next.SaveUp.By != "2026-12" || next.Need != 10000 || next.Cash.ShortBy != 10000 ||
		len(next.Timeline) != 1 || next.Timeline[0].Month != "2026-12" || next.Verdict.Gap != 0 {
		t.Fatalf("save up %+v need %v timeline %+v verdict %+v", next.SaveUp, next.Need, next.Timeline, next.Verdict)
	}
}

// The loader's edges, through the endpoint: a loan with a stale due date, a
// friend's EMI pending vs accepted, a logged EMI, a card instalment's entry,
// money lent and an SIP logged by hand beside its recurring item.
func TestAffordLoaderEdges(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)
	userID := user.ID
	create := func(value any) {
		t.Helper()
		if err := database.DB.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, month := range []string{"2026-09", "2026-10", "2026-11"} {
		mcEntry(t, userID, month+"-01", "Salary", 100000, func(e *models.Entry) { e.Type = "income"; e.Category = "Salary" })
		mcEntry(t, userID, month+"-03", "Groceries", 10000, withCategory("Food & Drinks"))
		mcEntry(t, userID, month+"-04", "Home loan EMI", 25000, func(e *models.Entry) { e.Tag = emiInstallmentTag; e.Category = "Bills" })
		mcEntry(t, userID, month+"-05", "SIP", 15000, func(e *models.Entry) { e.Tag = "Investment"; e.PurposeType = "investment" })
		mcEntry(t, userID, month+"-06", "Lent to Amit", 3000, withCategory("Shopping"), func(e *models.Entry) { e.Tag = "Lending" })
	}
	create(&models.Subscription{UserID: userID, Name: "Index fund SIP", Amount: mcRupees(15000), NextDueDate: "2026-12-05",
		Status: "active", Kind: "investment", BillingInterval: "monthly"})
	create(&models.Subscription{UserID: userID, Name: "Car loan", Amount: mcRupees(5000), NextDueDate: "2026-06-05",
		Status: "active", Kind: "loan", BillingInterval: "monthly", TotalInstalments: 12, InstalmentsPaid: 6})
	card := models.Account{UserID: userID, Name: "Regalia", Type: "credit_card"}
	create(&card)
	for index, payer := range []string{models.EMIPayerPending, models.EMIPayerAccepted} {
		plan := models.CardEMIPlan{UserID: userID, AccountID: card.ID, Title: "Friend phone " + payer, Principal: mcRupees(6000), TenureMonths: 3,
			MonthlyAmount: mcRupees(2000), PurchasedOn: "2026-11-01", FirstInstallment: "2026-11-15", Status: emiPlanActive}
		create(&plan)
		billed := mcEntry(t, userID, "2026-11-15", "Friend phone", 2000, func(e *models.Entry) { e.Tag = emiInstallmentTag })
		create(&models.CardEMIInstallment{PlanID: plan.ID, UserID: userID, AccountID: card.ID, Seq: 1, DueDate: "2026-11-15",
			Amount: mcRupees(2000), PrincipalPart: mcRupees(2000), Status: "billed", EntryID: &billed.ID})
		for seq, due := range []string{"2026-12-15", "2027-01-15"} {
			create(&models.CardEMIInstallment{PlanID: plan.ID, UserID: userID, AccountID: card.ID, Seq: seq + 2, DueDate: due,
				Amount: mcRupees(2000), PrincipalPart: mcRupees(2000), Status: emiInstallmentScheduled})
		}
		create(&models.EMIPlanPayer{PlanID: plan.ID, UserID: userID, FriendID: uint(index + 1), GroupID: 1,
			MonthlyAmount: mcRupees(1500), PayByDay: 10, Status: payer})
	}

	check := performJSONRequest[affordResponse](t, router, http.MethodPost, "/v1/plans/afford", token, map[string]any{
		"item": map[string]any{"name": "Phone", "price": 30000},
		"pay":  map[string]any{"mode": "emi", "monthly": 5000, "months": 6},
	}, http.StatusOK)
	// EMIs in Jan: car loan 5,000 (stale date, 6 left: to May) + pending
	// friend plan 2,000 + the accepted one less the friend's 1,500 + logged
	// home loan 25,000. Investing: the SIP once.
	if check.Month.EMIs != 32500 || check.Month.Investing != 15000 || check.Month.Everyday != 10000 || check.Month.Fixed != 0 {
		t.Fatalf("month = %+v", check.Month)
	}
	lastMonths := map[string]string{}
	for _, free := range check.Ladder.FreesUp {
		lastMonths[free.Name] = free.LastMonth
	}
	if lastMonths["Car loan"] != "2027-05" || lastMonths["Friend phone pending"] != "2027-01" || lastMonths["Friend phone accepted"] != "2027-01" || len(lastMonths) != 3 {
		t.Fatalf("frees up = %+v", check.Ladder.FreesUp)
	}
	if len(check.Ladder.LastOption.Items) != 1 || len(check.Ladder.Everyday) != 1 {
		t.Fatalf("ladder = %+v", check.Ladder)
	}
	bad := performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/plans/afford", token, map[string]any{
		"item":     map[string]any{"name": "Phone", "price": 30000},
		"pay":      map[string]any{"mode": "emi", "monthly": 5000, "months": 6},
		"baseline": map[string]any{"exclude_months": []string{"2026-09", "2026-10", "2026-11"}},
	}, http.StatusUnprocessableEntity)
	if bad["error"] != "invalid_afford" {
		t.Fatalf("bad = %v", bad)
	}
}

func TestAffordMatchingRound2(t *testing.T) {
	hints := newAffordAccountHints(nil)
	month := afMonth(t, "2026-11")
	sort := func(recurring []affordRecurringItem, entries ...models.Entry) affordMonthFacts {
		return summariseAffordMonth(month, entries, affordFactsContext{hints: hints, recurring: recurring})
	}
	salary := []affordRecurringItem{{Kind: recurringKindIncome, Name: "Acme salary", Category: "Salary", Amount: mcRupees(100000), Monthly: mcRupees(100000)}}

	t.Run("a recurring salary logged under any name counts once", func(t *testing.T) {
		for _, logged := range []models.Entry{
			afEntry(1, "2026-11-01", "Salary credited", 100000, afIncome),
			afEntry(1, "2026-11-01", "Nov pay", 85000, afIncome, func(e *models.Entry) { e.Category = "Other" }),
		} {
			facts := sort(salary, logged)
			if income, _ := detectAffordIncome(nil, mcRupees(100000), []affordMonthFacts{facts}); income != mcRupees(100000) {
				t.Fatalf("%s: income = %v", logged.Title, income)
			}
		}
	})
	t.Run("a separate income still adds up", func(t *testing.T) {
		tenant := []affordRecurringItem{{Kind: recurringKindIncome, Name: "Tenant rent", Amount: mcRupees(8000), Monthly: mcRupees(8000)}}
		facts := sort(tenant, afEntry(1, "2026-11-01", "Salary", 120000, afIncome))
		if income, _ := detectAffordIncome(nil, mcRupees(8000), []affordMonthFacts{facts}); income != mcRupees(128000) {
			t.Fatalf("income = %v", income)
		}
	})
	t.Run("a varying bill is the bill", func(t *testing.T) {
		bill := []affordRecurringItem{{Kind: recurringKindBill, Name: "Electricity", Amount: mcRupees(2000), Monthly: mcRupees(2000)}}
		facts := sort(bill, afEntry(1, "2026-11-05", "Electricity bill", 2400, withCategory("Bills")))
		if len(facts.Fixed) != 0 {
			t.Fatalf("electricity counted twice: %v", facts.Fixed)
		}
		// Capped at its month: a second bill in the month is not absorbed.
		facts = sort(bill, afEntry(1, "2026-11-05", "Electricity", 2400, withCategory("Bills")),
			afEntry(2, "2026-11-20", "Electricity", 2400, withCategory("Bills")))
		if facts.Fixed[leakCategoryKey("Bills")] != mcRupees(2400) {
			t.Fatalf("fixed = %v", facts.Fixed)
		}
	})
	t.Run("a yearly item absorbs its payment", func(t *testing.T) {
		yearly := []affordRecurringItem{{Kind: recurringKindBill, Name: "Car insurance", Amount: mcRupees(12000), Monthly: mcRupees(1000)}}
		if facts := sort(yearly, afEntry(1, "2026-11-05", "Car insurance", 12000, withCategory("Bills"))); len(facts.Fixed) != 0 {
			t.Fatalf("fixed = %v", facts.Fixed)
		}
	})
	t.Run("names must really match", func(t *testing.T) {
		items := []affordRecurringItem{
			{Kind: recurringKindSubscription, Name: "Gym", Amount: mcRupees(2000), Monthly: mcRupees(2000)},
			{Kind: recurringKindSubscription, Name: "Swiggy One", Amount: mcRupees(300), Monthly: mcRupees(300)},
			{Kind: recurringKindLoan, Name: "EMI", Amount: mcRupees(4000), Monthly: mcRupees(4000)},
		}
		facts := sort(items,
			afEntry(1, "2026-11-05", "Gym shoes", 2000),
			afEntry(2, "2026-11-06", "Dinner", 300, withCategory("Food & Drinks"), withMerchant("Swiggy One")),
			afEntry(3, "2026-11-07", "Swiggy", 300, withCategory("Food & Drinks")),
			afEntry(4, "2026-11-08", "Phone EMI", 4000, func(e *models.Entry) { e.Tag = emiInstallmentTag }),
		)
		if facts.Everyday[leakCategoryKey("Shopping")] != mcRupees(2000) || facts.Everyday[leakCategoryKey("Food & Drinks")] != mcRupees(600) ||
			facts.LoggedEMI != mcRupees(4000) {
			t.Fatalf("everyday %v, logged EMI %v", facts.Everyday, facts.LoggedEMI)
		}
	})
	t.Run("split rent is not one-off", func(t *testing.T) {
		rent := []affordRecurringItem{{Kind: recurringKindBill, Name: "Rent", Amount: mcRupees(15000), Monthly: mcRupees(15000)}}
		split := func(e *models.Entry) { e.Tag = "Split" }
		matched := sort(rent, afEntry(1, "2026-11-01", "Rent", 15000, withCategory("Bills"), split), afEntry(2, "2026-11-02", "Pharmacy", 50000, withCategory("Health")))
		unmatched := sort(nil, afEntry(1, "2026-11-01", "Flat rent", 15000, withCategory("Bills"), split), afEntry(2, "2026-11-02", "Pharmacy", 50000, withCategory("Health")))
		dinner := sort(nil, afEntry(1, "2026-11-01", "Team dinner", 4000, withCategory("Food & Drinks"), split), afEntry(2, "2026-11-02", "Pharmacy", 50000, withCategory("Health")))
		if matched.OneOffSpend != 0 || unmatched.OneOffSpend != 0 || dinner.OneOffSpend != mcRupees(4000) {
			t.Fatalf("one-off: matched %v unmatched %v dinner %v", matched.OneOffSpend, unmatched.OneOffSpend, dinner.OneOffSpend)
		}
	})
	t.Run("a month of autopay rows alone is never the fallback", func(t *testing.T) {
		autopay := afEntry(1, "2026-11-05", "Netflix", 649, func(e *models.Entry) { e.Source = models.EntrySourceRecurring })
		window := []affordMonthFacts{
			summariseAffordMonth(afMonth(t, "2026-09"), nil, affordFactsContext{hints: hints}),
			summariseAffordMonth(afMonth(t, "2026-10"), nil, affordFactsContext{hints: hints}),
			summariseAffordMonth(month, []models.Entry{autopay}, affordFactsContext{hints: hints}),
		}
		if choice := chooseAffordBaseline(window, nil, nil); len(choice.Used) != 0 || choice.Confidence != affordConfidenceEarly {
			t.Fatalf("choice = %+v", choice)
		}
		window[1] = summariseAffordMonth(afMonth(t, "2026-10"), []models.Entry{afEntry(2, "2026-10-03", "Chai", 20)}, affordFactsContext{hints: hints})
		if choice := chooseAffordBaseline(window, nil, nil); len(choice.Used) != 1 || choice.Used[0].Month.String() != "2026-10" {
			t.Fatalf("choice = %+v", choice.Used)
		}
	})
	t.Run("excluding months outside the window, or with no logs, is not an error", func(t *testing.T) {
		empty := affordLoaded{now: afMonth(t, "2026-12"), budgets: map[string]models.Money{}}
		for _, m := range []string{"2026-09", "2026-10", "2026-11"} {
			empty.window = append(empty.window, summariseAffordMonth(afMonth(t, m), nil, affordFactsContext{hints: hints}))
		}
		request := afRequest(t, affordModeEMI, func(r *affordRequest) { r.Baseline.ExcludeMonths = []string{"2026-08", "2026-10"} })
		if _, fields := buildAfford(request, empty); len(fields) > 0 {
			t.Fatalf("fields = %v", fields)
		}
		outside := afRequest(t, affordModeEMI, func(r *affordRequest) { r.Baseline.ExcludeMonths = []string{"2026-05"} })
		if response, fields := buildAfford(outside, afLoaded(t)); len(fields) > 0 || len(response.Baseline.Months) != 3 {
			t.Fatalf("fields = %v months %v", fields, response.Baseline.Months)
		}
	})
}
