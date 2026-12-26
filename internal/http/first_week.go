package http

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/monitoring"
)

// The first-week ritual (B3, finnri/docs/first-week/PLAN_2026-12-09.md):
// day 1 "log 3", day 3 "your first leak", day 7 "your first week". Home cards
// for as long as each step lasts, and one push for each, at most three, never
// after day 7, only for accounts created from FIRST_WEEK_SINCE on (W4).
// Rules and arithmetic over what the user logged; no AI.

const (
	// Pushes go out from 8 pm in the user's day (IST in the first version).
	firstWeekPushHour = 20
	// ...and stop at 10 pm. A step still due then (a late sign-up, a server
	// that was down) is dropped, never sent near midnight; its card stays up.
	firstWeekPushEndHour = 22
	// The ritual's cards stay up to the end of day 8, a day after the recap.
	firstWeekLastDay = 8
	// A day-1 push needs the account to be at least this old: someone who
	// signed up at 7:55 pm is not told "log 3 things" five minutes later.
	firstWeekDay1MinAge = 2 * time.Hour
	firstWeekLogTarget  = 3
	// "Food is 3% of your spending" is nothing to point at.
	firstWeekMinLeakShare = 10

	firstWeekNotificationPrefix = "first_week."
	firstWeekKindSkipped        = "skipped"
	firstWeekKindNudge          = "nudge"
	firstWeekKindLog            = "log"
	firstWeekKindRecap          = "recap"
	firstWeekLeakOwed           = "owed"
	firstWeekLeakSubscription   = "subscription"
	firstWeekLeakCategory       = "category"

	// Where a tap goes in the app: day 1 back to Home to log, days 3 and 7 to
	// the first-week screen.
	firstWeekActionLog  = "/"
	firstWeekActionWeek = "/first-week"
)

// firstWeekDay is which day of the first week now is: 1 on the day the
// account was made, counted in calendar days in the given zone.
func firstWeekDay(created, now time.Time, location *time.Location) int {
	c := created.In(location)
	n := now.In(location)
	start := time.Date(c.Year(), c.Month(), c.Day(), 0, 0, 0, 0, location)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, location)
	return int(math.Round(today.Sub(start).Hours()/24)) + 1
}

// firstWeekEligible is W4 plus the Profile switch: made at or after
// FIRST_WEEK_SINCE, not switched off. A zero FIRST_WEEK_SINCE turns it off.
func firstWeekEligible(cfg *config.Config, user models.User) bool {
	return cfg != nil && !cfg.FirstWeekSince.IsZero() && !user.CreatedAt.Before(cfg.FirstWeekSince) && !user.FirstWeekOff
}

// firstWeekNotLeaks are categories never called a "leak": "Misc is 62% of your
// spending" finds nothing, and rent, a hospital bill or money sent home is not
// one. Custom categories people add for the same things are here too.
var firstWeekNotLeaks = map[string]bool{
	"misc": true, "uncategorized": true, "other": true, "others": true,
	"bills": true, "rent": true, "emi": true, "emis": true, "loan": true, "loans": true, "insurance": true,
	"health": true, "medical": true, "medicine": true, "medicines": true, "hospital": true,
	"family/gifts": true, "family": true, "education": true, "school fees": true,
	"donation": true, "donations": true, "charity": true,
}

func firstWeekCanBeLeak(category string) bool {
	return !firstWeekNotLeaks[strings.ToLower(strings.TrimSpace(category))]
}

type firstWeekLeak struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
	// PushText is Text for a lock screen: never a friend's name.
	PushText   string  `json:"-"`
	Amount     float64 `json:"amount"`
	Percentage float64 `json:"percentage,omitempty"`
	Category   string  `json:"category,omitempty"`
}

type firstWeekRecap struct {
	Entries int     `json:"entries"`
	Spent   float64 `json:"spent"`
	// Kept is income minus spent (B1, K1), nil with no earned income logged
	// (K2): a "kept" figure made of missing income would be false.
	Kept        *float64       `json:"kept"`
	Leak        *firstWeekLeak `json:"leak"`
	TopCategory string         `json:"top_category,omitempty"`
}

type firstWeekResponse struct {
	Active bool `json:"active"`
	// Day 1–8 while active, 0 otherwise.
	Day int `json:"day"`
	// The step on Home now: "day1" (log 3), "day3" (the leak), "day7" (the
	// recap), or "" between them or when nothing applies.
	Step    string          `json:"step"`
	Entries int             `json:"entries"`
	Target  int             `json:"target"`
	Leak    *firstWeekLeak  `json:"leak"`
	Recap   *firstWeekRecap `json:"recap"`
	Off     bool            `json:"off"`
}

// firstWeekFacts is everything the steps read, from the same code the Home
// strip and Insights use.
type firstWeekFacts struct {
	entries int
	// expenses counts the rows behind spent, imported ones included; entries
	// is only what they logged themselves.
	expenses    int
	spent       float64
	earned      float64
	income      float64
	leak        *firstWeekLeak
	topCategory string
}

func moneyFromFloat(value float64) models.Money {
	return models.Money(math.Round(value * 100))
}

// firstWeekLogged is what the person logged themselves since signing up, by
// when it was saved: last night's dinner logged on day 1 counts. A statement
// import doesn't (it would otherwise tick "Log 3" with fifty old rows).
// earliest is the oldest date among those rows, so "spent" can include them.
func firstWeekLogged(userID uint, signup time.Time) (count int, earliest string) {
	type row struct {
		Count    int64
		Earliest *string
	}
	var r row
	database.DB.Model(&models.Entry{}).
		Select("COUNT(*) AS count, MIN(date) AS earliest").
		Where("user_id = ? AND created_at >= ? AND source <> ?", userID, signup, models.EntrySourceStatement).
		Scan(&r)
	if r.Earliest != nil {
		earliest = *r.Earliest
	}
	return int(r.Count), earliest
}

func loadFirstWeekFacts(user models.User, now time.Time, location *time.Location) (firstWeekFacts, error) {
	c := user.CreatedAt.In(location)
	n := now.In(location)
	start := time.Date(c.Year(), c.Month(), c.Day(), 0, 0, 0, 0, location)
	count, earliest := firstWeekLogged(user.ID, user.CreatedAt)
	facts := firstWeekFacts{entries: count}
	// "Spent" covers what they logged, including a few backdated days, but
	// never reaches back more than a week before signing up.
	if day, err := time.ParseInLocation("2006-01-02", firstDateOnly(earliest), location); err == nil &&
		day.Before(start) && !day.Before(start.AddDate(0, 0, -7)) {
		start = day
	}
	end := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, location)
	dateRange := dashboardRange{
		Start: start, End: end,
		// The recurring check looks back further than the week: a statement
		// imported on day 1 can already show a monthly payment.
		PreviousStart: start.AddDate(0, 0, -90), PreviousEnd: start.AddDate(0, 0, -1),
		Days:           int(end.Sub(start).Hours()/24) + 1,
		ComparisonKind: "previous_period",
	}
	dashboard, err := buildDashboardFromDB(user.ID, dateRange)
	if err != nil {
		return facts, err
	}
	facts.spent = dashboard.Summary.TotalSpent
	facts.expenses = dashboard.Summary.ExpenseCount
	facts.earned = dashboard.Summary.TotalEarned
	facts.income = dashboard.Summary.TotalIncome

	var candidates []firstWeekLeak
	if len(dashboard.TopCategories) > 0 {
		facts.topCategory = dashboard.TopCategories[0].Category
	}
	// One category is 100% of the spending, which finds nothing; nor does a
	// sliver of it.
	for _, top := range dashboard.TopCategories {
		share := int(math.Round(top.Percentage))
		if len(dashboard.TopCategories) < 2 || !firstWeekCanBeLeak(top.Category) || share < firstWeekMinLeakShare || share > 99 {
			continue
		}
		candidates = append(candidates, firstWeekLeak{
			Kind:       firstWeekLeakCategory,
			Text:       fmt.Sprintf("%s is %d%% of your spending", top.Category, share),
			Amount:     top.Amount,
			Percentage: top.Percentage,
			Category:   top.Category,
		})
		break
	}
	// The biggest repeat payment that can be a leak, not the first one listed.
	// Rent repeats too, and is often the largest.
	var biggest *DashboardRecurringCandidate
	for i := range dashboard.RecurringCandidates {
		candidate := &dashboard.RecurringCandidates[i]
		if !firstWeekCanBeLeak(candidate.Category) || !firstWeekCanBeLeak(candidate.Merchant) || !firstWeekCanBeLeak(candidate.Label) {
			continue
		}
		if biggest == nil || candidate.AverageAmount > biggest.AverageAmount {
			biggest = candidate
		}
	}
	if biggest != nil {
		candidate := *biggest
		name := strings.TrimSpace(candidate.Merchant)
		if name == "" {
			name = strings.TrimSpace(candidate.Label)
		}
		every := strings.TrimSpace(candidate.IntervalGuess)
		if every == "" {
			every = "regular"
		}
		if name != "" && candidate.AverageAmount > 0 {
			candidates = append(candidates, firstWeekLeak{
				Kind:     firstWeekLeakSubscription,
				Text:     fmt.Sprintf("%s looks like a %s %s payment", name, rupeesForCopy(moneyFromFloat(candidate.AverageAmount)), every),
				Amount:   candidate.AverageAmount,
				Category: candidate.Category,
			})
		}
	}
	if owed, text, err := firstWeekOwed(user.ID); err == nil && owed > 0 {
		pushText := fmt.Sprintf("Friends owe you %s", rupeesForCopy(owed))
		if !strings.HasPrefix(text, "Friends") {
			pushText = fmt.Sprintf("A friend owes you %s", rupeesForCopy(owed))
		}
		candidates = append(candidates, firstWeekLeak{Kind: firstWeekLeakOwed, Text: text, PushText: pushText, Amount: owed.Float64()})
	}
	// W2: whichever holds the most rupees.
	for i := range candidates {
		if facts.leak == nil || candidates[i].Amount > facts.leak.Amount {
			leak := candidates[i]
			facts.leak = &leak
		}
	}
	return facts, nil
}

// firstWeekOwed is what friends owe the user (B5's gross figure), with a
// sentence naming the friend when there is only one.
func firstWeekOwed(userID uint) (models.Money, string, error) {
	balances, err := buildSplitBalances(database.DB, userID)
	if err != nil {
		return 0, "", err
	}
	var total models.Money
	var names []string
	for _, balance := range balances {
		if balance.NetBalance > 0 {
			total += balance.NetBalance
			names = append(names, firstName(balance.Friend.Name))
		}
	}
	if total <= 0 {
		return 0, "", nil
	}
	if len(names) == 1 && names[0] != "" {
		return total, fmt.Sprintf("%s owes you %s", names[0], rupeesForCopy(total)), nil
	}
	return total, fmt.Sprintf("Friends owe you %s", rupeesForCopy(total)), nil
}

// firstDateOnly keeps the YYYY-MM-DD of a date column read as text.
func firstDateOnly(value string) string {
	if len(value) >= 10 {
		return value[:10]
	}
	return value
}

func firstWeekKept(facts firstWeekFacts) *float64 {
	if facts.earned <= 0 {
		return nil
	}
	kept := facts.income - facts.spent
	return &kept
}

// --- the endpoint --------------------------------------------------------------

func (s *Server) getFirstWeek(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var user models.User
	if err := database.DB.First(&user, userID).Error; err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "user_not_found"})
		return
	}
	location := loadLocationOrIndia(c.Query("tz"), s.cfg.TZDefault)
	now := time.Now()
	response := firstWeekResponse{Target: firstWeekLogTarget, Off: user.FirstWeekOff}
	if !firstWeekEligible(s.cfg, user) {
		c.JSON(http.StatusOK, response)
		return
	}
	day := firstWeekDay(user.CreatedAt, now, location)
	if day < 1 || day > firstWeekLastDay {
		c.JSON(http.StatusOK, response)
		return
	}
	facts, err := loadFirstWeekFacts(user, now, location)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "first_week_failed"}, "first_week_failed", err)
		return
	}
	response.Active = true
	response.Day = day
	response.Entries = facts.entries
	// Under 3 entries there is no leak to show yet (W2): the card nudges, the
	// same as the day 3 push.
	if facts.entries >= firstWeekLogTarget {
		response.Leak = facts.leak
	} else {
		facts.leak = nil
	}
	switch {
	case day >= 7 && facts.entries == 0:
		// Nothing logged, nothing to recap: no card, as there is no push.
	case day >= 7:
		response.Step = models.FirstWeekDay7
		response.Recap = &firstWeekRecap{
			Entries: facts.entries, Spent: facts.spent, Kept: firstWeekKept(facts),
			Leak: facts.leak, TopCategory: facts.topCategory,
		}
	case day >= 3:
		response.Step = models.FirstWeekDay3
	default:
		if facts.entries < firstWeekLogTarget {
			response.Step = models.FirstWeekDay1
		}
	}
	c.JSON(http.StatusOK, response)
}

// updateFirstWeekSetting is the Profile switch: {"off": true} stops the cards
// and pushes for good (W1).
func (s *Server) updateFirstWeekSetting(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var payload struct {
		Off *bool `json:"off"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil || payload.Off == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if err := database.DB.Model(&models.User{}).Where("id = ?", userID).Update("first_week_off", *payload.Off).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_first_week"}, "failed_update_first_week", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"off": *payload.Off})
}

// --- the pushes ----------------------------------------------------------------

// startFirstWeekJob checks every ten minutes for first-week steps that are
// due. Each step is claimed by a unique row before its push, so a restart or
// an overlapping tick sends nothing twice.
func startFirstWeekJob(jobs *backgroundJobs, cfg *config.Config) {
	if cfg.FirstWeekSince.IsZero() {
		log.Printf("first week: FIRST_WEEK_SINCE not set, ritual off")
		return
	}
	location := loadLocationOrIndia("", cfg.TZDefault)
	jobs.start("first_week", 10*time.Minute, func() {
		sent, err := runFirstWeekOnce(cfg, time.Now(), location)
		if err != nil {
			monitoring.ReportFailure("first_week", err)
			return
		}
		if sent > 0 {
			log.Printf("first week job sent %d pushes", sent)
		}
	})
}

func firstWeekStepFor(day int) string {
	switch day {
	case 1:
		return models.FirstWeekDay1
	case 3:
		return models.FirstWeekDay3
	case 7:
		return models.FirstWeekDay7
	}
	return ""
}

func firstWeekPushTime(now time.Time, location *time.Location) bool {
	hour := now.In(location).Hour()
	return hour >= firstWeekPushHour && hour < firstWeekPushEndHour
}

func runFirstWeekOnce(cfg *config.Config, now time.Time, location *time.Location) (int, error) {
	if cfg.FirstWeekSince.IsZero() || !firstWeekPushTime(now, location) {
		return 0, nil
	}
	// Day 1 to day 7 is at most 7 calendar days back; a day of margin for zones.
	var users []models.User
	if err := database.DB.Where("created_at >= ? AND created_at >= ? AND first_week_off = ?",
		cfg.FirstWeekSince, now.Add(-8*24*time.Hour), false).Find(&users).Error; err != nil {
		return 0, err
	}
	sent := 0
	for _, user := range users {
		ok, err := sendFirstWeekStep(user, now, location)
		if err != nil {
			log.Printf("first week for user %d failed: %v", user.ID, err)
			continue
		}
		if ok {
			sent++
		}
	}
	return sent, nil
}

var errFirstWeekClaimed = errors.New("first week step already claimed")

// firstWeekMessage is what a due step says, or kind "skipped" when its rule
// says to send nothing (the row is still written, so it is never retried).
func firstWeekMessage(step string, facts firstWeekFacts, day1Sent bool) (kind, title, body, action string) {
	switch step {
	case models.FirstWeekDay1:
		if facts.entries >= firstWeekLogTarget {
			return firstWeekKindSkipped, "", "", ""
		}
		return firstWeekKindLog, "Log 3 things you spent today",
			"Say it or type it, 10 seconds each. Your first leak shows up on day 3.", firstWeekActionLog
	case models.FirstWeekDay3:
		if facts.entries == 0 && day1Sent {
			return firstWeekKindSkipped, "", "", ""
		}
		if facts.entries < firstWeekLogTarget {
			return firstWeekKindNudge, "Your first leak is almost ready",
				"Log 3 things you spent and Finnri shows where your money goes.", firstWeekActionLog
		}
		if facts.leak == nil {
			// Logged enough, but nothing stands out (one category, say):
			// nothing to say, and "log 3" would be wrong.
			return firstWeekKindSkipped, "", "", ""
		}
		text := facts.leak.PushText
		if text == "" {
			text = facts.leak.Text
		}
		return facts.leak.Kind, "Your first leak is ready",
			"Based on what you logged: " + text + ".", firstWeekActionWeek
	case models.FirstWeekDay7:
		if facts.entries == 0 {
			return firstWeekKindSkipped, "", "", ""
		}
		if facts.spent <= 0 {
			// Only income or transfers logged: "₹0 spent" is no recap.
			return firstWeekKindSkipped, "", "", ""
		}
		spent := rupeesForCopy(moneyFromFloat(facts.spent))
		if kept := firstWeekKept(facts); kept != nil && *kept >= 0 {
			return firstWeekKindRecap, "Your first week with Finnri",
				fmt.Sprintf("%s spent, %s kept so far. See your week.", spent, rupeesForCopy(moneyFromFloat(*kept))), firstWeekActionWeek
		}
		noun := "entries"
		if facts.expenses == 1 {
			noun = "entry"
		}
		return firstWeekKindRecap, "Your first week with Finnri",
			fmt.Sprintf("%s spent across %d %s. See your week.", spent, facts.expenses, noun), firstWeekActionWeek
	}
	return firstWeekKindSkipped, "", "", ""
}

// sendFirstWeekStep sends the user's due step, if any. True when a push went.
func sendFirstWeekStep(user models.User, now time.Time, location *time.Location) (bool, error) {
	day := firstWeekDay(user.CreatedAt, now, location)
	step := firstWeekStepFor(day)
	if step == "" {
		return false, nil
	}
	if step == models.FirstWeekDay1 && now.Sub(user.CreatedAt) < firstWeekDay1MinAge {
		return false, nil
	}
	var existing int64
	database.DB.Model(&models.FirstWeekStep{}).Where("user_id = ? AND step = ?", user.ID, step).Count(&existing)
	if existing > 0 {
		return false, nil
	}
	facts, err := loadFirstWeekFacts(user, now, location)
	if err != nil {
		return false, err
	}
	var day1 models.FirstWeekStep
	day1Sent := database.DB.Where("user_id = ? AND step = ?", user.ID, models.FirstWeekDay1).First(&day1).Error == nil &&
		day1.Kind != firstWeekKindSkipped
	kind, title, body, action := firstWeekMessage(step, facts, day1Sent)

	notificationType := firstWeekNotificationPrefix + step
	// The claim and the notification commit together: a failure or a restart
	// between them can't leave a step claimed but never sent. The push goes
	// after the commit; a push that fails never undoes the notification.
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		row := models.FirstWeekStep{UserID: user.ID, Step: step, Kind: kind, Title: title, Body: body}
		if err := tx.Create(&row).Error; err != nil {
			if isUniqueViolation(err) {
				// The unique (user_id, step) index: another tick got there first.
				return errFirstWeekClaimed
			}
			return err
		}
		if kind == firstWeekKindSkipped {
			return nil
		}
		return tx.Create(&models.Notification{
			UserID: user.ID, Type: notificationType, Title: title, Body: body, ActionURL: action,
		}).Error
	})
	if errors.Is(err, errFirstWeekClaimed) {
		return false, nil
	}
	if err != nil || kind == firstWeekKindSkipped {
		return false, err
	}
	startUserPush(database.DB, user.ID, title, body, map[string]any{"action_url": action, "type": notificationType})
	return true, nil
}
