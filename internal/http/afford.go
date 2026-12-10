package http

import (
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
"Can I afford it?" (B6): POST /v1/plans/afford. Free and rule-based (never a
model), stateless (nothing stored): the app re-posts with each cut, pause or
start month, and the server stays the one source of the maths. Everything is
"Based on what you logged"; it never claims to know a bank balance beyond
the balances the user tracks in Finnri.

The baseline rules are in afford_baseline.go, the ladder and the month
arithmetic in afford_ladder.go. Contract: B6_AFFORD_CONTRACT.md (10 Dec).
*/

const (
	affordModeEMI    = "emi"
	affordModeFull   = "full"
	affordModeSaveUp = "save_up"

	affordMaxPrice = 100_000_000 // ₹10 crore
	affordMaxItems = 50          // cuts, pauses, baseline months
)

var affordItemKinds = map[string]bool{"laptop": true, "phone": true, "vehicle": true, "trip": true, "home": true, "other": true}

// ---------------------------------------------------------------------------
// Request

type affordRequest struct {
	Item struct {
		Name  string   `json:"name"`
		Kind  string   `json:"kind"`
		Price *float64 `json:"price"`
	} `json:"item"`
	Pay struct {
		Mode    string   `json:"mode"`
		Monthly *float64 `json:"monthly"`
		Months  *int     `json:"months"`
		Start   string   `json:"start"`
		By      string   `json:"by"`
	} `json:"pay"`
	Baseline struct {
		ExcludeMonths  []string `json:"exclude_months"`
		IncludeMonths  []string `json:"include_months"`
		IncomeOverride *float64 `json:"income_override"`
	} `json:"baseline"`
	Cuts          []affordCutInput   `json:"cuts"`
	Pauses        []affordPauseInput `json:"pauses"`
	StartOverride string             `json:"start_override"`
}

// affordPlanRequest is a validated request.
type affordPlanRequest struct {
	price          models.Money
	mode           string
	monthly        models.Money // emi; save_up when given
	months         int          // emi
	start          affordMonth  // effective: start_override, pay.start or the default
	by             *affordMonth // save_up
	include        map[affordMonth]bool
	exclude        map[affordMonth]bool
	incomeOverride *models.Money
	cuts           []affordCutInput
	pauses         []affordPauseInput
}

func validAffordRupees(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value > 0 && value <= affordMaxPrice
}

// validateAffordRequest checks the request against now's month; fields is
// empty when it is valid.
func validateAffordRequest(input affordRequest, now affordMonth) (affordPlanRequest, map[string]string) {
	fields := map[string]string{}
	plan := affordPlanRequest{include: map[affordMonth]bool{}, exclude: map[affordMonth]bool{}, cuts: input.Cuts, pauses: input.Pauses}

	if name := strings.TrimSpace(input.Item.Name); name == "" || len([]rune(name)) > 120 {
		fields["item.name"] = "is required, at most 120 characters"
	}
	if kind := strings.ToLower(strings.TrimSpace(input.Item.Kind)); kind != "" && !affordItemKinds[kind] {
		fields["item.kind"] = "must be laptop, phone, vehicle, trip, home or other"
	}
	if input.Item.Price == nil || !validAffordRupees(*input.Item.Price) {
		fields["item.price"] = "must be more than 0 and at most 10 crore"
	} else {
		plan.price = moneyFromRupees(*input.Item.Price)
	}

	month := func(field, value string, allowNow bool) (affordMonth, bool) {
		value = strings.TrimSpace(value)
		if allowNow && strings.EqualFold(value, "now") {
			return now, true
		}
		parsed, ok := parseAffordMonth(value)
		if !ok {
			fields[field] = "must use YYYY-MM"
			return 0, false
		}
		if parsed < now || parsed > now+affordMaxPlanMonths {
			fields[field] = "must be this month or later, within 10 years"
			return 0, false
		}
		return parsed, true
	}

	plan.mode = strings.ToLower(strings.TrimSpace(input.Pay.Mode))
	defaultStart := now + 1
	switch plan.mode {
	case affordModeEMI:
		if input.Pay.Monthly == nil || !validAffordRupees(*input.Pay.Monthly) {
			fields["pay.monthly"] = "is required for an EMI and must be more than 0"
		} else {
			plan.monthly = moneyFromRupees(*input.Pay.Monthly)
		}
		if input.Pay.Months == nil || *input.Pay.Months < 1 || *input.Pay.Months > affordMaxPlanMonths {
			fields["pay.months"] = "is required for an EMI, 1 to 120"
		} else {
			plan.months = *input.Pay.Months
		}
	case affordModeFull:
		defaultStart = now
	case affordModeSaveUp:
		// Saving starts this month, both ends counted, the way a goal counts
		// its months (B2): the goal "Start a goal" makes asks the same amount.
		defaultStart = now
		hasBy := strings.TrimSpace(input.Pay.By) != ""
		if !hasBy && input.Pay.Monthly == nil {
			fields["pay.by"] = "give a target month or a monthly amount"
		}
		if input.Pay.Monthly != nil && !hasBy {
			if !validAffordRupees(*input.Pay.Monthly) {
				fields["pay.monthly"] = "must be more than 0"
			} else {
				plan.monthly = moneyFromRupees(*input.Pay.Monthly)
			}
		}
		if hasBy {
			if by, ok := month("pay.by", input.Pay.By, false); ok {
				plan.by = &by
			}
		}
	default:
		fields["pay.mode"] = "must be emi, full or save_up"
	}

	plan.start = defaultStart
	if strings.TrimSpace(input.Pay.Start) != "" {
		if start, ok := month("pay.start", input.Pay.Start, true); ok {
			plan.start = start
		}
	}
	if strings.TrimSpace(input.StartOverride) != "" {
		if start, ok := month("start_override", input.StartOverride, true); ok {
			plan.start = start
		}
	}
	if plan.mode == affordModeSaveUp {
		if plan.by != nil && *plan.by < plan.start {
			fields["pay.by"] = "must be on or after the start month"
		}
		if plan.by == nil && plan.monthly > 0 && plan.price > 0 && affordSaveMonths(plan.price, plan.monthly) > affordMaxPlanMonths {
			fields["pay.monthly"] = "would take more than 120 months"
		}
	}

	for field, values := range map[string][]string{"baseline.exclude_months": input.Baseline.ExcludeMonths, "baseline.include_months": input.Baseline.IncludeMonths} {
		if len(values) > affordMaxItems {
			fields[field] = "too many months"
			continue
		}
		for _, value := range values {
			parsed, ok := parseAffordMonth(value)
			if !ok {
				fields[field] = "must be YYYY-MM months"
				break
			}
			if field == "baseline.exclude_months" {
				plan.exclude[parsed] = true
			} else {
				plan.include[parsed] = true
			}
		}
	}
	if override := input.Baseline.IncomeOverride; override != nil {
		if !validAffordRupees(*override) {
			fields["baseline.income_override"] = "must be more than 0"
		} else {
			amount := moneyFromRupees(*override)
			plan.incomeOverride = &amount
		}
	}

	if len(input.Cuts) > affordMaxItems {
		fields["cuts"] = "too many cuts"
	}
	for _, cut := range input.Cuts {
		if (strings.TrimSpace(cut.Category) == "") == (cut.SubscriptionID == nil) {
			fields["cuts"] = "each cut names a category or a subscription_id"
			break
		}
		if cut.Amount == nil && cut.SubscriptionID == nil {
			fields["cuts"] = "a category cut needs an amount"
			break
		}
		if cut.Amount != nil && !validAffordRupees(*cut.Amount) {
			fields["cuts"] = "amounts must be more than 0"
			break
		}
	}
	if len(input.Pauses) > affordMaxItems {
		fields["pauses"] = "too many pauses"
	}
	for _, pause := range input.Pauses {
		if pause.Months < 1 || pause.Months > affordMaxPlanMonths {
			fields["pauses"] = "months must be 1 to 120"
			break
		}
		if pause.SubscriptionID == nil && !strings.EqualFold(strings.TrimSpace(pause.Kind), affordPauseKindOneOff) {
			fields["pauses"] = `each pause names a subscription_id or kind "one_off"`
			break
		}
	}
	return plan, fields
}

// ---------------------------------------------------------------------------
// What is loaded from the database

type affordCashAccount struct {
	Name    string  `json:"name"`
	Balance float64 `json:"balance"`
}

type affordLoaded struct {
	now             affordMonth
	window          []affordMonthFacts // oldest first
	recurringIncome models.Money
	// The schedule-based part of the user's month: recurring items and card
	// EMIs. The logged part is added from the baseline.
	base    affordCommitments
	budgets map[string]models.Money
	cash    []affordCashAccount
}

func loadAffordData(userID uint, now time.Time, withCash bool) (affordLoaded, error) {
	nowMonth := affordMonthOf(now.Year(), int(now.Month()))
	loaded := affordLoaded{now: nowMonth, budgets: map[string]models.Money{}}
	first, last := nowMonth-affordWindowMonths, nowMonth-1

	var accounts []models.Account
	if err := database.DB.Where("user_id = ?", userID).Find(&accounts).Error; err != nil {
		return loaded, err
	}
	hints := newAffordAccountHints(accounts)

	var entries []models.Entry
	if err := database.DB.Where("user_id = ? AND date >= ? AND date <= ?", userID, first.firstDay(), last.lastDay()).
		Order("date asc, id asc").Find(&entries).Error; err != nil {
		return loaded, err
	}
	// Friends' shares of bills the user paid, when a split bill links the
	// entry: the user's spending is their own share.
	var bills []models.SplitBill
	if err := database.DB.Preload("Participants").
		Where("user_id = ? AND entry_id IS NOT NULL AND date >= ? AND date <= ?", userID, first.firstDay(), last.lastDay()).
		Find(&bills).Error; err != nil {
		return loaded, err
	}
	othersShare := map[uint]models.Money{}
	for _, bill := range bills {
		for _, participant := range bill.Participants {
			if participant.Direction == splitDirectionFriendOwesUser {
				othersShare[*bill.EntryID] += participant.ShareAmount
			}
		}
	}
	// Recurring items, worked out as the Recurring tab does.
	var subscriptions []models.Subscription
	if err := database.DB.Where("user_id = ? AND status = ?", userID, subscriptionStatusActive).
		Order("id asc").Find(&subscriptions).Error; err != nil {
		return loaded, err
	}
	items := buildSubscriptionResponses(subscriptions, now)
	loaded.recurringIncome = summariseRecurring(items, nil).MonthlyIncome
	recurring := make([]affordRecurringItem, 0, len(items))
	for _, item := range items {
		monthly := item.Schedule.MonthlyEquivalent
		recurring = append(recurring, affordRecurringItem{
			Kind: item.Kind, Name: item.Name, Merchant: item.Merchant, Category: item.Category, Amount: item.Amount, Monthly: monthly,
		})
		named := affordNamedAmount{SubscriptionID: item.ID, Name: item.Name, Amount: monthly}
		switch item.Kind {
		case recurringKindIncome:
		case recurringKindBill:
			loaded.base.Fixed = append(loaded.base.Fixed, named)
		case recurringKindLoan:
			if item.Schedule.Completed {
				continue
			}
			end, ok := parseAffordMonth(affordPrefix(item.Schedule.EndDate, 7))
			if item.Schedule.TotalInstalments == 0 || !ok {
				// No tenure, or dates that do not parse: a fixed cost.
				loaded.base.Fixed = append(loaded.base.Fixed, named)
				continue
			}
			// A stale next due date must not end a loan that still has
			// instalments to pay.
			if floor := nowMonth + affordMonth(item.Schedule.RemainingInstalments-1); end < floor {
				end = floor
			}
			loaded.base.EMIs = append(loaded.base.EMIs, affordEMI{Name: item.Name, Amount: monthly, LastMonth: end})
		case recurringKindInvestment:
			loaded.base.Investments = append(loaded.base.Investments, affordInvestment{
				SubscriptionID: item.ID, Name: item.Name, Amount: monthly, Kind: affordInvestmentKind(item.Name, item.Platform),
			})
		default:
			loaded.base.Subscriptions = append(loaded.base.Subscriptions, named)
		}
	}

	// Card EMI plans, less what a friend who accepted pays back each month.
	cardEMIs, err := loadRecurringCardEMIs(userID)
	if err != nil {
		return loaded, err
	}
	var payers []models.EMIPlanPayer
	if err := database.DB.Where("user_id = ? AND status = ?", userID, models.EMIPayerAccepted).
		Find(&payers).Error; err != nil {
		return loaded, err
	}
	friendPays := map[uint]models.Money{}
	for _, payer := range payers {
		friendPays[payer.PlanID] += payer.MonthlyAmount
	}
	for _, emi := range cardEMIs {
		next, ok := parseAffordMonth(affordPrefix(emi.NextDueDate, 7))
		remaining := emi.TotalInstalments - emi.InstalmentsPaid
		amount := emi.MonthlyAmount - friendPays[emi.PlanID]
		if amount <= 0 || !ok || remaining <= 0 {
			continue
		}
		lastMonth := next + affordMonth(remaining-1)
		if floor := nowMonth + affordMonth(remaining-1); lastMonth < floor {
			lastMonth = floor // instalments still scheduled from a past month
		}
		loaded.base.EMIs = append(loaded.base.EMIs, affordEMI{Name: emi.Title, Amount: amount, LastMonth: lastMonth})
	}

	// The entries card EMI instalments wrote, for any plan: counted from the
	// plans above, never as logged spending.
	var instalmentEntries []uint
	if err := database.DB.Model(&models.CardEMIInstallment{}).
		Where("user_id = ? AND entry_id IS NOT NULL", userID).
		Pluck("entry_id", &instalmentEntries).Error; err != nil {
		return loaded, err
	}
	ctx := affordFactsContext{hints: hints, othersShare: othersShare, cardInstalments: map[uint]bool{}, recurring: recurring}
	for _, id := range instalmentEntries {
		ctx.cardInstalments[id] = true
	}
	for month := first; month <= last; month++ {
		loaded.window = append(loaded.window, summariseAffordMonth(month, entries, ctx))
	}

	var budgets []models.Budget
	if err := database.DB.Where("user_id = ? AND active = ? AND period = ?", userID, true, budgetPeriodMonthly).
		Find(&budgets).Error; err != nil {
		return loaded, err
	}
	for _, budget := range budgets {
		if strings.TrimSpace(budget.Category) == "" {
			continue
		}
		key := leakCategoryKey(budget.Category)
		if current, ok := loaded.budgets[key]; !ok || budget.LimitAmount < current {
			loaded.budgets[key] = budget.LimitAmount
		}
	}

	if withCash {
		monthStart, monthEnd := monthToDateWindow(now)
		totals, err := loadAccountLedgerTotals(userID, monthStart, monthEnd)
		if err != nil {
			return loaded, err
		}
		today := now.Format(apiDateLayout)
		for _, account := range accounts {
			if normalizeAccountType(account.Type) == "credit_card" || hints.mealCards[account.ID] {
				continue
			}
			summary := summariseAccount(account, totals[account.ID], linkedWaysFor(account.ID, accounts, totals), cardStatementContext{}, today)
			if summary.RunningBalance == nil {
				continue
			}
			loaded.cash = append(loaded.cash, affordCashAccount{Name: account.Name, Balance: math.Round(*summary.RunningBalance*100) / 100})
		}
	}
	return loaded, nil
}

func affordPrefix(value string, n int) string {
	if len(value) < n {
		return value
	}
	return value[:n]
}

// ---------------------------------------------------------------------------
// Response

type affordBaselineView struct {
	Months        []string         `json:"months"`
	LeftOut       []affordLeftOut  `json:"left_out"`
	Available     []affordMonthUse `json:"available"`
	Confidence    string           `json:"confidence"`
	IncomeSource  string           `json:"income_source"`
	MealCard      float64          `json:"meal_card"`
	PaidForOthers float64          `json:"paid_for_others"`
}

type affordMonthView struct {
	Income    float64 `json:"income"`
	Fixed     float64 `json:"fixed"`
	EMIs      float64 `json:"emis"`
	Investing float64 `json:"investing"`
	// SetAside is the part of investing that is goal money (never offered
	// as a pause). Informational; already inside investing.
	SetAside float64 `json:"set_aside"`
	Everyday float64 `json:"everyday"`
	Left     float64 `json:"left"`
}

type affordVerdictView struct {
	State         string  `json:"state"`
	Gap           float64 `json:"gap"`
	Spare         float64 `json:"spare"`
	FirstFitMonth *string `json:"first_fit_month"`
}

type affordTimelineView struct {
	Month  string         `json:"month"`
	Room   float64        `json:"room"`
	Need   float64        `json:"need"`
	Fits   bool           `json:"fits"`
	Ending []affordEnding `json:"ending"`
}

type affordEverydayView struct {
	Category        string   `json:"category"`
	Usual           float64  `json:"usual"`
	Lowest          float64  `json:"lowest"`
	LowestMonth     string   `json:"lowest_month"`
	Budget          *float64 `json:"budget"`
	OverBudget      *float64 `json:"over_budget"`
	OverBudgetMonth *string  `json:"over_budget_month"`
	Suggested       float64  `json:"suggested"`
	OneOff          bool     `json:"one_off"`
	Cut             float64  `json:"cut"`
}

type affordSubscriptionView struct {
	SubscriptionID uint    `json:"subscription_id"`
	Name           string  `json:"name"`
	Amount         float64 `json:"amount"`
}

type affordFreesUpView struct {
	Name      string  `json:"name"`
	Amount    float64 `json:"amount"`
	LastMonth string  `json:"last_month"`
}

type affordLastOptionItem struct {
	SubscriptionID *uint   `json:"subscription_id"`
	Name           string  `json:"name"`
	Amount         float64 `json:"amount"`
	Kind           string  `json:"kind"`
}

type affordLastOptionView struct {
	Needed         bool                   `json:"needed"`
	LaterStartFits *string                `json:"later_start_fits"`
	Items          []affordLastOptionItem `json:"items"`
}

type affordFixedView struct {
	Name   string  `json:"name"`
	Amount float64 `json:"amount"`
}

type affordLadderView struct {
	Everyday      []affordEverydayView     `json:"everyday"`
	Subscriptions []affordSubscriptionView `json:"subscriptions"`
	FreesUp       []affordFreesUpView      `json:"frees_up"`
	LastOption    affordLastOptionView     `json:"last_option"`
	Fixed         []affordFixedView        `json:"fixed"`
}

type affordCashView struct {
	Total    float64             `json:"total"`
	ShortBy  float64             `json:"short_by"`
	Accounts []affordCashAccount `json:"accounts"`
}

type affordSaveUpView struct {
	Monthly float64 `json:"monthly"`
	By      string  `json:"by"`
	Months  int     `json:"months"`
}

type affordResponse struct {
	Baseline affordBaselineView   `json:"baseline"`
	Month    affordMonthView      `json:"month"`
	Need     float64              `json:"need"`
	Start    string               `json:"start"`
	Verdict  affordVerdictView    `json:"verdict"`
	Timeline []affordTimelineView `json:"timeline"`
	Ladder   affordLadderView     `json:"ladder"`
	Cash     *affordCashView      `json:"cash"`
	SaveUp   *affordSaveUpView    `json:"save_up"`
	BasedOn  string               `json:"based_on"`
}

func monthPointer(month *affordMonth) *string {
	if month == nil {
		return nil
	}
	value := month.String()
	return &value
}

// ---------------------------------------------------------------------------
// The check

// buildAfford runs the whole check on loaded data. fields is non-empty when
// a pause names nothing the user can pause.
func buildAfford(request affordPlanRequest, loaded affordLoaded) (affordResponse, map[string]string) {
	now := loaded.now
	choice := chooseAffordBaseline(loaded.window, request.include, request.exclude)
	used := choice.Used
	usedMonths := make([]affordMonth, len(used))
	for index, facts := range used {
		usedMonths[index] = facts.Month
	}

	// Refuse only when the toggles themselves emptied the baseline: months
	// outside the window, or a user with nothing logged, are not an error.
	if len(used) == 0 && len(request.exclude) > 0 && len(chooseAffordBaseline(loaded.window, request.include, nil).Used) > 0 {
		return affordResponse{}, map[string]string{"baseline.exclude_months": "keep at least one month"}
	}

	c := loaded.base
	c.EMIs = append([]affordEMI(nil), c.EMIs...)
	c.Fixed = append([]affordNamedAmount(nil), c.Fixed...)
	c.Investments = append([]affordInvestment(nil), c.Investments...)
	income, incomeSource := detectAffordIncome(request.incomeOverride, loaded.recurringIncome, used)
	c.Income = income
	if len(used) > 0 {
		c.Everyday = buildAffordEveryday(affordCategories(used, func(f affordMonthFacts) map[string]models.Money { return f.Everyday }, true), usedMonths, loaded.budgets)
		for _, row := range affordCategories(used, func(f affordMonthFacts) map[string]models.Money { return f.Fixed }, false) {
			if usual := medianMoney(row.Values); usual > 0 {
				c.Fixed = append(c.Fixed, affordNamedAmount{Name: row.Name, Amount: usual})
			}
		}
		if extra := affordMedianOf(used, func(f affordMonthFacts) models.Money { return f.Investing }); extra > 0 {
			c.Investments = append(c.Investments, affordInvestment{Name: "Extra investing", Amount: extra, Kind: affordPauseKindOneOff})
		}
		if logged := affordMedianOf(used, func(f affordMonthFacts) models.Money { return f.LoggedEMI }); logged > 0 {
			c.EMIs = append(c.EMIs, affordEMI{Name: "EMIs you logged", Amount: logged, Open: true})
		}
		c.SetAside = affordMedianOf(used, func(f affordMonthFacts) models.Money { return f.SetAside })
	}
	sort.SliceStable(c.Fixed, func(i, j int) bool { return c.Fixed[i].Amount > c.Fixed[j].Amount })
	sort.SliceStable(c.Subscriptions, func(i, j int) bool { return c.Subscriptions[i].Amount > c.Subscriptions[j].Amount })

	pauses, ok := resolveAffordPauses(c, request.pauses)
	if !ok {
		return affordResponse{}, map[string]string{"pauses": "names something that is not one of your investments"}
	}
	cuts := applyAffordCuts(&c, request.cuts)

	months := []string{}
	for _, month := range usedMonths {
		months = append(months, month.String())
	}
	response := affordResponse{
		Baseline: affordBaselineView{
			Months: months, LeftOut: choice.LeftOut, Available: choice.Available, Confidence: choice.Confidence,
			IncomeSource:  incomeSource,
			MealCard:      affordMedianOf(used, func(f affordMonthFacts) models.Money { return f.MealCard }).Float64(),
			PaidForOthers: affordMedianOf(used, func(f affordMonthFacts) models.Money { return f.PaidForOthers }).Float64(),
		},
		Start:   request.start.String(),
		BasedOn: moneyCheckBasedOn,
	}
	response.Month = affordMonthView{
		Income: c.Income.Float64(), Fixed: c.fixedTotal().Float64(), EMIs: c.emisIn(request.start).Float64(),
		Investing: c.investingTotal().Float64(), SetAside: c.SetAside.Float64(), Everyday: c.everydayTotal().Float64(),
		Left: c.room(request.start, 0, 0).Float64(),
	}

	horizon := now + affordFirstFitHorizon
	var timeline, noPauses []affordTimelineMonth
	var need models.Money
	var verdict affordVerdictResult
	var firstFit, laterFit *affordMonth

	slide := func(start affordMonth, count int) {
		timeline = buildAffordTimeline(c, start, count, need, cuts, pauses)
		noPauses = buildAffordTimeline(c, start, count, need, cuts, nil)
		verdict = affordVerdict(timeline)
		firstFit = affordFirstFit(c, now, horizon, count, need, cuts)
		laterFit = affordFirstFit(c, start+1, horizon, count, need, cuts)
	}

	switch request.mode {
	case affordModeEMI:
		need = request.monthly
		slide(request.start, request.months)
	case affordModeSaveUp:
		count := 0
		if request.by != nil {
			count = int(*request.by-request.start) + 1
			need = affordSaveMonthly(request.price, count)
		} else {
			need = request.monthly
			count = affordSaveMonths(request.price, need)
		}
		slide(request.start, count)
		response.SaveUp = &affordSaveUpView{Monthly: need.Float64(), By: (request.start + affordMonth(count-1)).String(), Months: count}
	case affordModeFull:
		var cash models.Money
		accounts := append([]affordCashAccount{}, loaded.cash...)
		for _, account := range accounts {
			if account.Balance > 0 {
				cash += moneyFromRupees(account.Balance)
			}
		}
		response.Cash = &affordCashView{Total: cash.Float64(), Accounts: accounts}
		if cash >= request.price {
			// Cash covers it: one month, nothing to find each month.
			timeline = buildAffordTimeline(c, request.start, 1, 0, cuts, pauses)
			spare := cash - request.price
			verdict = affordVerdictResult{State: affordStateFits, Spare: spare}
			if float64(spare) < affordTightPct*float64(request.price) {
				verdict.State = affordStateTight
			}
			start := request.start
			firstFit = &start
			noPauses = nil // the verdict is about cash: no last option
			break
		}
		shortfall := request.price - cash
		response.Cash.ShortBy = shortfall.Float64()
		saveStart, count, monthly := affordFullSavePlan(shortfall, now, request.start)
		need = monthly
		timeline = buildAffordTimeline(c, saveStart, count, need, cuts, pauses)
		noPauses = buildAffordTimeline(c, saveStart, count, need, cuts, nil)
		verdict = affordVerdict(timeline)
		verdict.State, verdict.Spare = affordStateShort, 0
		response.SaveUp = &affordSaveUpView{Monthly: need.Float64(), By: (saveStart + affordMonth(count-1)).String(), Months: count}
		// The first month to buy in whose saving plan fits. The gap is the
		// monthly saving's shortfall; cash.short_by is the cash gap.
		buyFits := func(buy affordMonth) bool {
			start, months, monthly := affordFullSavePlan(shortfall, now, buy)
			return affordVerdict(buildAffordTimeline(c, start, months, monthly, cuts, nil)).State != affordStateShort
		}
		for buy := now + 1; buy <= horizon; buy++ {
			if buyFits(buy) {
				found := buy
				if firstFit == nil {
					firstFit = &found
				}
				if buy > request.start && laterFit == nil {
					laterFit = &found
				}
			}
		}
	}
	response.Need = need.Float64()
	response.Verdict = affordVerdictView{State: verdict.State, Gap: verdict.Gap.Float64(), Spare: verdict.Spare.Float64(), FirstFitMonth: monthPointer(firstFit)}

	response.Timeline = make([]affordTimelineView, 0, len(timeline))
	for _, month := range timeline {
		response.Timeline = append(response.Timeline, affordTimelineView{
			Month: month.Month.String(), Room: month.Room.Float64(), Need: month.Need.Float64(), Fits: month.fits(), Ending: month.Ending,
		})
	}

	response.Ladder = buildAffordLadderView(c, now)
	// The last option only when the chosen start is still short after cuts
	// (A4); pauses never count towards it.
	response.Ladder.LastOption.Needed = affordVerdict(noPauses).State == affordStateShort
	if response.Ladder.LastOption.Needed {
		response.Ladder.LastOption.LaterStartFits = monthPointer(laterFit)
	}
	return response, nil
}

func buildAffordLadderView(c affordCommitments, now affordMonth) affordLadderView {
	ladder := affordLadderView{
		Everyday: []affordEverydayView{}, Subscriptions: []affordSubscriptionView{}, FreesUp: []affordFreesUpView{},
		Fixed: []affordFixedView{}, LastOption: affordLastOptionView{Items: []affordLastOptionItem{}},
	}
	optional := func(amount *models.Money) *float64 {
		if amount == nil {
			return nil
		}
		value := amount.Float64()
		return &value
	}
	for _, card := range c.Everyday {
		view := affordEverydayView{
			Category: card.Name, Usual: card.Usual.Float64(), Lowest: card.Lowest.Float64(), LowestMonth: card.LowestMonth.String(),
			Budget: optional(card.Budget), OverBudget: optional(card.OverBudget),
			Suggested: card.Suggested.Float64(), OneOff: card.OneOff, Cut: card.Cut.Float64(),
		}
		if card.OverBudget != nil {
			month := card.OverMonth.String()
			view.OverBudgetMonth = &month
		}
		ladder.Everyday = append(ladder.Everyday, view)
	}
	for _, sub := range c.Subscriptions {
		ladder.Subscriptions = append(ladder.Subscriptions, affordSubscriptionView{SubscriptionID: sub.SubscriptionID, Name: sub.Name, Amount: sub.Amount.Float64()})
	}
	emis := append([]affordEMI(nil), c.EMIs...)
	sort.SliceStable(emis, func(i, j int) bool { return emis[i].LastMonth < emis[j].LastMonth })
	for _, emi := range emis {
		if !emi.Open && emi.LastMonth >= now {
			ladder.FreesUp = append(ladder.FreesUp, affordFreesUpView{Name: emi.Name, Amount: emi.Amount.Float64(), LastMonth: emi.LastMonth.String()})
		}
	}
	for _, item := range c.Investments {
		view := affordLastOptionItem{Name: item.Name, Amount: item.Amount.Float64(), Kind: item.Kind}
		if item.SubscriptionID != 0 {
			id := item.SubscriptionID
			view.SubscriptionID = &id
		}
		ladder.LastOption.Items = append(ladder.LastOption.Items, view)
	}
	for _, item := range c.Fixed {
		ladder.Fixed = append(ladder.Fixed, affordFixedView{Name: item.Name, Amount: item.Amount.Float64()})
	}
	return ladder
}

// POST /v1/plans/afford
func (s *Server) checkAfford(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	location := loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)
	now := monthlyReviewNow().In(location)

	var input affordRequest
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	request, fields := validateAffordRequest(input, affordMonthOf(now.Year(), int(now.Month())))
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_afford", "fields": fields})
		return
	}
	loaded, err := loadAffordData(userID, now, request.mode == affordModeFull)
	if err != nil {
		log.Printf("[WARN] afford check user=%d: %v", userID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_afford_check"})
		return
	}
	response, fields := buildAfford(request, loaded)
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_afford", "fields": fields})
		return
	}
	c.JSON(http.StatusOK, response)
}
