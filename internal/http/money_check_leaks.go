package http

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
Goal leaks (B4b): four more money-check kinds that point spending at a goal.
Spec: finnri/docs/savings-goals/PLAN_2026-11-25.md §3.4–3.5 and the Phase 2
decisions P1–P4. Same rules as the rest of the money check: plain SQL and Go
over what the user logged, free, no model.

  - category_creep (L1): a discretionary category well above its usual.
  - repeat_spends (L2): many small spends at one place.
  - freed_money (P3): a pledge budget that came in under its usual.
  - left_over (L7): earned income less spending, set-asides and investments.

Creep and repeat findings carry goal_share, the leak as a share of the pinned
goal's amount for that month (P4).
*/

const (
	moneyCheckKindCreep    = "category_creep"
	moneyCheckKindRepeat   = "repeat_spends"
	moneyCheckKindFreed    = "freed_money"
	moneyCheckKindLeftOver = "left_over"

	leakHistoryMonths   = 3    // L1 and pledges: closed months that make "usual"
	leakCreepPct        = 20.0 // L1, from the plan
	leakRepeatMinCount  = 8    // L2, from the plan
	leakGoalShareCap    = 999  // percent
	leakMaxEntryIDs     = 30   // keeps a finding snapshot small
	leakSuggestionRound = models.Money(50 * 100)

	leakMinCreep       = models.Money(500 * 100) // L1, from the plan
	leakRepeatMaxEach  = models.Money(300 * 100) // L2, from the plan
	leakRepeatMinTotal = models.Money(500 * 100) // L2: eight ₹10 parking slips are not a leak
	leakMinFreed       = models.Money(100 * 100) // P3
	leakMinLeftOver    = models.Money(500 * 100) // L7
)

// MoneyCheckGoalShare is a leak as a share of the pinned goal's month.
type MoneyCheckGoalShare struct {
	GoalID   uint   `json:"goal_id"`
	GoalName string `json:"goal_name"`
	Percent  int    `json:"percent"`
}

// ---------------------------------------------------------------------------
// What can be a leak

// Words in a category name that mark spending nobody should be nudged to cut:
// a roof, bills, loans, health, school, money moved or saved, family support.
// Whole words; a word that starts with one of the prefixes counts too.
var (
	leakEssentialWords = map[string]bool{
		"emi": true, "emis": true, "sip": true, "sips": true, "fee": true, "fees": true,
		"tax": true, "taxes": true, "gst": true, "tds": true, "ppf": true, "nps": true,
		"lic": true, "rd": true, "fd": true, "gas": true, "water": true,
	}
	leakEssentialPrefixes = []string{
		"rent", "bill", "utilit", "electric", "maintenance", "society",
		"loan", "mortgage", "health", "medic", "hospital", "doctor", "pharma", "clinic",
		"educat", "school", "tuition", "college", "universit", "course",
		"invest", "mutual", "stock", "saving", "insur", "transfer", "salar", "family",
	}
)

// Everyday needs bought often and in small amounts: milk, vegetables, the
// commute, fuel. Many small spends there are a routine, not a leak, so the
// repeat check (L2) leaves them out. Category creep (L1) still sees them.
var (
	leakEverydayPrefixes = []string{
		"grocer", "vegetab", "fruit", "milk", "dairy", "newspaper", "transport", "commut",
		"travel", "fuel", "petrol", "diesel", "parking",
	}
	// Short words match whole: "bus" must not catch "business".
	leakEverydayWords = map[string]bool{
		"metro": true, "bus": true, "train": true, "auto": true, "autos": true, "cab": true, "cabs": true, "toll": true, "tolls": true,
	}
)

func isEverydayNeedCategory(category string) bool {
	words := strings.FieldsFunc(strings.ToLower(category), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, word := range words {
		if leakEverydayWords[word] {
			return true
		}
		for _, prefix := range leakEverydayPrefixes {
			if strings.HasPrefix(word, prefix) {
				return true
			}
		}
	}
	return false
}

// isDiscretionaryCategory: a category a leak may name. Empty and unknown
// ("Uncategorized") never are: a pledge needs a real category.
func isDiscretionaryCategory(category string) bool {
	lower := strings.ToLower(strings.TrimSpace(category))
	if lower == "" || lower == "uncategorized" {
		return false
	}
	words := strings.FieldsFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, word := range words {
		if leakEssentialWords[word] {
			return false
		}
		for _, prefix := range leakEssentialPrefixes {
			if strings.HasPrefix(word, prefix) {
				return false
			}
		}
	}
	return true
}

// leakEligibleEntry: spending a leak may count. On top of the spending clause
// (no card bills, friends' EMIs, investments or set-asides): no autopay rows
// (bills and plans, which the price checks watch), no EMI instalments, nothing
// filed under an occasion (a planned one-off), and only discretionary
// categories.
func leakEligibleEntry(entry models.Entry) bool {
	if entry.Source == models.EntrySourceRecurring || entry.EventID != nil ||
		strings.EqualFold(strings.TrimSpace(entry.Tag), emiInstallmentTag) {
		return false
	}
	return isDiscretionaryCategory(entry.Category)
}

func leakCategoryKey(category string) string { return normalizeRecurringKeyPart(category) }

// leakMonth is one calendar month as day strings.
type leakMonth struct{ start, end string }

// leakPriorMonths are the closed months before the scope's, oldest first.
func leakPriorMonths(scope moneyCheckScope) []leakMonth {
	months := make([]leakMonth, 0, leakHistoryMonths)
	for back := leakHistoryMonths; back >= 1; back-- {
		start := scope.start.AddDate(0, -back, 0)
		months = append(months, leakMonth{start.Format(apiDateLayout), start.AddDate(0, 1, -1).Format(apiDateLayout)})
	}
	return months
}

// leakMonthsWithData counts the months in which the user logged anything at
// all, so a month before they started using Finnri is not read as ₹0.
func leakMonthsWithData(userID uint, months []leakMonth) (int, []bool, error) {
	count := 0
	has := make([]bool, len(months))
	for index, month := range months {
		// One row is enough to know; COUNT would read them all.
		var ids []uint
		if err := database.DB.Model(&models.Entry{}).
			Where("user_id = ? AND date >= ? AND date <= ?", userID, month.start, month.end).
			Limit(1).Pluck("id", &ids).Error; err != nil {
			return 0, nil, err
		}
		if len(ids) > 0 {
			has[index] = true
			count++
		}
	}
	return count, has, nil
}

// leakCategoryTotals is each discretionary category's spend per month: index
// i of the slice is months[i]. Names keep the latest casing seen.
type leakCategoryTotals struct {
	totals map[string][]models.Money
	names  map[string]string
}

func loadLeakCategoryTotals(userID uint, months []leakMonth) (leakCategoryTotals, error) {
	result := leakCategoryTotals{totals: map[string][]models.Money{}, names: map[string]string{}}
	if len(months) == 0 {
		return result, nil
	}
	entries, err := moneyCheckSpendEntries(userID, months[0].start, months[len(months)-1].end)
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		if !leakEligibleEntry(entry) {
			continue
		}
		key := leakCategoryKey(entry.Category)
		for index, month := range months {
			if entry.Date < month.start || entry.Date > month.end {
				continue
			}
			if result.totals[key] == nil {
				result.totals[key] = make([]models.Money, len(months))
			}
			result.totals[key][index] += entry.Amount
			result.names[key] = strings.TrimSpace(entry.Category)
		}
	}
	return result, nil
}

// leakUsual is the median of the months that have data; zero months count.
func leakUsual(values []models.Money, hasData []bool) (models.Money, int) {
	picked := []float64{}
	for index, value := range values {
		if hasData[index] {
			picked = append(picked, value.Float64())
		}
	}
	if len(picked) == 0 {
		return 0, 0
	}
	return moneyFromRupees(medianFloat(picked)), len(picked)
}

func roundDownTo(amount, step models.Money) models.Money {
	if amount <= 0 {
		return 0
	}
	return amount / step * step
}

func roundNearestTo(amount, step models.Money) models.Money {
	if amount <= 0 {
		return 0
	}
	return (amount + step/2) / step * step
}

// leakSuggestion keeps a suggested pledge to a ₹50 step, at least ₹50, and
// below half the usual, so the budget it makes is never near zero.
func leakSuggestion(amount, usual models.Money) models.Money {
	if usual > 0 {
		if half := roundDownTo(usual/2, leakSuggestionRound); amount > half {
			amount = half
		}
	}
	if amount < leakSuggestionRound {
		amount = leakSuggestionRound
	}
	return amount
}

// ---------------------------------------------------------------------------
// The goal a leak is sized against

type leakGoal struct {
	goal        models.Goal
	monthNeeded models.Money
}

// loadLeakGoal is the pinned goal if it is active, with its amount for the
// scope's month; nil without one.
func loadLeakGoal(scope moneyCheckScope) (*leakGoal, error) {
	var goals []models.Goal
	if err := database.DB.Where("user_id = ? AND pinned AND status = ?", scope.userID, models.GoalStatusActive).
		Limit(1).Find(&goals).Error; err != nil {
		return nil, err
	}
	if len(goals) == 0 {
		return nil, nil
	}
	return leakGoalFor(scope, goals[0])
}

func leakGoalFor(scope moneyCheckScope, goal models.Goal) (*leakGoal, error) {
	// Progress as it stood in the scope's month: the month's amount is fixed
	// from what was saved by its 1st.
	views, err := goalViews(database.DB, scope.userID, []models.Goal{goal}, scope.end)
	if err != nil {
		return nil, err
	}
	return &leakGoal{goal: goal, monthNeeded: views[0].Progress.MonthNeeded}, nil
}

// loadLeftOverGoal is the goal a set-aside is offered for: the pinned goal if
// active, else the newest active one.
func loadLeftOverGoal(scope moneyCheckScope) (*models.Goal, error) {
	var goals []models.Goal
	if err := database.DB.Where("user_id = ? AND status = ?", scope.userID, models.GoalStatusActive).
		Order("pinned desc, created_at desc, id desc").Limit(1).Find(&goals).Error; err != nil {
		return nil, err
	}
	if len(goals) == 0 {
		return nil, nil
	}
	return &goals[0], nil
}

func (goal *leakGoal) share(amount models.Money) *MoneyCheckGoalShare {
	if goal == nil || goal.monthNeeded <= 0 || amount <= 0 {
		return nil
	}
	percent := int((int64(amount)*100 + int64(goal.monthNeeded)/2) / int64(goal.monthNeeded))
	if percent > leakGoalShareCap {
		percent = leakGoalShareCap
	}
	return &MoneyCheckGoalShare{GoalID: goal.goal.ID, GoalName: goal.goal.Name, Percent: percent}
}

// shareSentence: "That's 15% of November's Goa trip amount."
func shareSentence(share *MoneyCheckGoalShare, scope moneyCheckScope) string {
	if share == nil {
		return ""
	}
	return fmt.Sprintf(" That's %d%% of %s's %s amount.", share.Percent, scope.start.Format("January"), share.GoalName)
}

func pledgeAction(category string, usual, thisMonth, suggested models.Money, goal *leakGoal) map[string]any {
	action := map[string]any{
		"type":             "pledge",
		"category":         category,
		"usual":            rupeesFloat(usual),
		"this_month":       rupeesFloat(thisMonth),
		"suggested_amount": rupeesFloat(suggested),
		"goal_id":          nil,
		"goal_name":        nil,
	}
	if goal != nil {
		action["goal_id"] = goal.goal.ID
		action["goal_name"] = goal.goal.Name
	}
	return action
}

func capEntryIDs(ids []uint) []uint {
	if len(ids) > leakMaxEntryIDs {
		return ids[:leakMaxEntryIDs]
	}
	return ids
}

// ---------------------------------------------------------------------------
// L1: category creep

func checkMoneyCreep(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	prior := leakPriorMonths(scope)
	withData, hasData, err := leakMonthsWithData(scope.userID, prior)
	if err != nil || withData < leakHistoryMonths {
		return nil, err
	}
	months := append(prior, leakMonth{scope.startDay(), scope.endDay()})
	totals, err := loadLeakCategoryTotals(scope.userID, months)
	if err != nil {
		return nil, err
	}
	entries, err := moneyCheckSpendEntries(scope.userID, scope.startDay(), scope.endDay())
	if err != nil {
		return nil, err
	}
	largest := map[string]models.Money{}
	ids := map[string][]uint{}
	for _, entry := range entries {
		if !leakEligibleEntry(entry) {
			continue
		}
		key := leakCategoryKey(entry.Category)
		ids[key] = append(ids[key], entry.ID)
		if entry.Amount > largest[key] {
			largest[key] = entry.Amount
		}
	}
	goal, err := loadLeakGoal(scope)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(totals.totals))
	for key := range totals.totals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	findings := []MoneyCheckFinding{}
	for _, key := range keys {
		values := totals.totals[key]
		thisMonth := values[len(values)-1]
		history := values[:len(values)-1]
		// Spent in at least two of the three months: a category used once
		// before has no "usual" to creep above.
		seen := 0
		for _, value := range history {
			if value > 0 {
				seen++
			}
		}
		if seen < 2 {
			continue
		}
		usual, _ := leakUsual(history, hasData)
		excess := thisMonth - usual
		if usual <= 0 || excess < leakMinCreep || float64(thisMonth)*100 < float64(usual)*(100+leakCreepPct) {
			continue
		}
		// Creep is many spends, not one: without the month's biggest entry
		// the category must still be above its usual. A new phone is a
		// purchase, not a leak.
		if thisMonth-largest[key] <= usual {
			continue
		}
		name := totals.names[key]
		share := goal.share(excess)
		finding := MoneyCheckFinding{
			Key:      fmt.Sprintf("creep:%s:%s", truncateRunes(key, 100), scope.month),
			Kind:     moneyCheckKindCreep,
			Severity: "warning",
			Title:    fmt.Sprintf("%s up %s on your usual", name, rupeesForCopy(excess)),
			Body: fmt.Sprintf("%s in %s, against about %s a month before.%s", rupeesForCopy(thisMonth),
				scope.start.Format("January"), rupeesForCopy(usual), shareSentence(share, scope)),
			Why: fmt.Sprintf("%s came in at least %d%% and %s above the middle of your last %d months. Rent, bills, EMIs, health, education, investments, savings and transfers are never counted. %s",
				name, int(leakCreepPct), rupeesForCopy(leakMinCreep), leakHistoryMonths, moneyCheckBasedOn),
			Amount:    rupeesFloat(excess),
			EntryIDs:  capEntryIDs(ids[key]),
			Action:    pledgeAction(name, usual, thisMonth, leakSuggestion(roundDownTo(excess, leakSuggestionRound), usual), goal),
			GoalShare: share,
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

// ---------------------------------------------------------------------------
// L2: repeat small spends

func checkMoneyRepeats(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	entries, err := moneyCheckSpendEntries(scope.userID, scope.startDay(), scope.endDay())
	if err != nil {
		return nil, err
	}
	type group struct {
		entries    []models.Entry
		total      models.Money
		categories map[string]int
		names      map[string]string
	}
	groups := map[string]*group{}
	for _, entry := range entries {
		if !leakEligibleEntry(entry) || entry.Amount <= 0 || entry.Amount > leakRepeatMaxEach ||
			isEverydayNeedCategory(entry.Category) {
			continue
		}
		key := moneyCheckLabelKey(entry)
		if key == "" {
			continue
		}
		g := groups[key]
		if g == nil {
			g = &group{categories: map[string]int{}, names: map[string]string{}}
			groups[key] = g
		}
		g.entries = append(g.entries, entry)
		g.total += entry.Amount
		category := leakCategoryKey(entry.Category)
		g.categories[category]++
		g.names[category] = strings.TrimSpace(entry.Category)
	}

	keys := []string{}
	for key, g := range groups {
		if len(g.entries) >= leakRepeatMinCount && g.total >= leakRepeatMinTotal {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return []MoneyCheckFinding{}, nil
	}
	sort.Strings(keys)

	prior := leakPriorMonths(scope)
	_, hasData, err := leakMonthsWithData(scope.userID, prior)
	if err != nil {
		return nil, err
	}
	totals, err := loadLeakCategoryTotals(scope.userID, append(prior, leakMonth{scope.startDay(), scope.endDay()}))
	if err != nil {
		return nil, err
	}
	goal, err := loadLeakGoal(scope)
	if err != nil {
		return nil, err
	}

	findings := []MoneyCheckFinding{}
	for _, key := range keys {
		g := groups[key]
		// The pledge is on the category these spends are mostly filed under.
		category := ""
		for candidate, count := range g.categories {
			if category == "" || count > g.categories[category] || (count == g.categories[category] && candidate < category) {
				category = candidate
			}
		}
		values := totals.totals[category]
		var thisMonth, usual models.Money
		if values != nil {
			thisMonth = values[len(values)-1]
			if u, months := leakUsual(values[:len(values)-1], hasData); months > 0 {
				usual = u
			}
		}
		// A pledge needs a usual month to cut from; without any history the
		// finding only points it out (the server would refuse the pledge).
		action := map[string]any{"type": "review_entries"}
		ids := make([]uint, 0, len(g.entries))
		for _, entry := range g.entries {
			ids = append(ids, entry.ID)
		}
		label := moneyCheckLabel(g.entries[len(g.entries)-1])
		share := goal.share(g.total)
		if usual > 0 {
			suggested := leakSuggestion(roundNearestTo(g.total/2, leakSuggestionRound), usual)
			action = pledgeAction(g.names[category], usual, thisMonth, suggested, goal)
		}
		findings = append(findings, MoneyCheckFinding{
			Key:      fmt.Sprintf("repeat:%s:%s", truncateRunes(key, 100), scope.month),
			Kind:     moneyCheckKindRepeat,
			Severity: "info",
			Title:    fmt.Sprintf("%s: %d times, %s in %s", label, len(g.entries), rupeesForCopy(g.total), scope.start.Format("January")),
			Body: fmt.Sprintf("Small spends add up: %d of them, each %s or less.%s", len(g.entries),
				rupeesForCopy(leakRepeatMaxEach), shareSentence(share, scope)),
			Why: fmt.Sprintf("You logged %s at least %d times in the month, each %s or less. %s",
				label, leakRepeatMinCount, rupeesForCopy(leakRepeatMaxEach), moneyCheckBasedOn),
			Amount:    rupeesFloat(g.total),
			EntryIDs:  capEntryIDs(ids),
			Action:    action,
			GoalShare: share,
		})
	}
	return findings, nil
}

// ---------------------------------------------------------------------------
// P3: money a pledge freed

// leakGoalOpen: archived and achieved goals are offered nothing more.
func leakGoalOpen(goal models.Goal) bool {
	return goal.Status != models.GoalStatusArchived && goal.Status != models.GoalStatusAchieved
}

func checkMoneyFreed(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	var budgets []models.Budget
	if err := database.DB.
		Where("user_id = ? AND goal_id IS NOT NULL AND pledge_baseline IS NOT NULL AND active = ? AND period = ?",
			scope.userID, true, budgetPeriodMonthly).
		Order("id").Find(&budgets).Error; err != nil {
		return nil, err
	}
	findings := []MoneyCheckFinding{}
	if len(budgets) == 0 {
		return findings, nil
	}
	goalIDs := []uint{}
	for _, budget := range budgets {
		goalIDs = append(goalIDs, *budget.GoalID)
	}
	var goals []models.Goal
	if err := database.DB.Where("user_id = ? AND id IN ?", scope.userID, goalIDs).Find(&goals).Error; err != nil {
		return nil, err
	}
	goalByID := map[uint]models.Goal{}
	for _, goal := range goals {
		goalByID[goal.ID] = goal
	}
	for _, budget := range budgets {
		goal, ok := goalByID[*budget.GoalID]
		if !ok || !leakGoalOpen(goal) || strings.TrimSpace(budget.Category) == "" {
			continue
		}
		// Only months from the one the pledge was made in.
		pledged := budget.UpdatedAt
		if budget.PledgedAt != nil {
			pledged = *budget.PledgedAt
		}
		if pledged.In(scope.location).Format("2006-01") > scope.month {
			continue
		}
		spent, err := budgetPeriodSpend(database.DB, scope.userID, budget, scope.startDay(), scope.endDay())
		if err != nil {
			return nil, err
		}
		// Nothing logged in the category is not money freed: the user may
		// simply have stopped logging it.
		if spent <= 0 {
			continue
		}
		baseline := *budget.PledgeBaseline
		freed := baseline - spent
		if freed < leakMinFreed {
			continue
		}
		category := strings.TrimSpace(budget.Category)
		findings = append(findings, MoneyCheckFinding{
			Key:      fmt.Sprintf("freed:%d:%s", budget.ID, scope.month),
			Kind:     moneyCheckKindFreed,
			Severity: "info",
			Title:    fmt.Sprintf("%s freed up for %s", rupeesForCopy(freed), goal.Name),
			Body: fmt.Sprintf("%s came in at %s in %s, against your usual %s. Set the difference aside?",
				category, rupeesForCopy(spent), scope.start.Format("January"), rupeesForCopy(baseline)),
			Why: fmt.Sprintf("You pledged to spend less on %s for %s. This is your usual for it less what you logged in the month. %s",
				category, goal.Name, moneyCheckBasedOn),
			Amount:   rupeesFloat(freed),
			EntryIDs: []uint{},
			Action:   map[string]any{"type": "set_aside", "goal_id": goal.ID, "goal_name": goal.Name, "amount": rupeesFloat(freed)},
		})
	}
	return findings, nil
}

// ---------------------------------------------------------------------------
// L7: left over

func checkMoneyLeftOver(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	goal, err := loadLeftOverGoal(scope)
	if err != nil || goal == nil {
		return nil, err
	}
	var row struct {
		Earned   float64
		Spent    float64
		Invested float64
	}
	if err := database.DB.Model(&models.Entry{}).
		Select(`COALESCE(SUM(CASE WHEN `+earnedIncomeCondition+spendingRollupClause+` THEN amount ELSE 0 END), 0) AS earned,
			COALESCE(SUM(CASE WHEN LOWER(type) = 'expense'`+spendingRollupClause+` THEN amount ELSE 0 END), 0) AS spent,
			COALESCE(SUM(CASE WHEN LOWER(type) = 'expense' AND `+investmentEntryCondition+notForFriendClause+` THEN amount ELSE 0 END), 0) AS invested`).
		Where("user_id = ? AND date >= ? AND date <= ?", scope.userID, scope.startDay(), scope.endDay()).
		Scan(&row).Error; err != nil {
		return nil, err
	}
	if row.Earned <= 0 {
		return []MoneyCheckFinding{}, nil
	}
	setAside, err := loadSetAsideTotal(database.DB, scope.userID, scope.startDay(), scope.endDay())
	if err != nil {
		return nil, err
	}
	earned, spent, invested, aside := moneyFromRupees(row.Earned), moneyFromRupees(row.Spent),
		moneyFromRupees(row.Invested), moneyFromRupees(setAside)
	// Money already offered as freed by a pledge is part of this; offering it
	// twice would let the same rupees be set aside twice.
	freedFindings, err := checkMoneyFreed(scope)
	if err != nil {
		return nil, err
	}
	var freed models.Money
	for _, finding := range freedFindings {
		freed += moneyFromRupees(finding.Amount)
	}
	left := roundDownTo(earned-spent-invested-aside-freed, 100)
	if left < leakMinLeftOver {
		return []MoneyCheckFinding{}, nil
	}
	parts := []string{fmt.Sprintf("%s earned", rupeesForCopy(earned)), fmt.Sprintf("%s spent", rupeesForCopy(spent))}
	if aside > 0 {
		parts = append(parts, fmt.Sprintf("%s set aside", rupeesForCopy(aside)))
	}
	if invested > 0 {
		parts = append(parts, fmt.Sprintf("%s invested", rupeesForCopy(invested)))
	}
	return []MoneyCheckFinding{{
		Key:      "leftover:" + scope.month,
		Kind:     moneyCheckKindLeftOver,
		Severity: "info",
		Title:    fmt.Sprintf("%s left over in %s", rupeesForCopy(left), scope.start.Format("January")),
		Body:     fmt.Sprintf("You logged %s. Set some of it aside for %s?", joinCopyList(parts), goal.Name),
		Why:      "Income you earned, less what you spent, set aside and invested in the month. Finnri can't see your bank balance. " + moneyCheckBasedOn,
		Amount:   rupeesFloat(left),
		EntryIDs: []uint{},
		Action:   map[string]any{"type": "set_aside", "goal_id": goal.ID, "goal_name": goal.Name, "amount": rupeesFloat(left)},
	}}, nil
}

// joinCopyList: "a, b and c".
func joinCopyList(parts []string) string {
	if len(parts) <= 1 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// ---------------------------------------------------------------------------
// The goal screen's "Where your goal money went"

var leakChecks = []func(moneyCheckScope) ([]MoneyCheckFinding, error){
	checkMoneyCreep, checkMoneyRepeats, checkMoneyFreed, checkMoneyLeftOver,
}

// findingConcernsGoal: its action names the goal, or it carries its share.
func findingConcernsGoal(finding MoneyCheckFinding, goalID uint) bool {
	if finding.GoalShare != nil && finding.GoalShare.GoalID == goalID {
		return true
	}
	switch id := finding.Action["goal_id"].(type) {
	case uint:
		return id == goalID
	case float64:
		return uint(id) == goalID
	}
	return false
}

// buildGoalLeaks is the last closed month's leaks for one goal, biggest first,
// at most five, leaving out any the user already decided.
func buildGoalLeaks(userID, goalID uint, now time.Time) ([]MoneyCheckFinding, error) {
	location := indiaLocation()
	now = now.In(location)
	scope, err := newMoneyCheckScope(userID, mostRecentClosedMonth(now), location, now)
	if err != nil {
		return nil, err
	}
	var decisions []models.MoneyCheckDecision
	if err := database.DB.Where("user_id = ?", userID).Find(&decisions).Error; err != nil {
		return nil, err
	}
	today := scope.today().Format(apiDateLayout)
	decided := map[string]bool{}
	for _, decision := range decisions {
		if moneyCheckDecisionActive(decision, today) {
			decided[decision.FindingKey] = true
		}
	}
	leaks := []MoneyCheckFinding{}
	for _, check := range leakChecks {
		findings, err := check(scope)
		if err != nil {
			return nil, err
		}
		for _, finding := range findings {
			if !decided[finding.Key] && findingConcernsGoal(finding, goalID) {
				leaks = append(leaks, finding)
			}
		}
	}
	sortMoneyCheckFindings(leaks)
	if len(leaks) > moneyCheckMaxFindings {
		leaks = leaks[:moneyCheckMaxFindings]
	}
	return leaks, nil
}
