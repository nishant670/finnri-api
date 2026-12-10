package http

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"finnri/internal/models"
)

/*
"Can I afford it?" (B6), part 1: the baseline. Which of the last three
complete months describe the user's usual month, what they earn, and what
each month looked like. Pure functions over entries already loaded, so every
rule is table-tested without a database. Spec:
finnri/docs/afford-check/PLAN_2026-11-27.md §3.
*/

const (
	affordWindowMonths = 3

	affordThinCountPct     = 0.40 // entries < 40% of the window's median count
	affordThinSpendPct     = 0.50 // or spend < 50% of the window's median spend
	affordOneOffEntryShare = 0.25 // a single entry this big is "one-off sized"
	affordOneOffMonthShare = 0.50 // ... and those make up over half the month

	affordReasonThin     = "thin"
	affordReasonOneOff   = "one_off"
	affordReasonExcluded = "excluded"

	affordConfidenceNormal = "normal"
	affordConfidenceEarly  = "early"

	affordIncomeRecurring = "recurring"
	affordIncomeLogged    = "logged"
	affordIncomeOverride  = "override"
	affordIncomeNone      = "none"

	affordRentKey = "\x00rent" // never a real category key
)

// affordMonth is a calendar month as one number (year*12 + month-1), so
// "three months later" is +3.
type affordMonth int

func affordMonthOf(year int, month int) affordMonth { return affordMonth(year*12 + month - 1) }

func parseAffordMonth(value string) (affordMonth, bool) {
	value = strings.TrimSpace(value)
	if len(value) != 7 || value[4] != '-' {
		return 0, false
	}
	year, month := 0, 0
	for _, r := range value[:4] {
		if r < '0' || r > '9' {
			return 0, false
		}
		year = year*10 + int(r-'0')
	}
	for _, r := range value[5:] {
		if r < '0' || r > '9' {
			return 0, false
		}
		month = month*10 + int(r-'0')
	}
	if year < 2000 || month < 1 || month > 12 {
		return 0, false
	}
	return affordMonthOf(year, month), true
}

func (m affordMonth) String() string {
	year, month := int(m)/12, int(m)%12+1
	return string([]byte{
		byte('0' + year/1000%10), byte('0' + year/100%10), byte('0' + year/10%10), byte('0' + year%10),
		'-', byte('0' + month/10), byte('0' + month%10),
	})
}

// firstDay and lastDay are the month's API dates.
func (m affordMonth) firstDay() string { return m.String() + "-01" }
func (m affordMonth) lastDay() string {
	year, month := int(m)/12, int(m)%12+1
	days := [12]int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[month-1]
	if month == 2 && (year%4 == 0 && (year%100 != 0 || year%400 == 0)) {
		days = 29
	}
	return m.String() + "-" + string([]byte{byte('0' + days/10), byte('0' + days%10)})
}

// affordMonthFacts is one month of what the user logged, sorted into the
// buckets the check needs. Amounts are rupees in paise (models.Money).
type affordMonthFacts struct {
	Month   affordMonth
	Entries int          // every entry, any type
	Logged  int          // entries not written by a recurring item
	Spend   models.Money // expenses under the spending rollup
	// OneOffSpend is the part of Spend that looks one-off: money lent or to
	// be reimbursed, Split-tagged everyday spends, and single everyday
	// entries of at least 25% of the month. Never a recurring payment.
	OneOffSpend   models.Money
	Earned        models.Money // earned income, without the meal card
	MealCard      models.Money // meal / benefit card loads
	Investing     models.Money // one-off investing (not a recurring SIP's rows)
	SetAside      models.Money // net money set aside for goals
	PaidForOthers models.Money // friends' shares of bills the user paid
	LoggedEMI     models.Money // EMIs the user logged, not from a card plan
	// Everyday is discretionary spending per category key; Fixed is
	// essentials (rent, bills, health, family) per key. Names keep the
	// latest casing seen.
	Everyday map[string]models.Money
	Fixed    map[string]models.Money
	Names    map[string]string
}

// affordAccountHints is what the facts need to know about accounts.
type affordAccountHints struct {
	mealCards map[uint]bool // wallets that are meal / benefit cards
	wallets   map[uint]bool
}

var affordMealCardWords = []string{"pluxee", "sodexo", "zeta", "meal", "ticket restaurant", "food card", "benefit"}

// isAffordMealCardAccount: a wallet named like a meal or benefit card.
func isAffordMealCardAccount(account models.Account) bool {
	if normalizeAccountType(account.Type) != "wallet" {
		return false
	}
	text := strings.ToLower(strings.Join([]string{account.Name, account.Provider, account.WalletNickname, account.ProviderID}, " "))
	for _, word := range affordMealCardWords {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func newAffordAccountHints(accounts []models.Account) affordAccountHints {
	hints := affordAccountHints{mealCards: map[uint]bool{}, wallets: map[uint]bool{}}
	for _, account := range accounts {
		if normalizeAccountType(account.Type) == "wallet" {
			hints.wallets[account.ID] = true
		}
		if isAffordMealCardAccount(account) {
			hints.mealCards[account.ID] = true
		}
	}
	return hints
}

func entryHasTag(entry models.Entry, tags ...string) bool {
	for _, tag := range tags {
		if strings.EqualFold(strings.TrimSpace(entry.Tag), tag) {
			return true
		}
		for _, other := range entry.Tags {
			if strings.EqualFold(strings.TrimSpace(other), tag) {
				return true
			}
		}
	}
	return false
}

// isInvestmentEntry is the Go twin of investmentEntryCondition.
func isInvestmentEntry(entry models.Entry) bool {
	return entry.PurposeType == "investment" || entry.Tag == "Investment"
}

// isSpendingRollupEntry is the Go twin of spendingRollupClause.
func isSpendingRollupEntry(entry models.Entry) bool {
	return entry.PurposeType != cardPaymentPurposeType && !isFriendEMIEntry(entry) &&
		!isInvestmentEntry(entry) && !isSavingsPurpose(entry.PurposeType)
}

// isAffordRentLike: rent paid to a landlord, whatever category it was filed
// under. Whole words, so "parent" and "rental car" do not count.
func isAffordRentLike(entry models.Entry) bool {
	for _, text := range []string{entry.Title, entry.Merchant} {
		for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
			if word == "rent" || word == "landlord" || word == "landlady" {
				return true
			}
		}
	}
	return false
}

// isAffordMealCardIncome: a meal card load is not salary. It lands in a
// meal wallet, or is filed as Salary on any wallet.
func isAffordMealCardIncome(entry models.Entry, hints affordAccountHints) bool {
	if !strings.EqualFold(entry.Type, "income") || entry.AccountID == nil {
		return false
	}
	return hints.mealCards[*entry.AccountID] ||
		(hints.wallets[*entry.AccountID] && strings.EqualFold(strings.TrimSpace(entry.Category), "salary"))
}

// isAffordEarnedIncome: income the user earned. Not refunds or statement
// credits (isEarnedIncome), dividends, reimbursements, a friend paying back,
// a goal take-out, an investment redemption or a meal card.
func isAffordEarnedIncome(entry models.Entry, hints affordAccountHints) bool {
	if !isEarnedIncome(entry) || !isSpendingRollupEntry(entry) || isAffordMealCardIncome(entry, hints) {
		return false
	}
	category := strings.ToLower(strings.TrimSpace(entry.Category))
	if strings.Contains(category, "dividend") || strings.Contains(category, "reimburse") {
		return false
	}
	return !entryHasTag(entry, "Split", "Lending", "Refundable")
}

// affordEverydayKey files an entry under a category key; empty and unknown
// categories read as Misc.
func affordEverydayKey(category string) (string, string) {
	name := strings.TrimSpace(category)
	if name == "" || strings.EqualFold(name, "uncategorized") {
		name = defaultCategory
	}
	return leakCategoryKey(name), name
}

// affordRecurringItem is an active recurring item as the month sorter sees
// it: a row the user logged by hand that looks like one of these payments is
// that payment, already counted from the schedule.
type affordRecurringItem struct {
	Kind     string
	Name     string
	Merchant string
	Category string
	Amount   models.Money // one payment
	Monthly  models.Money // monthly equivalent
}

// affordFactsContext is what the month sorter needs besides the entries.
type affordFactsContext struct {
	hints affordAccountHints
	// othersShare is, per entry id, what friends owe back on a split bill
	// the entry paid for.
	othersShare map[uint]models.Money
	// cardInstalments are the entries card EMI instalments wrote: counted
	// from the plans, never as logged spending.
	cardInstalments map[uint]bool
	recurring       []affordRecurringItem
}

// How far a logged payment may be from the plan's amount and still be that
// payment. Income needs no name (a salary arrives as "Salary credited" or
// "Nov pay", take-home a little off); bills and loans vary (electricity),
// so their band is loose but their name must match.
const (
	affordIncomeBand   = 0.25
	affordVaryingBand  = 0.40 // bills and loans
	affordStandardBand = 0.10 // subscriptions and investments
)

func affordMatchBand(kind string) float64 {
	switch kind {
	case recurringKindIncome:
		return affordIncomeBand
	case recurringKindBill, recurringKindLoan:
		return affordVaryingBand
	default:
		return affordStandardBand
	}
}

// Words that say nothing about what a payment is ("House rent" is the rent,
// "Index fund SIP" is the SIP).
var affordFillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "for": true, "my": true, "to": true, "of": true, "and": true,
	"house": true, "home": true, "monthly": true, "month": true, "payment": true, "paid": true, "pay": true,
	"bill": true, "bills": true, "auto": true, "debit": true, "autopay": true, "credited": true,
	"index": true, "fund": true, "mutual": true, "mf": true, "plan": true,
}

// affordNameWords are a label's meaningful words.
func affordNameWords(value string) map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if !affordFillerWords[word] {
			words[word] = true
		}
	}
	return words
}

// affordNamesMatch: a logged label names a recurring item when it adds no
// word of its own ("Gym shoes" is not the "Gym", "Phone EMI" is not the
// "EMI") and covers most of the item's words ("Swiggy" is not "Swiggy
// One"; "SIP" is "Index fund SIP").
func affordNamesMatch(logged, item string) bool {
	entryWords, itemWords := affordNameWords(logged), affordNameWords(item)
	if len(entryWords) == 0 || len(itemWords) == 0 {
		return false
	}
	for word := range entryWords {
		if !itemWords[word] {
			return false
		}
	}
	return 2*len(entryWords) > len(itemWords)
}

func affordAmountWithin(amount, plan models.Money, band float64) bool {
	if plan <= 0 {
		return false
	}
	diff := float64(amount - plan)
	if diff < 0 {
		diff = -diff
	}
	return diff <= band*float64(plan)
}

// affordRecurringKindFits: an income row can only be an income item, an
// investment row an investment item, and a spend row any other kind.
func affordRecurringKindFits(entry models.Entry, kind string) bool {
	switch {
	case strings.EqualFold(entry.Type, "income"):
		return kind == recurringKindIncome && isEarnedIncome(entry)
	case isInvestmentEntry(entry):
		return kind == recurringKindInvestment
	default:
		return kind != recurringKindIncome && kind != recurringKindInvestment
	}
}

// affordMatcher hands out each recurring item's month once: logged rows
// that match it are absorbed up to its month (the larger of one payment and
// the monthly equivalent, so a yearly bill's payment still fits), plus its
// band.
type affordMatcher struct {
	items    []affordRecurringItem
	absorbed []models.Money
}

func newAffordMatcher(items []affordRecurringItem) *affordMatcher {
	return &affordMatcher{items: items, absorbed: make([]models.Money, len(items))}
}

func (m *affordMatcher) take(entry models.Entry) bool {
	if entry.Source == models.EntrySourceRecurring {
		return false
	}
	for index, item := range m.items {
		band := affordMatchBand(item.Kind)
		if !affordRecurringKindFits(entry, item.Kind) || !affordAmountWithin(entry.Amount, item.Amount, band) {
			continue
		}
		// Income goes by amount alone; anything else by its title (a
		// merchant alone is not enough: a ₹300 Swiggy order is not
		// "Swiggy One").
		if item.Kind != recurringKindIncome && !affordNamesMatch(entry.Title, item.Name) {
			continue
		}
		capacity := item.Monthly
		if item.Amount > capacity {
			capacity = item.Amount
		}
		if m.absorbed[index]+entry.Amount > models.Money(float64(capacity)*(1+band)) {
			continue
		}
		m.absorbed[index] += entry.Amount
		return true
	}
	return false
}

// summariseAffordMonth sorts one month's entries.
func summariseAffordMonth(month affordMonth, entries []models.Entry, ctx affordFactsContext) affordMonthFacts {
	facts := affordMonthFacts{
		Month: month, Everyday: map[string]models.Money{}, Fixed: map[string]models.Money{}, Names: map[string]string{},
	}
	first, last := month.firstDay(), month.lastDay()
	inMonth := make([]models.Entry, 0, len(entries))
	for _, entry := range entries {
		day := models.CalendarDay(entry.Date)
		if day >= first && day <= last {
			inMonth = append(inMonth, entry)
		}
	}
	facts.Entries = len(inMonth)
	for _, entry := range inMonth {
		if entry.Source != models.EntrySourceRecurring {
			facts.Logged++
		}
	}
	hints := ctx.hints

	isExpense := func(entry models.Entry) bool { return strings.EqualFold(entry.Type, "expense") }
	// What recurring items and card EMI plans already count: their own rows,
	// card instalments, and rows the user logged by hand for a recurring
	// payment (a rent bill or an SIP logged by voice).
	matcher := newAffordMatcher(ctx.recurring)
	scheduled := map[uint]bool{}
	for _, entry := range inMonth {
		if entry.Source == models.EntrySourceRecurring || ctx.cardInstalments[entry.ID] || matcher.take(entry) {
			scheduled[entry.ID] = true
		}
	}

	var setAside models.Money
	for _, entry := range inMonth {
		switch {
		case isSavingsPurpose(entry.PurposeType):
			if isExpense(entry) {
				setAside += entry.Amount
			} else if strings.EqualFold(entry.Type, "income") {
				setAside -= entry.Amount
			}
		case isExpense(entry) && isInvestmentEntry(entry) && !isFriendEMIEntry(entry):
			if !scheduled[entry.ID] {
				facts.Investing += entry.Amount
			}
		case isAffordMealCardIncome(entry, hints):
			facts.MealCard += entry.Amount
		case isAffordEarnedIncome(entry, hints):
			if !scheduled[entry.ID] {
				facts.Earned += entry.Amount
			}
		case isExpense(entry) && isSpendingRollupEntry(entry):
			facts.Spend += entry.Amount
		}
	}
	if setAside > 0 {
		facts.SetAside = setAside
	}

	for _, entry := range inMonth {
		if !isExpense(entry) || !isSpendingRollupEntry(entry) {
			continue
		}
		split := entryHasTag(entry, "Split")
		// Money lent or to be reimbursed comes back: it informs the one-off
		// rule, but it is neither everyday spending nor a fixed cost.
		comesBack := entryHasTag(entry, "Lending", "Refundable") || entry.RefundableAmount != nil
		if scheduled[entry.ID] {
			continue // a recurring payment is never one-off, Split-tagged or not
		}
		if comesBack {
			facts.OneOffSpend += entry.Amount
			continue
		}
		amount := entry.Amount
		if share := ctx.othersShare[entry.ID]; share > 0 {
			if share > amount {
				share = amount
			}
			amount -= share
			facts.PaidForOthers += share
		}
		// An EMI the user logged themselves (a home loan with no recurring
		// item): a commitment, counted as an EMI.
		if strings.EqualFold(strings.TrimSpace(entry.Tag), emiInstallmentTag) {
			facts.LoggedEMI += amount
			continue
		}
		var key, name string
		everyday := false
		if isAffordRentLike(entry) {
			key, name = affordRentKey, "Rent"
		} else {
			key, name = affordEverydayKey(entry.Category)
			everyday = isDiscretionaryCategory(name)
		}
		if everyday {
			facts.Everyday[key] += amount
		} else {
			facts.Fixed[key] += amount
		}
		facts.Names[key] = name

		// A big single spend in the everyday pool (a laptop, a deposit, the
		// furniture) is one-off sized; rent and bills are not, or every
		// salaried month would look one-off.
		big := everyday && facts.Spend > 0 &&
			float64(entry.Amount) >= affordOneOffEntryShare*float64(facts.Spend)
		// A Split-tagged rent or bill is shared, not one-off.
		if (split && everyday) || big {
			facts.OneOffSpend += entry.Amount
		}
	}
	return facts
}

// ---------------------------------------------------------------------------
// Which months are used

type affordMonthUse struct {
	Month  string `json:"month"`
	Used   bool   `json:"used"`
	Reason string `json:"reason,omitempty"`
}

type affordLeftOut struct {
	Month  string `json:"month"`
	Reason string `json:"reason"`
}

type affordBaselineChoice struct {
	Used       []affordMonthFacts
	Available  []affordMonthUse
	LeftOut    []affordLeftOut
	Confidence string
}

func medianInts(values []int) float64 {
	floats := make([]float64, len(values))
	for index, value := range values {
		floats[index] = float64(value)
	}
	if len(floats) == 0 {
		return 0
	}
	return medianFloat(floats)
}

func medianMoney(values []models.Money) models.Money {
	if len(values) == 0 {
		return 0
	}
	floats := make([]float64, len(values))
	for index, value := range values {
		floats[index] = float64(value)
	}
	return models.Money(math.Round(medianFloat(floats)))
}

// affordAutoReason is why a month would be left out by default: thin
// (lightly logged; autopay rows are not logging) or one_off (a move-in month); "" when it is usable.
func affordAutoReason(facts affordMonthFacts, medianCount float64, medianSpend models.Money) string {
	if facts.Logged == 0 || float64(facts.Logged) < affordThinCountPct*medianCount ||
		float64(facts.Spend) < affordThinSpendPct*float64(medianSpend) {
		return affordReasonThin
	}
	if facts.Spend > 0 && float64(facts.OneOffSpend) > affordOneOffMonthShare*float64(facts.Spend) {
		return affordReasonOneOff
	}
	return ""
}

// chooseAffordBaseline picks the usable months from the window (oldest
// first). The user's include / exclude toggles win over the rules. When the
// rules leave nothing and the user overrode nothing, the latest month with
// anything the user logged themselves is used (a month of autopay rows
// alone says nothing about everyday spending); with none, nothing is used and
// the check is an early estimate.
func chooseAffordBaseline(window []affordMonthFacts, include, exclude map[affordMonth]bool) affordBaselineChoice {
	counts := make([]int, len(window))
	spends := make([]models.Money, len(window))
	for index, facts := range window {
		counts[index], spends[index] = facts.Logged, facts.Spend
	}
	medianCount, medianSpend := medianInts(counts), medianMoney(spends)

	choice := affordBaselineChoice{Available: []affordMonthUse{}, LeftOut: []affordLeftOut{}, Used: []affordMonthFacts{}}
	used := make([]bool, len(window))
	reasons := make([]string, len(window))
	overridden := false
	for index, facts := range window {
		reasons[index] = affordAutoReason(facts, medianCount, medianSpend)
		used[index] = reasons[index] == ""
		switch {
		case exclude[facts.Month]:
			used[index], overridden = false, true
			if reasons[index] == "" {
				reasons[index] = affordReasonExcluded
			}
		case include[facts.Month]:
			used[index], overridden = true, true
		}
	}
	anyUsed := false
	for _, isUsed := range used {
		anyUsed = anyUsed || isUsed
	}
	if !anyUsed && !overridden {
		for index := len(window) - 1; index >= 0; index-- {
			if window[index].Logged > 0 {
				used[index] = true
				break
			}
		}
	}
	for index, facts := range window {
		choice.Available = append(choice.Available, affordMonthUse{Month: facts.Month.String(), Used: used[index], Reason: reasons[index]})
		if used[index] {
			choice.Used = append(choice.Used, facts)
		} else {
			choice.LeftOut = append(choice.LeftOut, affordLeftOut{Month: facts.Month.String(), Reason: reasons[index]})
		}
	}
	choice.Confidence = affordConfidenceNormal
	if len(choice.Used) < 2 {
		choice.Confidence = affordConfidenceEarly
	}
	return choice
}

// ---------------------------------------------------------------------------
// Income

// detectAffordIncome: the user's figure wins. Otherwise active recurring
// income plus the median earned income the user logged by hand (a month
// with none counts as zero); logged rows that are a recurring item's
// payment were already left out of Earned. Nothing at all is "none", and
// the app asks.
func detectAffordIncome(override *models.Money, recurringIncome models.Money, used []affordMonthFacts) (models.Money, string) {
	if override != nil && *override > 0 {
		return *override, affordIncomeOverride
	}
	earned := make([]models.Money, len(used))
	for index, facts := range used {
		earned[index] = facts.Earned
	}
	logged := medianMoney(earned)
	switch {
	case recurringIncome > 0:
		return recurringIncome + logged, affordIncomeRecurring
	case logged > 0:
		return logged, affordIncomeLogged
	}
	return 0, affordIncomeNone
}

// affordMedianOf is the median of one figure over the used months.
func affordMedianOf(used []affordMonthFacts, pick func(affordMonthFacts) models.Money) models.Money {
	values := make([]models.Money, len(used))
	for index, facts := range used {
		values[index] = pick(facts)
	}
	return medianMoney(values)
}

// isAffordFoodKey: the category a meal card pays for.
func isAffordFoodKey(key string) bool { return strings.Contains(key, "food") }

// affordCategoryMonths is one category's spend in each used month, with the
// meal card taken off food month by month.
type affordCategoryMonths struct {
	Key    string
	Name   string
	Values []models.Money // index i is used[i]
}

func affordCategories(used []affordMonthFacts, pick func(affordMonthFacts) map[string]models.Money, mealOffset bool) []affordCategoryMonths {
	byKey := map[string]*affordCategoryMonths{}
	for index, facts := range used {
		for key, amount := range pick(facts) {
			row := byKey[key]
			if row == nil {
				row = &affordCategoryMonths{Key: key, Values: make([]models.Money, len(used))}
				byKey[key] = row
			}
			row.Values[index] += amount
			row.Name = facts.Names[key]
		}
	}
	if mealOffset {
		// The meal card pays for food; it never pays for two food categories.
		for index, facts := range used {
			left := facts.MealCard
			keys := make([]string, 0, len(byKey))
			for key := range byKey {
				if isAffordFoodKey(key) {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			for _, key := range keys {
				if left <= 0 {
					break
				}
				covered := byKey[key].Values[index]
				if covered > left {
					covered = left
				}
				byKey[key].Values[index] -= covered
				left -= covered
			}
		}
	}
	rows := make([]affordCategoryMonths, 0, len(byKey))
	for _, row := range byKey {
		rows = append(rows, *row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	return rows
}
