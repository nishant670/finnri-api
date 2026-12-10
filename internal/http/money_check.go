package http

import (
	"encoding/json"
	"fmt"
	"gorm.io/gorm"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
The money check (B4a): a monthly "Anything I'm missing?" over what the user
logged. Plain rules over the user's own rows, so it is free and never calls a
model. Every finding is about what was logged, never about the bank, and its
why line says so.

One small function per check returns findings; the builder drops what the
user already decided, ranks by rupees at stake and keeps at most five (and
at most two "bill not logged"). Spec: finnri/docs/MONEY_CHECK_PLAN_2026-11-13.md.
*/

const (
	moneyCheckKindDuplicate = "possible_duplicate"
	moneyCheckKindFees      = "fees"
	moneyCheckKindPriceRise = "price_rise"
	moneyCheckKindMissing   = "missing_bill"
	moneyCheckKindRefund    = "refund_waiting"
	moneyCheckKindOwed      = "friends_owe"

	moneyCheckMaxFindings = 5
	moneyCheckMaxMissing  = 2

	// Minimum amounts, so the list is never ₹20 noise.
	moneyCheckMinDuplicate   = models.Money(100 * 100) // C1, from the plan
	moneyCheckMinFees        = models.Money(50 * 100)  // C2, the month's total
	moneyCheckMinPlanRise    = models.Money(10 * 100)  // C3a, from the plan (and 5%)
	moneyCheckMinPatternRise = models.Money(20 * 100)  // C3b
	moneyCheckMinMissingBill = models.Money(100 * 100) // C4, the usual amount
	moneyCheckMinRefund      = models.Money(50 * 100)  // C5
	moneyCheckMinOwed        = models.Money(200 * 100) // C6, from the plan

	moneyCheckPlanRisePct     = 5.0  // C3a
	moneyCheckPatternRisePct  = 10.0 // C3b
	moneyCheckBillsRisePct    = 20.0 // C3b, Bills category: usage varies
	moneyCheckMissingGrace    = 5    // C4: days past the expected date
	moneyCheckMissingHistory  = 3    // C4: past occurrences needed
	moneyCheckRefundGraceDays = 3    // C5
	moneyCheckOwedDays        = 30   // C6
	moneyCheckPatternMonths   = 6    // how far back C3b and C4 look

	moneyCheckBasedOn = "Based on what you logged."
)

// moneyCheckChecked is what the empty state says was looked at.
var moneyCheckChecked = []string{"duplicates", "fees", "price_rises", "missing_bills", "refunds", "owed", "leaks"}

type MoneyCheckFinding struct {
	Key      string         `json:"key"`
	Kind     string         `json:"kind"`
	Severity string         `json:"severity"`
	Title    string         `json:"title"`
	Body     string         `json:"body"`
	Why      string         `json:"why"`
	Amount   float64        `json:"amount"`
	EntryIDs []uint         `json:"entry_ids"`
	Action   map[string]any `json:"action"`
	// Leaks (creep, repeat) as a share of the pinned goal's month; see
	// money_check_leaks.go.
	GoalShare *MoneyCheckGoalShare `json:"goal_share,omitempty"`
	// Only on findings in `done`.
	Decision string `json:"decision,omitempty"`
}

type MoneyCheckResponse struct {
	Month    string              `json:"month"`
	Label    string              `json:"label"`
	Findings []MoneyCheckFinding `json:"findings"`
	Done     []MoneyCheckFinding `json:"done"`
	FeesYTD  float64             `json:"fees_ytd"`
	Checked  []string            `json:"checked"`
}

// moneyCheckScope is one closed month for one user.
type moneyCheckScope struct {
	userID   uint
	month    string
	start    time.Time // first day, midnight in the user's zone
	end      time.Time // last day, midnight
	now      time.Time
	location *time.Location
	// countOnly skips what only the screen shows (fees this year), for the
	// monthly review job, which needs just the number of open findings.
	countOnly bool
}

func (scope moneyCheckScope) startDay() string { return scope.start.Format(apiDateLayout) }
func (scope moneyCheckScope) endDay() string   { return scope.end.Format(apiDateLayout) }
func (scope moneyCheckScope) today() time.Time { return truncateDate(scope.now.In(scope.location)) }

func newMoneyCheckScope(userID uint, month string, location *time.Location, now time.Time) (moneyCheckScope, error) {
	dateRange, err := monthlyReviewRange(month, location)
	if err != nil {
		return moneyCheckScope{}, err
	}
	return moneyCheckScope{
		userID: userID, month: dateRange.Start.Format("2006-01"),
		start: dateRange.Start, end: dateRange.End, now: now, location: location,
	}, nil
}

func rupeesFloat(amount models.Money) float64 { return amount.Float64() }

func moneyFromRupees(value float64) models.Money { return models.Money(math.Round(value * 100)) }

// keyRupees writes an amount for a finding key: "649", or "649.5" with paise.
func keyRupees(amount models.Money) string {
	return strconv.FormatFloat(amount.Float64(), 'f', -1, 64)
}

// roundedRupees is an amount rounded to ₹1, for "the same amount".
func roundedRupees(amount models.Money) int64 {
	return int64(math.Round(amount.Float64()))
}

func moneyCheckLabel(entry models.Entry) string {
	if label := recurringLabel(entry); label != "" {
		return label
	}
	return "An expense"
}

// ---------------------------------------------------------------------------
// The builder

// buildMoneyCheck runs every check for the month and sorts the results into
// open findings and done ones, by the user's decisions.
func buildMoneyCheck(scope moneyCheckScope) (MoneyCheckResponse, error) {
	response := MoneyCheckResponse{
		Month:    scope.month,
		Label:    monthlyReviewLabel(scope.start),
		Findings: []MoneyCheckFinding{},
		Done:     []MoneyCheckFinding{},
		Checked:  moneyCheckChecked,
	}

	all, err := runMoneyChecks(scope)
	if err != nil {
		return MoneyCheckResponse{}, err
	}

	if !scope.countOnly {
		yearStart := time.Date(scope.start.Year(), time.January, 1, 0, 0, 0, 0, scope.location)
		feesYTD, _, _, err := loadMoneyCheckFees(scope, yearStart, scope.end)
		if err != nil {
			return MoneyCheckResponse{}, err
		}
		response.FeesYTD = rupeesFloat(feesYTD)
	}

	var decisions []models.MoneyCheckDecision
	if err := database.DB.Where("user_id = ?", scope.userID).Find(&decisions).Error; err != nil {
		return MoneyCheckResponse{}, err
	}
	decisionByKey := map[string]models.MoneyCheckDecision{}
	for _, decision := range decisions {
		decisionByKey[decision.FindingKey] = decision
	}
	today := scope.today().Format(apiDateLayout)

	open := []MoneyCheckFinding{}
	seen := map[string]bool{}
	for _, finding := range all {
		seen[finding.Key] = true
		decision, ok := decisionByKey[finding.Key]
		if !ok || !moneyCheckDecisionActive(decision, today) {
			open = append(open, finding)
			continue
		}
		finding.Decision = decision.Decision
		response.Done = append(response.Done, finding)
	}
	// A fix usually makes its finding go away (the duplicate is deleted), so
	// the snapshot taken when it was decided keeps it in "Done this month".
	for _, decision := range decisions {
		if seen[decision.FindingKey] || decision.Month != scope.month || decision.Finding == nil ||
			!moneyCheckDecisionActive(decision, today) {
			continue
		}
		var finding MoneyCheckFinding
		if err := json.Unmarshal([]byte(*decision.Finding), &finding); err != nil || finding.Key == "" {
			continue
		}
		finding.Decision = decision.Decision
		response.Done = append(response.Done, finding)
	}

	response.Findings = rankMoneyCheckFindings(open)
	sortMoneyCheckFindings(response.Done)
	return response, nil
}

// moneyCheckDecisionActive: fixed and dismissed are for good; a snooze holds
// through its last day and the finding comes back the day after.
func moneyCheckDecisionActive(decision models.MoneyCheckDecision, today string) bool {
	if decision.Decision != models.MoneyCheckDecisionSnoozed {
		return true
	}
	return decision.SnoozeUntil != nil && models.CalendarDay(*decision.SnoozeUntil) >= today
}

func sortMoneyCheckFindings(findings []MoneyCheckFinding) {
	sort.SliceStable(findings, func(i, j int) bool {
		// "Left over" is a prompt, not a problem: it would top every list
		// once a salary is logged, so it goes after the real findings.
		if (findings[i].Kind == moneyCheckKindLeftOver) != (findings[j].Kind == moneyCheckKindLeftOver) {
			return findings[j].Kind == moneyCheckKindLeftOver
		}
		if findings[i].Amount != findings[j].Amount {
			return findings[i].Amount > findings[j].Amount
		}
		return findings[i].Key < findings[j].Key
	})
}

// rankMoneyCheckFindings keeps the five with the most rupees at stake, at
// most two of them "bill not logged" (decision 3).
func rankMoneyCheckFindings(findings []MoneyCheckFinding) []MoneyCheckFinding {
	sortMoneyCheckFindings(findings)
	ranked := []MoneyCheckFinding{}
	missing := 0
	for _, finding := range findings {
		if len(ranked) == moneyCheckMaxFindings {
			break
		}
		if finding.Kind == moneyCheckKindMissing {
			if missing == moneyCheckMaxMissing {
				continue
			}
			missing++
		}
		ranked = append(ranked, finding)
	}
	return ranked
}

func runMoneyChecks(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	checks := []func(moneyCheckScope) ([]MoneyCheckFinding, error){
		checkMoneyDuplicates,
		checkMoneyFees,
		checkMoneyPlanRises,
		checkMoneyPatterns,
		checkMoneyRefunds,
		checkMoneyOwed,
		checkMoneyCreep,
		checkMoneyRepeats,
		checkMoneyFreed,
		checkMoneyLeftOver,
	}
	all := []MoneyCheckFinding{}
	for _, check := range checks {
		findings, err := check(scope)
		if err != nil {
			return nil, err
		}
		all = append(all, findings...)
	}
	return all, nil
}

// countOpenMoneyCheckFindings is what the monthly review push mentions.
func countOpenMoneyCheckFindings(userID uint, month string, location *time.Location, now time.Time) (int, error) {
	scope, err := newMoneyCheckScope(userID, month, location, now)
	if err != nil {
		return 0, err
	}
	scope.countOnly = true
	check, err := buildMoneyCheck(scope)
	if err != nil {
		return 0, err
	}
	// The push says things are "worth a look"; money left over or freed by
	// a pledge is a prompt, not a problem, and must not inflate it (P3).
	open := 0
	for _, finding := range check.Findings {
		if finding.Kind != moneyCheckKindLeftOver && finding.Kind != moneyCheckKindFreed {
			open++
		}
	}
	return open, nil
}

// ---------------------------------------------------------------------------
// C1: possibly logged twice

// moneyCheckSpendEntries are the month's expenses that count as spending:
// no card bill payments, friends' EMIs, investments or goal set-asides.
func moneyCheckSpendEntries(userID uint, start, end string) ([]models.Entry, error) {
	var entries []models.Entry
	err := database.DB.
		Where("user_id = ? AND date >= ? AND date <= ? AND LOWER(type) = 'expense'"+spendingRollupClause, userID, start, end).
		Order("date asc, id asc").
		Find(&entries).Error
	return entries, err
}

func checkMoneyDuplicates(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	entries, err := moneyCheckSpendEntries(scope.userID, scope.startDay(), scope.endDay())
	if err != nil {
		return nil, err
	}
	used := map[uint]bool{}
	findings := []MoneyCheckFinding{}
	// A habit is not a double entry: the canteen lunch at ₹120 every working
	// day, the auto there and back. A name and amount seen three or more
	// times in the month is never paired.
	habit := map[string]int{}
	habitKey := func(entry models.Entry) string {
		return moneyCheckLabelKey(entry) + "|" + strconv.FormatInt(roundedRupees(entry.Amount), 10)
	}
	for _, entry := range entries {
		habit[habitKey(entry)]++
	}
	pair := func(first, second models.Entry, sameDay bool) {
		used[first.ID], used[second.ID] = true, true
		findings = append(findings, duplicateFinding(first, second, sameDay, scope.now))
	}

	// Same day, same amount to the rupee, and the same name or merchant: a
	// maid and a cook both paid ₹2,000 on the 1st are two payments.
	for i := range entries {
		if used[entries[i].ID] || entries[i].Amount < moneyCheckMinDuplicate || habit[habitKey(entries[i])] >= 3 {
			continue
		}
		for j := i + 1; j < len(entries); j++ {
			if entries[j].Date != entries[i].Date {
				break
			}
			if !used[entries[j].ID] && roundedRupees(entries[j].Amount) == roundedRupees(entries[i].Amount) &&
				entriesLookAlike(entries[i], entries[j]) {
				pair(entries[i], entries[j], true)
				break
			}
		}
	}
	// Back-to-back days, when the name or merchant also matches.
	for i := range entries {
		if used[entries[i].ID] || entries[i].Amount < moneyCheckMinDuplicate || habit[habitKey(entries[i])] >= 3 {
			continue
		}
		day, err := time.Parse(apiDateLayout, entries[i].Date)
		if err != nil {
			continue
		}
		next := day.AddDate(0, 0, 1).Format(apiDateLayout)
		for j := i + 1; j < len(entries); j++ {
			if entries[j].Date > next {
				break
			}
			if entries[j].Date != next || used[entries[j].ID] ||
				roundedRupees(entries[j].Amount) != roundedRupees(entries[i].Amount) ||
				!entriesLookAlike(entries[i], entries[j]) {
				continue
			}
			pair(entries[i], entries[j], false)
			break
		}
	}
	return findings, nil
}

func entriesLookAlike(a, b models.Entry) bool {
	same := func(x, y string) bool {
		x, y = normalizeRecurringKeyPart(x), normalizeRecurringKeyPart(y)
		return x != "" && x == y
	}
	// Not the account alone: most people pay everything from one UPI account.
	return same(a.Title, b.Title) || same(a.Merchant, b.Merchant)
}

// moneyCheckLabelKey is what an entry is called, for spotting habits.
func moneyCheckLabelKey(entry models.Entry) string {
	if merchant := normalizeRecurringKeyPart(entry.Merchant); merchant != "" {
		return merchant
	}
	return normalizeRecurringKeyPart(entry.Title)
}

func duplicateFinding(first, second models.Entry, sameDay bool, now time.Time) MoneyCheckFinding {
	low, high := first, second
	if low.ID > high.ID {
		low, high = high, low
	}
	amount := first.Amount
	if second.Amount > amount {
		amount = second.Amount
	}
	label := moneyCheckLabel(first)
	body := fmt.Sprintf("Two expenses of %s on %s.", rupeesForCopy(amount), dateForCopy(first.Date, now))
	why := "Same name or merchant and the same amount, on the same day. " + moneyCheckBasedOn
	if !sameDay {
		body = fmt.Sprintf("Two expenses of %s, on %s and %s.", rupeesForCopy(amount),
			dateForCopy(first.Date, now), dateForCopy(second.Date, now))
		why = "Same name or merchant and the same amount, on back-to-back days. " + moneyCheckBasedOn
	}
	return MoneyCheckFinding{
		Key:      fmt.Sprintf("dup:%d:%d", low.ID, high.ID),
		Kind:     moneyCheckKindDuplicate,
		Severity: "warning",
		Title:    fmt.Sprintf("%s %s logged twice?", label, rupeesForCopy(amount)),
		Body:     body,
		Why:      why,
		Amount:   rupeesFloat(amount),
		EntryIDs: []uint{low.ID, high.ID},
		Action:   map[string]any{"type": "resolve_duplicate"},
	}
}

// ---------------------------------------------------------------------------
// C2: fees and interest

// moneyCheckFeePart is one source of fees, for the finding's body.
type moneyCheckFeePart struct {
	label  string
	amount models.Money
}

// isLoggedFeeEntry: an imported statement row is read the way the statement
// matcher reads it; anything the user wrote with the narrower logged list.
// Card EMI instalments are left out: their note names the interest, which is
// counted from the schedule instead.
func isLoggedFeeEntry(entry models.Entry) bool {
	if strings.EqualFold(strings.TrimSpace(entry.Tag), emiInstallmentTag) {
		return false
	}
	if entry.Source == models.EntrySourceStatement {
		kind := classifyLine(statementLine{Description: entry.Title, Amount: entry.Amount, Type: "expense"})
		return kind == lineKindFee || kind == lineKindInterest
	}
	text := entry.Title + " " + entry.Merchant + " " + entry.Notes
	return hasFeeMarker(text, loggedInterestWords) || hasFeeMarker(text, loggedFeeWords)
}

// loadMoneyCheckFees totals fees and interest from start to end (both
// midnight days): fee entries, card EMI interest, loan processing fees and
// card annual fees that were not waived.
func loadMoneyCheckFees(scope moneyCheckScope, start, end time.Time) (models.Money, []uint, []moneyCheckFeePart, error) {
	startDay, endDay := start.Format(apiDateLayout), end.Format(apiDateLayout)
	var total models.Money
	entryIDs := []uint{}
	parts := []moneyCheckFeePart{}

	// (b) Logged by the user, or imported from a statement.
	var entries []models.Entry
	if err := database.DB.
		Where("user_id = ? AND date >= ? AND date <= ? AND LOWER(type) = 'expense'"+notCardPaymentClause+notForFriendClause+notSavingsClause,
			scope.userID, startDay, endDay).
		Order("date asc, id asc").Find(&entries).Error; err != nil {
		return 0, nil, nil, err
	}
	var logged models.Money
	annualFeeLogged := map[string]bool{} // account id + month
	for _, entry := range entries {
		if !isLoggedFeeEntry(entry) {
			continue
		}
		logged += entry.Amount
		entryIDs = append(entryIDs, entry.ID)
		if entry.AccountID != nil && len(entry.Date) >= 7 && hasFeeMarker(entry.Title+" "+entry.Notes, []string{"ANNUAL", "MEMBERSHIP", "RENEWAL"}) {
			annualFeeLogged[fmt.Sprintf("%d:%s", *entry.AccountID, entry.Date[:7])] = true
		}
	}
	if logged > 0 {
		total += logged
		parts = append(parts, moneyCheckFeePart{"fees you logged", logged})
	}

	// (a) Structured: interest inside card EMI instalments billed in the
	// window. A friend's EMI is theirs to pay, interest and all.
	var interest models.Money
	if err := database.DB.Model(&models.CardEMIInstallment{}).
		Select("COALESCE(SUM(card_emi_installments.interest_part), 0)").
		Joins("LEFT JOIN entries ON entries.id = card_emi_installments.entry_id").
		Where("card_emi_installments.user_id = ? AND card_emi_installments.due_date >= ? AND card_emi_installments.due_date <= ?",
			scope.userID, startDay, endDay).
		Where("card_emi_installments.status IN ? AND card_emi_installments.interest_part > 0", []string{"billed", "paid"}).
		Where("COALESCE(entries.purpose_type, '') <> ?", friendEMIPurposeType).
		Scan(&interest).Error; err != nil {
		return 0, nil, nil, err
	}
	if interest > 0 {
		total += interest
		parts = append(parts, moneyCheckFeePart{"card EMI interest", interest})
	}

	// Loan processing fees, in the loan's start month.
	var processing models.Money
	if err := database.DB.Model(&models.Subscription{}).
		Select("COALESCE(SUM(processing_fee), 0)").
		Where("user_id = ? AND kind = ? AND processing_fee > 0 AND start_date >= ? AND start_date <= ?",
			scope.userID, "loan", startDay, endDay).
		Scan(&processing).Error; err != nil {
		return 0, nil, nil, err
	}
	if processing > 0 {
		total += processing
		parts = append(parts, moneyCheckFeePart{"loan processing fees", processing})
	}

	// Card annual fees in their fee month, unless the waiver spend was met
	// or the user logged the fee on that card already.
	var cards []models.Account
	if err := database.DB.
		Where("user_id = ? AND LOWER(type) IN ? AND annual_fee > 0 AND fee_month <> ''",
			scope.userID, []string{"credit_card", "credit"}).
		Find(&cards).Error; err != nil {
		return 0, nil, nil, err
	}
	var annual models.Money
	for _, card := range cards {
		feeMonth, ok := cardHasAnnualFee(card)
		if !ok {
			continue
		}
		for month := start; !month.After(end); month = month.AddDate(0, 1, 0) {
			if month.Month() != feeMonth {
				continue
			}
			if annualFeeLogged[fmt.Sprintf("%d:%s", card.ID, month.Format("2006-01"))] {
				continue
			}
			status, err := loadAnnualFeeStatus(card, month.AddDate(0, 0, 14))
			if err != nil {
				return 0, nil, nil, err
			}
			if status == nil || (status.Waived != nil && *status.Waived) {
				continue
			}
			annual += card.AnnualFee
		}
	}
	if annual > 0 {
		total += annual
		parts = append(parts, moneyCheckFeePart{"card annual fees", annual})
	}
	return total, entryIDs, parts, nil
}

func checkMoneyFees(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	total, entryIDs, parts, err := loadMoneyCheckFees(scope, scope.start, scope.end)
	if err != nil {
		return nil, err
	}
	if total < moneyCheckMinFees {
		return nil, nil
	}
	pieces := make([]string, 0, len(parts))
	for _, part := range parts {
		pieces = append(pieces, fmt.Sprintf("%s %s", rupeesForCopy(part.amount), part.label))
	}
	body := "Includes " + strings.Join(pieces, ", ") + "."
	if len(entryIDs) > 0 && moneyCheckHasLateFee(scope.userID, entryIDs) {
		body += " A late fee is worth a card reminder or autopay."
	}
	return []MoneyCheckFinding{{
		Key:      "fee:" + scope.month,
		Kind:     moneyCheckKindFees,
		Severity: "warning",
		Title:    fmt.Sprintf("%s in fees and interest", rupeesForCopy(total)),
		Body:     body,
		Why:      "Entries that name a fee you paid (late, convenience, processing, annual and the like), a penalty or interest charged, plus interest and fees on your saved card EMIs, loans and cards. " + moneyCheckBasedOn,
		Amount:   rupeesFloat(total),
		EntryIDs: entryIDs,
		Action:   map[string]any{"type": "review_entries"},
	}}, nil
}

func moneyCheckHasLateFee(userID uint, entryIDs []uint) bool {
	var entries []models.Entry
	if err := database.DB.Select("id, title, notes").Where("user_id = ? AND id IN ?", userID, entryIDs).Find(&entries).Error; err != nil {
		return false
	}
	for _, entry := range entries {
		if hasFeeMarker(entry.Title+" "+entry.Notes, []string{"LATE FEE", "LATE PAY", "LATE PAYMENT", "LATE CHARGE", "LATE CHARGES"}) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// C3a: a saved plan's logged amount went up

func checkMoneyPlanRises(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	type row struct {
		SubscriptionID uint
		Name           string
		Merchant       string
		PlanAmount     models.Money
		EntryID        uint
		EntryAmount    models.Money
		DueDate        string
	}
	var rows []row
	if err := database.DB.Table("subscription_occurrences").
		Select("subscriptions.id AS subscription_id, subscriptions.name AS name, subscriptions.merchant AS merchant, "+
			"subscriptions.amount AS plan_amount, entries.id AS entry_id, entries.amount AS entry_amount, "+
			"subscription_occurrences.due_date AS due_date").
		Joins("JOIN subscriptions ON subscriptions.id = subscription_occurrences.subscription_id").
		Joins("JOIN entries ON entries.id = subscription_occurrences.entry_id").
		Where("subscription_occurrences.user_id = ? AND subscriptions.user_id = ? AND entries.user_id = ?", scope.userID, scope.userID, scope.userID).
		Where("subscription_occurrences.status = ?", subscriptionOccurrenceConfirmed).
		Where("subscription_occurrences.due_date >= ? AND subscription_occurrences.due_date <= ?", scope.startDay(), scope.endDay()).
		Where("subscriptions.status IN ?", []string{subscriptionStatusActive, subscriptionStatusPaused}).
		// Only bills and subscriptions can "go up": a salary rise is good
		// news, an SIP is not a price, and a loan EMI that changed is a
		// prepayment or a rate reset, which "update plan" would get wrong.
		Where("subscriptions.kind NOT IN ?", []string{recurringKindIncome, recurringKindInvestment, recurringKindLoan}).
		Where("LOWER(entries.type) = ?", "expense").
		// Card bill payments, set-asides, friends' EMIs and investments are
		// not prices either (see spendingRollupClause).
		Where("COALESCE(entries.purpose_type, '') NOT IN ?", []string{cardPaymentPurposeType, friendEMIPurposeType, savingsPurposeType, "investment"}).
		Order("subscription_occurrences.due_date asc").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	latest := map[uint]row{}
	order := []uint{}
	for _, r := range rows {
		if _, ok := latest[r.SubscriptionID]; !ok {
			order = append(order, r.SubscriptionID)
		}
		latest[r.SubscriptionID] = r
	}
	findings := []MoneyCheckFinding{}
	for _, id := range order {
		r := latest[id]
		rise := r.EntryAmount - r.PlanAmount
		if r.PlanAmount <= 0 || rise < moneyCheckMinPlanRise ||
			float64(r.EntryAmount)*100 < float64(r.PlanAmount)*(100+moneyCheckPlanRisePct) {
			continue
		}
		name := strings.TrimSpace(r.Name)
		if name == "" {
			name = strings.TrimSpace(r.Merchant)
		}
		findings = append(findings, MoneyCheckFinding{
			Key:      fmt.Sprintf("price:sub:%d:%s", r.SubscriptionID, keyRupees(r.EntryAmount)),
			Kind:     moneyCheckKindPriceRise,
			Severity: "warning",
			Title:    fmt.Sprintf("%s logged at %s, plan says %s", name, rupeesForCopy(r.EntryAmount), rupeesForCopy(r.PlanAmount)),
			Body: fmt.Sprintf("That's %s more than the saved plan. Updating it keeps reminders and totals right.",
				rupeesForCopy(rise)),
			Why:      "The amount you logged for this payment is higher than the saved plan. " + moneyCheckBasedOn,
			Amount:   rupeesFloat(rise),
			EntryIDs: []uint{r.EntryID},
			Action: map[string]any{
				"type":            "update_plan",
				"subscription_id": r.SubscriptionID,
				"new_amount":      rupeesFloat(r.EntryAmount),
				"old_amount":      rupeesFloat(r.PlanAmount),
			},
		})
	}
	return findings, nil
}

// ---------------------------------------------------------------------------
// C3b and C4: patterns the user has not saved as a plan

// moneyCheckPatternGroups are the recurring groups over the six months before
// the month through today, minus any a saved plan covers or the user told
// the recurring card were not recurring.
func moneyCheckPatternGroups(scope moneyCheckScope) ([]*recurringGroup, error) {
	from := scope.start.AddDate(0, -moneyCheckPatternMonths, 0).Format(apiDateLayout)
	until := scope.today().Format(apiDateLayout)
	if until < scope.endDay() {
		until = scope.endDay()
	}
	entries, err := moneyCheckSpendEntries(scope.userID, from, until)
	if err != nil {
		return nil, err
	}
	var subscriptions []models.Subscription
	if err := database.DB.Where("user_id = ? AND status IN ?", scope.userID, []string{subscriptionStatusActive, subscriptionStatusPaused}).
		Find(&subscriptions).Error; err != nil {
		return nil, err
	}
	var decisions []models.RecurringCandidateDecision
	if err := database.DB.Where("user_id = ? AND decision IN ?", scope.userID,
		[]string{recurringDecisionDismissed, recurringDecisionTracked}).Find(&decisions).Error; err != nil {
		return nil, err
	}
	declined := map[string]bool{}
	for _, decision := range decisions {
		declined[decision.CandidateKey] = true
	}

	groups := []*recurringGroup{}
	for _, group := range groupRecurringEntries(entries, scope.location) {
		key := recurringCandidateKey(group.label, group.category)
		candidate := DashboardRecurringCandidate{Label: group.label, Merchant: group.merchant, Category: group.category}
		if declined[key] || recurringCandidateHasSubscription(candidate, subscriptions) {
			continue
		}
		sort.SliceStable(group.entries, func(i, j int) bool {
			if group.entries[i].Date != group.entries[j].Date {
				return group.entries[i].Date < group.entries[j].Date
			}
			return group.entries[i].ID < group.entries[j].ID
		})
		groups = append(groups, group)
	}
	sort.Slice(groups, func(i, j int) bool {
		return recurringCandidateKey(groups[i].label, groups[i].category) < recurringCandidateKey(groups[j].label, groups[j].category)
	})
	return groups, nil
}

func moneyCheckEntryDates(entries []models.Entry, location *time.Location) ([]time.Time, []float64, bool) {
	dates := make([]time.Time, 0, len(entries))
	amounts := make([]float64, 0, len(entries))
	for _, entry := range entries {
		date, err := time.ParseInLocation(apiDateLayout, entry.Date, location)
		if err != nil {
			return nil, nil, false
		}
		dates = append(dates, date)
		amounts = append(amounts, entry.Amount.Float64())
	}
	return dates, amounts, true
}

func medianFloat(values []float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}

func checkMoneyPatterns(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	groups, err := moneyCheckPatternGroups(scope)
	if err != nil {
		return nil, err
	}
	findings := []MoneyCheckFinding{}
	for _, group := range groups {
		if finding, ok := patternRiseFinding(scope, group); ok {
			findings = append(findings, finding)
		}
		if finding, ok := missingBillFinding(scope, group); ok {
			findings = append(findings, finding)
		}
	}
	return findings, nil
}

// patternRiseFinding (C3b): the month's latest amount is clearly above the
// median of the earlier, steady ones, on a monthly pattern.
func patternRiseFinding(scope moneyCheckScope, group *recurringGroup) (MoneyCheckFinding, bool) {
	upToMonth := []models.Entry{}
	for _, entry := range group.entries {
		if entry.Date <= scope.endDay() {
			upToMonth = append(upToMonth, entry)
		}
	}
	if len(upToMonth) < 3 {
		return MoneyCheckFinding{}, false
	}
	latest := upToMonth[len(upToMonth)-1]
	if latest.Date < scope.startDay() {
		return MoneyCheckFinding{}, false
	}
	dates, amounts, ok := moneyCheckEntryDates(upToMonth, scope.location)
	if !ok {
		return MoneyCheckFinding{}, false
	}
	earlier := amounts[:len(amounts)-1]
	if !recurringAmountsAreStable(earlier) {
		return MoneyCheckFinding{}, false
	}
	if interval, ok := guessRecurringInterval(dates); !ok || interval.name != "monthly" {
		return MoneyCheckFinding{}, false
	}
	usual := moneyFromRupees(medianFloat(earlier))
	rise := latest.Amount - usual
	threshold := moneyCheckPatternRisePct
	if strings.EqualFold(group.category, "Bills") {
		threshold = moneyCheckBillsRisePct
	}
	if usual <= 0 || rise < moneyCheckMinPatternRise || float64(latest.Amount)*100 < float64(usual)*(100+threshold) {
		return MoneyCheckFinding{}, false
	}
	merchant := group.merchant
	if merchant == "" {
		merchant = group.label
	}
	return MoneyCheckFinding{
		Key:      fmt.Sprintf("price:rec:%s:%s", recurringCandidateKey(group.label, group.category), keyRupees(latest.Amount)),
		Kind:     moneyCheckKindPriceRise,
		Severity: "warning",
		Title:    fmt.Sprintf("%s went up to %s", group.label, rupeesForCopy(latest.Amount)),
		Body: fmt.Sprintf("Usually about %s a month; %s on %s.", rupeesForCopy(usual),
			rupeesForCopy(latest.Amount), dateForCopy(latest.Date, scope.now)),
		Why: fmt.Sprintf("You logged %s %d times before at a steady amount, and this one is at least %d%% higher. %s",
			group.label, len(earlier), int(threshold), moneyCheckBasedOn),
		Amount:   rupeesFloat(rise),
		EntryIDs: []uint{latest.ID},
		Action:   map[string]any{"type": "open_history", "merchant": merchant},
	}, true
}

// missingBillFinding (C4): a steady monthly bill with at least three past
// payments was due in the month, more than five days have passed, and
// nothing for it was logged since.
func missingBillFinding(scope moneyCheckScope, group *recurringGroup) (MoneyCheckFinding, bool) {
	history := []models.Entry{}
	for _, entry := range group.entries {
		if entry.Date >= scope.startDay() {
			// Logged in the month or since: not missing.
			return MoneyCheckFinding{}, false
		}
		history = append(history, entry)
	}
	if len(history) < moneyCheckMissingHistory {
		return MoneyCheckFinding{}, false
	}
	dates, amounts, ok := moneyCheckEntryDates(history, scope.location)
	if !ok || !recurringAmountsAreStable(amounts) {
		return MoneyCheckFinding{}, false
	}
	interval, ok := guessRecurringInterval(dates)
	if !ok || interval.name != "monthly" {
		return MoneyCheckFinding{}, false
	}
	average := moneyFromRupees(averageFloat(amounts))
	if average < moneyCheckMinMissingBill {
		return MoneyCheckFinding{}, false
	}
	expected := nextRecurringDate(dates[len(dates)-1], interval)
	if expected.Before(scope.start) || expected.After(scope.end) ||
		!expected.AddDate(0, 0, moneyCheckMissingGrace).Before(scope.today()) {
		return MoneyCheckFinding{}, false
	}
	last := history[len(history)-1]
	var accountID any
	if last.AccountID != nil {
		accountID = *last.AccountID
	}
	monthName := scope.start.Format("January")
	return MoneyCheckFinding{
		Key:      fmt.Sprintf("missing:%s:%s", recurringCandidateKey(group.label, group.category), scope.month),
		Kind:     moneyCheckKindMissing,
		Severity: "info",
		Title:    fmt.Sprintf("%s not logged in %s?", group.label, monthName),
		Body: fmt.Sprintf("You usually log about %s around the %s. Nothing for it in %s.",
			rupeesForCopy(average), ordinalDay(expected.Day()), monthName),
		Why: fmt.Sprintf("You logged %s every month for the last %d months, then not in %s. %s",
			group.label, len(history), monthName, moneyCheckBasedOn),
		Amount:   rupeesFloat(average),
		EntryIDs: []uint{last.ID},
		Action: map[string]any{
			"type": "log_missing",
			"prefill": map[string]any{
				"title":      last.Title,
				"amount":     rupeesFloat(last.Amount),
				"category":   last.Category,
				"mode":       last.Mode,
				"account_id": accountID,
				"merchant":   last.Merchant,
				// The day it was due, so the bill lands in the month it was
				// missing from rather than in the month it was noticed.
				"date": expected.Format(apiDateLayout),
			},
		},
	}, true
}

func ordinalDay(day int) string {
	suffix := "th"
	if day%100 < 11 || day%100 > 13 {
		switch day % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(day) + suffix
}

// ---------------------------------------------------------------------------
// C5: refunds still waiting

func checkMoneyRefunds(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	var entries []models.Entry
	if err := ownedEntries(database.DB, scope.userID).
		Where("refund_status = ? AND refundable_amount IS NOT NULL AND refund_expected_on IS NOT NULL", refundStatusPending).
		Order("id asc").Find(&entries).Error; err != nil {
		return nil, err
	}
	cutoff := scope.today().AddDate(0, 0, -moneyCheckRefundGraceDays)
	findings := []MoneyCheckFinding{}
	for _, entry := range entries {
		expectedDay := models.CalendarDay(strings.TrimSpace(*entry.RefundExpectedOn))
		expected, err := time.ParseInLocation(apiDateLayout, expectedDay, scope.location)
		if err != nil || expected.After(scope.end) || !expected.Before(cutoff) {
			continue
		}
		amount := *entry.RefundableAmount
		if amount < moneyCheckMinRefund {
			continue
		}
		findings = append(findings, MoneyCheckFinding{
			Key:      fmt.Sprintf("refund:%d", entry.ID),
			Kind:     moneyCheckKindRefund,
			Severity: "warning",
			Title:    fmt.Sprintf("%s refund from %s still waiting", rupeesForCopy(amount), moneyCheckLabel(entry)),
			Body:     fmt.Sprintf("Expected back by %s.", dateForCopy(expectedDay, scope.now)),
			Why:      "You marked this refund as expected and it isn't marked received yet. " + moneyCheckBasedOn,
			Amount:   rupeesFloat(amount),
			EntryIDs: []uint{entry.ID},
			Action:   map[string]any{"type": "open_entry", "entry_id": entry.ID},
		})
	}
	return findings, nil
}

// ---------------------------------------------------------------------------
// C6: friends owe you

func checkMoneyOwed(scope moneyCheckScope) ([]MoneyCheckFinding, error) {
	balances, err := buildSplitBalances(database.DB, scope.userID)
	if err != nil {
		return nil, err
	}
	// Owed for more than 30 days by the end of the month.
	cutoff := scope.end.AddDate(0, 0, -moneyCheckOwedDays).Format(apiDateLayout)
	findings := []MoneyCheckFinding{}
	for _, balance := range balances {
		if balance.Friend.Archived || balance.NetBalance < moneyCheckMinOwed {
			continue
		}
		billID, billDate, billTitle, err := oldestUnsettledSplitBill(scope.userID, balance.Friend.ID, balance.NetBalance)
		if err != nil {
			return nil, err
		}
		if billID == 0 || billDate >= cutoff {
			continue
		}
		name := fallbackSplitFriendName(balance.Friend)
		findings = append(findings, MoneyCheckFinding{
			Key:      fmt.Sprintf("owed:%d:%d", balance.Friend.ID, billID),
			Kind:     moneyCheckKindOwed,
			Severity: "info",
			Title:    fmt.Sprintf("%s owes you %s", name, rupeesForCopy(balance.NetBalance)),
			Body:     fmt.Sprintf("Unsettled since %s (%s).", dateForCopy(billDate, scope.now), billTitle),
			Why: fmt.Sprintf("%s has owed you at least %s for over %d days, counting from the oldest bill not yet settled. %s",
				name, rupeesForCopy(moneyCheckMinOwed), moneyCheckOwedDays, moneyCheckBasedOn),
			Amount:   rupeesFloat(balance.NetBalance),
			EntryIDs: []uint{},
			Action:   map[string]any{"type": "remind_friend", "friend_id": balance.Friend.ID, "friend_name": name},
		})
	}
	return findings, nil
}

// oldestUnsettledSplitBill walks the friend's bills newest first until their
// shares cover what they owe now: settlements pay off the oldest bills first,
// so the bill that completes the balance is the oldest one still unpaid.
// Only the user's own bills are read; when those do not cover the balance,
// the oldest of them is used.
func oldestUnsettledSplitBill(userID, friendID uint, owed models.Money) (uint, string, string, error) {
	type row struct {
		BillID      uint
		Title       string
		Date        string
		ShareAmount models.Money
	}
	var rows []row
	if err := database.DB.Model(&models.SplitParticipant{}).
		Select("split_bills.id AS bill_id, split_bills.title AS title, split_bills.date AS date, split_participants.share_amount AS share_amount").
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Joins("LEFT JOIN split_groups ON split_groups.id = split_bills.group_id").
		Where("split_participants.user_id = ? AND split_participants.friend_id = ? AND split_participants.direction = ?",
			userID, friendID, splitDirectionFriendOwesUser).
		Where("split_bills.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false).
		Order("split_bills.date desc, split_bills.id desc").
		Scan(&rows).Error; err != nil {
		return 0, "", "", err
	}
	var covered models.Money
	for index, r := range rows {
		covered += r.ShareAmount
		if covered >= owed || index == len(rows)-1 {
			return r.BillID, models.CalendarDay(r.Date), strings.TrimSpace(r.Title), nil
		}
	}
	return 0, "", "", nil
}

// ---------------------------------------------------------------------------
// Handlers

// GET /v1/money-check?month=YYYY-MM
func (s *Server) getMoneyCheck(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	location := loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)
	now := monthlyReviewNow().In(location)

	month := strings.TrimSpace(c.Query("month"))
	if month == "" {
		month = mostRecentClosedMonth(now)
	}
	dateRange, err := monthlyReviewRange(month, location)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_month", "fields": gin.H{"month": err.Error()}})
		return
	}
	if !monthHasEnded(dateRange, now) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_month",
			"fields": gin.H{"month": "must be a month that has already ended"}})
		return
	}
	scope, err := newMoneyCheckScope(userID, month, location, now)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_month", "fields": gin.H{"month": err.Error()}})
		return
	}
	check, err := buildMoneyCheck(scope)
	if err != nil {
		log.Printf("[WARN] money check user=%d month=%s: %v", userID, month, err)
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_money_check"}, "failed_load_money_check", err)
		return
	}
	c.JSON(http.StatusOK, check)
}

type moneyCheckDecisionInput struct {
	Key         string `json:"key"`
	Decision    string `json:"decision"`
	SnoozeUntil string `json:"snooze_until"`
	Apply       bool   `json:"apply"`
	// The finding as the app showed it, and its month. Stored for "Done this
	// month" so a fix that makes the finding disappear (a deleted duplicate,
	// a logged bill) still shows as done. Optional: without it the server
	// looks the finding up itself.
	Month   string          `json:"month"`
	Finding json.RawMessage `json:"finding"`
}

// maxMoneyCheckSnapshotBytes bounds a client snapshot: a finding is a few
// hundred bytes.
const maxMoneyCheckSnapshotBytes = 4096

// clientMoneyCheckSnapshot accepts the app's copy of the finding when it is
// for this key and a closed month, else nil.
func clientMoneyCheckSnapshot(input moneyCheckDecisionInput, key string, now time.Time) (string, *string) {
	month := strings.TrimSpace(input.Month)
	if len(input.Finding) == 0 || len(input.Finding) > maxMoneyCheckSnapshotBytes {
		return "", nil
	}
	start, err := time.ParseInLocation("2006-01", month, now.Location())
	if err != nil || !monthHasEnded(dashboardRange{Start: start}, now) {
		return "", nil
	}
	var finding MoneyCheckFinding
	if err := json.Unmarshal(input.Finding, &finding); err != nil || finding.Key != key {
		return "", nil
	}
	finding.Decision = ""
	encoded, err := json.Marshal(finding)
	if err != nil {
		return "", nil
	}
	text := string(encoded)
	return month, &text
}

// parsePlanRiseKey reads price:sub:<subscriptionId>:<newAmountRupees>.
func parsePlanRiseKey(key string) (uint, models.Money, bool) {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "price" || parts[1] != "sub" {
		return 0, 0, false
	}
	id, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil || id == 0 {
		return 0, 0, false
	}
	amount, err := models.ParseMoney(parts[3])
	if err != nil || amount <= 0 {
		return 0, 0, false
	}
	return uint(id), amount, true
}

// POST /v1/money-check/decisions
func (s *Server) saveMoneyCheckDecision(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input moneyCheckDecisionInput
	if err := c.ShouldBindJSON(&input); err != nil {
		if requestBodyTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request_body_too_large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}

	fields := gin.H{}
	key := strings.TrimSpace(input.Key)
	if key == "" || len(key) > 255 {
		fields["key"] = "is required, at most 255 characters"
	} else if prefix, _, _ := strings.Cut(key, ":"); !moneyCheckKeyPrefixes[prefix] {
		// Only keys the check itself makes: anything else would be stored
		// forever and re-run every check to look for a finding that can't exist.
		fields["key"] = "is not a money check finding"
	}
	decision := strings.ToLower(strings.TrimSpace(input.Decision))
	valid := false
	for _, allowed := range models.MoneyCheckDecisions {
		valid = valid || decision == allowed
	}
	if input.Apply {
		// Applying a new price is the fix itself.
		decision = models.MoneyCheckDecisionFixed
		valid = true
	}
	if !valid {
		fields["decision"] = "must be fixed, dismissed or snoozed"
	}
	var snoozeUntil *string
	if decision == models.MoneyCheckDecisionSnoozed {
		day, err := time.Parse(apiDateLayout, strings.TrimSpace(input.SnoozeUntil))
		if err != nil {
			fields["snooze_until"] = "must use YYYY-MM-DD"
		} else if day.Format(apiDateLayout) <= monthlyReviewNow().In(loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)).Format(apiDateLayout) {
			// A snooze that has already ended would do nothing.
			fields["snooze_until"] = "must be after today"
		} else {
			value := day.Format(apiDateLayout)
			snoozeUntil = &value
		}
	}
	subscriptionID, newAmount, isPlanRise := parsePlanRiseKey(key)
	if input.Apply && !isPlanRise {
		fields["apply"] = "only a price:sub finding can be applied"
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_money_check_decision", "fields": fields})
		return
	}

	location := loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)
	now := monthlyReviewNow().In(location)

	if input.Apply {
		var subscription models.Subscription
		if err := database.DB.Where("id = ? AND user_id = ?", subscriptionID, userID).First(&subscription).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "subscription_not_found"})
			return
		}
	}

	// The finding as it stands now, so "Done this month" can still show it
	// once the fix has made it go away. Best effort: a decision is saved
	// whether or not it is found.
	// The app's copy is preferred: it is what the user saw, and it saves
	// re-running every check for up to four months.
	month, snapshot := clientMoneyCheckSnapshot(input, key, now)
	if snapshot == nil {
		month, snapshot = findMoneyCheckFinding(userID, key, location, now)
	}

	// A decision per finding is a handful a month; the ceiling only stops a
	// runaway client. Changing a decision already saved is always allowed.
	var saved, existing int64
	if err := database.DB.Model(&models.MoneyCheckDecision{}).Where("user_id = ?", userID).Count(&saved).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_money_check_decision"}, "failed_save_money_check_decision", err)
		return
	}
	if saved >= moneyCheckDecisionCeiling {
		if err := database.DB.Model(&models.MoneyCheckDecision{}).
			Where("user_id = ? AND finding_key = ?", userID, key).Count(&existing).Error; err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_money_check_decision"}, "failed_save_money_check_decision", err)
			return
		}
		if existing == 0 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "too_many_money_check_decisions"})
			return
		}
	}

	row := models.MoneyCheckDecision{
		UserID: userID, FindingKey: key, Decision: decision, SnoozeUntil: snoozeUntil,
		Month: month, Finding: snapshot, DecidedAt: time.Now().UTC(),
	}
	columns := []string{"decision", "snooze_until", "decided_at", "updated_at"}
	if snapshot != nil {
		columns = append(columns, "month", "finding")
	}
	// The new price and the decision land together or not at all.
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if input.Apply {
			if err := tx.Model(&models.Subscription{}).
				Where("id = ? AND user_id = ?", subscriptionID, userID).
				Update("amount", newAmount).Error; err != nil {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}, {Name: "finding_key"}},
			DoUpdates: clause.AssignmentColumns(columns),
		}).Create(&row).Error
	}); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_money_check_decision"}, "failed_save_money_check_decision", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// moneyCheckKeyPrefixes: every finding key starts with one of these.
var moneyCheckKeyPrefixes = map[string]bool{
	"dup": true, "fee": true, "price": true, "missing": true, "refund": true, "owed": true,
	"creep": true, "repeat": true, "freed": true, "leftover": true,
}

// moneyCheckDecisionCeiling caps saved decisions per account.
const moneyCheckDecisionCeiling = 2000

// moneyCheckKeyHasMonth: key prefixes that end in the finding's month.
var moneyCheckKeyHasMonth = map[string]bool{
	"fee": true, "missing": true, "creep": true, "repeat": true, "freed": true, "leftover": true,
}

// findMoneyCheckFinding looks for the key in the month it names (fee and
// missing-bill keys carry one), else in the last three closed months.
func findMoneyCheckFinding(userID uint, key string, location *time.Location, now time.Time) (string, *string) {
	months := []string{}
	parts := strings.Split(key, ":")
	if last := parts[len(parts)-1]; moneyCheckKeyHasMonth[parts[0]] && len(last) == 7 {
		months = append(months, last)
	}
	closed := mostRecentClosedMonth(now)
	if start, err := time.ParseInLocation("2006-01", closed, location); err == nil {
		for back := 0; back < 3; back++ {
			months = append(months, start.AddDate(0, -back, 0).Format("2006-01"))
		}
	}
	for _, month := range months {
		scope, err := newMoneyCheckScope(userID, month, location, now)
		if err != nil || !monthHasEnded(dashboardRange{Start: scope.start}, now) {
			continue
		}
		findings, err := runMoneyChecks(scope)
		if err != nil {
			log.Printf("[WARN] money check snapshot user=%d: %v", userID, err)
			return "", nil
		}
		for _, finding := range findings {
			if finding.Key != key {
				continue
			}
			finding.Decision = ""
			encoded, err := json.Marshal(finding)
			if err != nil {
				return "", nil
			}
			text := string(encoded)
			return month, &text
		}
	}
	return "", nil
}
