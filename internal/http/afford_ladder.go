package http

import (
	"sort"
	"strings"
	"unicode"

	"finnri/internal/models"
)

/*
"Can I afford it?" (B6), part 2: the room ladder and the month-by-month
arithmetic. Pure functions, table-tested. Spec:
finnri/docs/afford-check/PLAN_2026-11-27.md §1 (ladder) and §3 (maths).

  room(month) = income − fixed − EMIs still running − (investing − paused)
                − (everyday − cuts)

The verdict holds over every month of the plan: fits when each month leaves
at least 10% of the need, tight when one leaves 0–10%, short when one goes
below zero (the gap is the worst month's shortfall).
*/

const (
	affordTightPct          = 0.10 // left after the purchase < 10% of the need → tight
	affordCutCapPct         = 0.40 // a suggested cut is at most 40% of usual
	affordOneOffCategoryPct = 0.80 // one month holds 80% of a category → one-off
	affordFirstFitHorizon   = 24   // months ahead searched for a start that fits
	affordMaxPlanMonths     = 120
	affordDefaultSaveMonths = 6 // pay in full, short of cash, no later month given

	affordStateFits  = "fits"
	affordStateTight = "tight"
	affordStateShort = "short"

	affordPauseKindOneOff = "one_off"
)

var affordCutRound = models.Money(50 * 100)

// affordEMI is a running EMI: a card EMI plan or a loan with a tenure
// (LastMonth is the month of its last instalment), or EMIs the user logs
// with no schedule behind them (Open: no known end).
type affordEMI struct {
	Name      string
	Amount    models.Money
	LastMonth affordMonth
	Open      bool
}

// affordNamedAmount is a line of the fixed list or a subscription.
type affordNamedAmount struct {
	SubscriptionID uint
	Name           string
	Amount         models.Money
}

// affordInvestment is a last-option item: a SIP, RD or PPF (with its
// recurring id), or one-off investing (ID 0, kind one_off).
type affordInvestment struct {
	SubscriptionID uint
	Name           string
	Amount         models.Money
	Kind           string
}

// affordCategory is one everyday card on the ladder.
type affordCategory struct {
	Key         string
	Name        string
	Usual       models.Money
	Lowest      models.Money
	LowestMonth affordMonth
	Budget      *models.Money
	OverBudget  *models.Money
	OverMonth   affordMonth
	Suggested   models.Money
	OneOff      bool
	Cut         models.Money
}

// affordCommitments is the user's month, before any cut or pause.
type affordCommitments struct {
	Income        models.Money
	Fixed         []affordNamedAmount
	EMIs          []affordEMI
	Investments   []affordInvestment // pausable
	SetAside      models.Money       // goal money: committed, never offered as a pause
	Everyday      []affordCategory
	Subscriptions []affordNamedAmount
}

func (c affordCommitments) fixedTotal() models.Money {
	var total models.Money
	for _, item := range c.Fixed {
		total += item.Amount
	}
	return total
}

func (c affordCommitments) emisIn(month affordMonth) models.Money {
	var total models.Money
	for _, emi := range c.EMIs {
		if emi.Open || month <= emi.LastMonth {
			total += emi.Amount
		}
	}
	return total
}

func (c affordCommitments) investingTotal() models.Money {
	total := c.SetAside
	for _, item := range c.Investments {
		total += item.Amount
	}
	return total
}

func (c affordCommitments) everydayTotal() models.Money {
	var total models.Money
	for _, item := range c.Everyday {
		total += item.Usual
	}
	for _, item := range c.Subscriptions {
		total += item.Amount
	}
	return total
}

// room is what a month leaves before the purchase. cuts lowers everyday;
// paused is investing paused that month.
func (c affordCommitments) room(month affordMonth, cuts, paused models.Money) models.Money {
	return c.Income - c.fixedTotal() - c.emisIn(month) - (c.investingTotal() - paused) - (c.everydayTotal() - cuts)
}

// ---------------------------------------------------------------------------
// Step 1: suggested cuts

// affordSuggestedCut (A3): usual − the lowest used month, capped at 40% of
// usual and floored at zero, kept to ₹50 steps. A budget lower than usual
// makes it usual − budget. A one-off category (a move-in month's furniture)
// suggests all of it.
func affordSuggestedCut(usual, lowest models.Money, budget *models.Money, oneOff bool) models.Money {
	if usual <= 0 {
		return 0
	}
	if oneOff {
		return usual
	}
	if budget != nil && *budget < usual {
		if *budget < 0 {
			return usual
		}
		return usual - *budget
	}
	cut := usual - lowest
	if limit := models.Money(float64(usual) * affordCutCapPct); cut > limit {
		cut = limit
	}
	return roundDownTo(cut, affordCutRound)
}

// isAffordOneOffCategory: one month holds most of the category's spend.
func isAffordOneOffCategory(values []models.Money) bool {
	if len(values) < 2 {
		return false
	}
	var total, top models.Money
	for _, value := range values {
		total += value
		if value > top {
			top = value
		}
	}
	return total > 0 && float64(top) >= affordOneOffCategoryPct*float64(total)
}

// buildAffordEveryday turns per-month category spend into ladder cards,
// biggest possible room first. budgets is the active monthly limit by
// category key.
func buildAffordEveryday(rows []affordCategoryMonths, months []affordMonth, budgets map[string]models.Money) []affordCategory {
	cards := []affordCategory{}
	for _, row := range rows {
		usual := medianMoney(row.Values)
		if usual <= 0 {
			continue
		}
		card := affordCategory{Key: row.Key, Name: row.Name, Usual: usual, Lowest: row.Values[0], LowestMonth: months[0]}
		for index, value := range row.Values {
			if value < card.Lowest {
				card.Lowest, card.LowestMonth = value, months[index]
			}
		}
		if limit, ok := budgets[row.Key]; ok {
			limit := limit
			card.Budget = &limit
			var worst models.Money
			for index, value := range row.Values {
				if over := value - limit; over > worst {
					worst, card.OverMonth = over, months[index]
				}
			}
			if worst > 0 {
				card.OverBudget = &worst
			}
		}
		card.OneOff = isAffordOneOffCategory(row.Values)
		card.Suggested = affordSuggestedCut(card.Usual, card.Lowest, card.Budget, card.OneOff)
		cards = append(cards, card)
	}
	sort.SliceStable(cards, func(i, j int) bool {
		if cards[i].Suggested != cards[j].Suggested {
			return cards[i].Suggested > cards[j].Suggested
		}
		if cards[i].Usual != cards[j].Usual {
			return cards[i].Usual > cards[j].Usual
		}
		return cards[i].Key < cards[j].Key
	})
	return cards
}

// ---------------------------------------------------------------------------
// Step 3: what investing is

var affordRDWords = map[string]bool{"rd": true, "deposit": true}

// affordInvestmentKind names a recurring investment for the last option.
func affordInvestmentKind(name, platform string) string {
	text := strings.ToLower(name + " " + platform)
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, word := range words {
		if word == "ppf" {
			return "ppf"
		}
	}
	for _, word := range words {
		if affordRDWords[word] {
			return "rd"
		}
	}
	return "sip"
}

// ---------------------------------------------------------------------------
// Cuts and pauses as sent

type affordCutInput struct {
	Category       string   `json:"category"`
	SubscriptionID *uint    `json:"subscription_id"`
	Amount         *float64 `json:"amount"`
}

type affordPauseInput struct {
	SubscriptionID *uint  `json:"subscription_id"`
	Kind           string `json:"kind"`
	Months         int    `json:"months"`
}

// applyAffordCuts marks each card's cut (never more than its usual) and
// returns the month's total. A cut naming a subscription drops it; a cut
// naming a category the ladder does not show counts nothing.
func applyAffordCuts(c *affordCommitments, cuts []affordCutInput) models.Money {
	var total models.Money
	dropped := map[uint]bool{}
	for _, cut := range cuts {
		if cut.SubscriptionID != nil {
			if dropped[*cut.SubscriptionID] {
				continue // a subscription is dropped once
			}
			dropped[*cut.SubscriptionID] = true
			for _, sub := range c.Subscriptions {
				if sub.SubscriptionID == *cut.SubscriptionID {
					amount := sub.Amount
					if cut.Amount != nil && moneyFromRupees(*cut.Amount) < amount {
						amount = moneyFromRupees(*cut.Amount)
					}
					total += amount
					break
				}
			}
			continue
		}
		key := leakCategoryKey(cut.Category)
		for index := range c.Everyday {
			card := &c.Everyday[index]
			if card.Key != key || cut.Amount == nil {
				continue
			}
			amount := moneyFromRupees(*cut.Amount)
			if room := card.Usual - card.Cut; amount > room {
				amount = room
			}
			card.Cut += amount
			total += amount
			break
		}
	}
	return total
}

// affordPause is a resolved pause: this much less investing in each of the
// plan's first Months months.
type affordPause struct {
	Amount models.Money
	Months int
}

func (pauses affordPauses) in(index int) models.Money {
	var total models.Money
	for _, pause := range pauses {
		if index < pause.Months {
			total += pause.Amount
		}
	}
	return total
}

type affordPauses []affordPause

// resolveAffordPauses matches pauses to last-option items; ok is false
// when one names nothing pausable. An item paused twice is paused once, for
// the longer of the two.
func resolveAffordPauses(c affordCommitments, inputs []affordPauseInput) (affordPauses, bool) {
	months := make([]int, len(c.Investments))
	for _, input := range inputs {
		found := false
		for index, item := range c.Investments {
			if (input.SubscriptionID != nil && item.SubscriptionID != 0 && item.SubscriptionID == *input.SubscriptionID) ||
				(input.SubscriptionID == nil && strings.EqualFold(input.Kind, affordPauseKindOneOff) && item.Kind == affordPauseKindOneOff) {
				if input.Months > months[index] {
					months[index] = input.Months
				}
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	pauses := affordPauses{}
	for index, item := range c.Investments {
		if months[index] > 0 {
			pauses = append(pauses, affordPause{Amount: item.Amount, Months: months[index]})
		}
	}
	return pauses, true
}

// ---------------------------------------------------------------------------
// Timeline and verdict

type affordEnding struct {
	Name   string  `json:"name"`
	Amount float64 `json:"amount"`
}

type affordTimelineMonth struct {
	Month  affordMonth
	Room   models.Money
	Need   models.Money
	Ending []affordEnding
}

func (m affordTimelineMonth) fits() bool { return m.Room-m.Need >= 0 }

// buildAffordTimeline is the plan's months from start, each with its room
// after cuts and pauses and what ends in it.
func buildAffordTimeline(c affordCommitments, start affordMonth, months int, need, cuts models.Money, pauses affordPauses) []affordTimelineMonth {
	timeline := make([]affordTimelineMonth, 0, months)
	for index := 0; index < months; index++ {
		month := start + affordMonth(index)
		row := affordTimelineMonth{Month: month, Room: c.room(month, cuts, pauses.in(index)), Need: need, Ending: []affordEnding{}}
		for _, emi := range c.EMIs {
			if !emi.Open && emi.LastMonth == month {
				row.Ending = append(row.Ending, affordEnding{Name: emi.Name, Amount: emi.Amount.Float64()})
			}
		}
		timeline = append(timeline, row)
	}
	return timeline
}

type affordVerdictResult struct {
	State string
	Gap   models.Money // worst month's shortfall, when short
	Spare models.Money // least left in any month, when not short
}

// affordVerdict over a timeline (§2).
func affordVerdict(timeline []affordTimelineMonth) affordVerdictResult {
	result := affordVerdictResult{State: affordStateFits}
	least := models.Money(0)
	for index, month := range timeline {
		left := month.Room - month.Need
		if index == 0 || left < least {
			least = left
		}
		switch {
		case left < 0:
			result.State = affordStateShort
			if -left > result.Gap {
				result.Gap = -left
			}
		case float64(left) < affordTightPct*float64(month.Need) && result.State == affordStateFits:
			result.State = affordStateTight
		}
	}
	if result.State != affordStateShort && least > 0 {
		result.Spare = least
	}
	return result
}

// affordFirstFit is the earliest start in [from, to] whose plan is not
// short, with the given cuts and no pauses.
func affordFirstFit(c affordCommitments, from, to affordMonth, months int, need, cuts models.Money) *affordMonth {
	for start := from; start <= to; start++ {
		if affordVerdict(buildAffordTimeline(c, start, months, need, cuts, nil)).State != affordStateShort {
			found := start
			return &found
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Plans by how the user pays

// affordSaveMonthly is the monthly amount that saves `amount` in `months`:
// rounded up to the rupee.
func affordSaveMonthly(amount models.Money, months int) models.Money {
	if months <= 0 {
		months = 1
	}
	perMonth := (amount + models.Money(months) - 1) / models.Money(months)
	return (perMonth + 99) / 100 * 100
}

// affordSaveMonths is how many months `monthly` takes to save `amount`.
func affordSaveMonths(amount, monthly models.Money) int {
	if monthly <= 0 {
		return 0
	}
	return int((amount + monthly - 1) / monthly)
}

// affordFullSavePlan: paying in full in a later month with this much cash
// short saves from next month up to the month before buying, never past it;
// buying next month leaves only this month to save in. Buying this month
// ("now") has no month before it, so it saves over six months from next
// month.
func affordFullSavePlan(shortfall models.Money, now, buy affordMonth) (start affordMonth, months int, monthly models.Money) {
	switch {
	case buy >= now+2:
		start, months = now+1, int(buy-now-1)
	case buy == now+1:
		start, months = now, 1
	default:
		start, months = now+1, affordDefaultSaveMonths
	}
	return start, months, affordSaveMonthly(shortfall, months)
}
