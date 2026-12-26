package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// B3, the first-week ritual: finnri/docs/first-week/PLAN_2026-12-09.md, W1–W5.

var ist = time.FixedZone("IST", 5*3600+1800)

// signedUp is 1 Dec 2026, 10:00 IST; FIRST_WEEK_SINCE is the day before.
var signedUp = time.Date(2026, 12, 1, 10, 0, 0, 0, ist)

func firstWeekConfig() *config.Config {
	return &config.Config{TZDefault: "Asia/Kolkata", FirstWeekSince: signedUp.Add(-24 * time.Hour)}
}

var firstWeekUserSeq int

// newFirstWeekUser is a guest made at signedUp. Several per test, so each
// gets its own uuid and username.
func newFirstWeekUser(t *testing.T) models.User {
	t.Helper()
	firstWeekUserSeq++
	name := fmt.Sprintf("%s_%d", t.Name(), firstWeekUserSeq)
	user := models.User{UUID: name, Username: name, IsGuest: true}
	if err := database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("created_at", signedUp)
	database.DB.First(&user, user.ID)
	return user
}

func logExpense(t *testing.T, userID uint, category, date, amount string) {
	t.Helper()
	createBudgetTestEntry(t, userID, category, date, amount)
}

func logIncome(t *testing.T, userID uint, date, amount string) {
	t.Helper()
	entry := models.Entry{UserID: userID, Title: "Salary", Type: "income", Amount: testMoney(amount),
		Currency: "INR", Source: "manual", Mode: "UPI", Category: "Salary", Date: date}
	if err := database.DB.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
}

// at is a moment on day n of the first week, at the given IST hour.
func at(day, hour int) time.Time {
	return time.Date(2026, 12, day, hour, 30, 0, 0, ist)
}

func firstWeekNotifications(t *testing.T, userID uint) []models.Notification {
	t.Helper()
	var rows []models.Notification
	database.DB.Where("user_id = ? AND type LIKE ?", userID, firstWeekNotificationPrefix+"%").Order("id").Find(&rows)
	return rows
}

func TestFirstWeekDayCountsCalendarDays(t *testing.T) {
	cases := map[time.Time]int{
		signedUp: 1,
		time.Date(2026, 12, 1, 23, 59, 0, 0, ist): 1,
		time.Date(2026, 12, 2, 0, 1, 0, 0, ist):   2,
		at(3, 20):                                 3,
		at(7, 21):                                 7,
	}
	for now, want := range cases {
		if got := firstWeekDay(signedUp, now, ist); got != want {
			t.Errorf("day at %s = %d, want %d", now, got, want)
		}
	}
}

func TestFirstWeekOnlyForNewAccountsNotSwitchedOff(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)
	if !firstWeekEligible(cfg, user) {
		t.Fatal("a new account is not eligible")
	}
	if firstWeekEligible(&config.Config{FirstWeekSince: signedUp.Add(time.Hour)}, user) {
		t.Fatal("W4: an account made before FIRST_WEEK_SINCE got the ritual")
	}
	if firstWeekEligible(&config.Config{}, user) {
		t.Fatal("FIRST_WEEK_SINCE unset should turn it off")
	}
	user.FirstWeekOff = true
	if firstWeekEligible(cfg, user) {
		t.Fatal("the Profile switch didn't turn it off")
	}
}

func TestDay1PushAsksForThreeAndIsSentOnce(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)

	// Before 8 pm: nothing.
	if sent, _ := runFirstWeekOnce(cfg, at(1, 19), ist); sent != 0 {
		t.Fatal("pushed before 8 pm")
	}
	if sent, err := runFirstWeekOnce(cfg, at(1, 20), ist); err != nil || sent != 1 {
		t.Fatalf("day 1 push: sent %d, err %v", sent, err)
	}
	runFirstWeekOnce(cfg, at(1, 21), ist)
	rows := firstWeekNotifications(t, user.ID)
	if len(rows) != 1 || rows[0].Type != "first_week.day1" || rows[0].Title != "Log 3 things you spent today" || rows[0].ActionURL != firstWeekActionLog {
		t.Fatalf("day 1 notifications: %+v", rows)
	}
	if pushChannelFor(map[string]any{"type": rows[0].Type}) != pushChannelTips {
		t.Fatal("first-week pushes must use the tips channel")
	}
}

func TestDay1IsSkippedWhenThreeAreLoggedOrTheAccountIsMinutesOld(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)
	for _, amount := range []string{"100", "200", "300"} {
		logExpense(t, user.ID, "Food", "2026-12-01", amount)
	}
	runFirstWeekOnce(cfg, at(1, 20), ist)
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatalf("pushed although 3 were logged: %+v", rows)
	}

	late := newFirstWeekUser(t)
	database.DB.Model(&models.User{}).Where("id = ?", late.ID).Update("created_at", at(1, 20).Add(-10*time.Minute))
	runFirstWeekOnce(cfg, at(1, 20), ist)
	if rows := firstWeekNotifications(t, late.ID); len(rows) != 0 {
		t.Fatal("told to log 3 minutes after signing up")
	}
}

func TestDay3PicksTheBiggestLeak(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)
	logExpense(t, user.ID, "Food", "2026-12-01", "900")
	logExpense(t, user.ID, "Food", "2026-12-02", "600")
	logExpense(t, user.ID, "Transport", "2026-12-02", "500")

	facts, err := loadFirstWeekFacts(user, at(3, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.leak == nil || facts.leak.Kind != firstWeekLeakCategory || facts.leak.Text != "Food is 75% of your spending" {
		t.Fatalf("category leak: %+v", facts.leak)
	}

	// A friend owing ₹2,500 is the bigger leak.
	friend := models.SplitFriend{UserID: user.ID, Name: "Rahul Sharma"}
	database.DB.Create(&friend)
	bill := models.SplitBill{UserID: user.ID, Title: "Goa", TotalAmount: testMoney("5000"), Currency: "INR", Date: "2026-12-02"}
	database.DB.Create(&bill)
	database.DB.Create(&models.SplitParticipant{UserID: user.ID, BillID: bill.ID, FriendID: friend.ID,
		ShareAmount: testMoney("2500"), Direction: splitDirectionFriendOwesUser})

	runFirstWeekOnce(cfg, at(3, 20), ist)
	rows := firstWeekNotifications(t, user.ID)
	if len(rows) != 1 || rows[0].Type != "first_week.day3" || rows[0].ActionURL != firstWeekActionWeek {
		t.Fatalf("day 3: %+v", rows)
	}
	// The lock screen never names the friend; the in-app card does.
	if rows[0].Body != "Based on what you logged: A friend owes you ₹2,500." {
		t.Fatalf("day 3 body %q", rows[0].Body)
	}
}

func TestDay3NudgesOrStaysQuiet(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()

	// One entry: the nudge.
	few := newFirstWeekUser(t)
	logExpense(t, few.ID, "Food", "2026-12-02", "150")
	runFirstWeekOnce(cfg, at(3, 20), ist)
	if rows := firstWeekNotifications(t, few.ID); len(rows) != 1 || rows[0].Title != "Your first leak is almost ready" {
		t.Fatalf("nudge: %+v", rows)
	}

	// Nothing logged and day 1 already asked: quiet.
	silent := newFirstWeekUser(t)
	runFirstWeekOnce(cfg, at(1, 20), ist)
	runFirstWeekOnce(cfg, at(3, 20), ist)
	rows := firstWeekNotifications(t, silent.ID)
	if len(rows) != 1 || rows[0].Type != "first_week.day1" {
		t.Fatalf("an ignored day 1 still got a day 3 push: %+v", rows)
	}
}

func TestDay7RecapWithAndWithoutIncome(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()

	noIncome := newFirstWeekUser(t)
	logExpense(t, noIncome.ID, "Food", "2026-12-02", "1200")
	logExpense(t, noIncome.ID, "Food", "2026-12-04", "400")
	runFirstWeekOnce(cfg, at(7, 20), ist)
	rows := firstWeekNotifications(t, noIncome.ID)
	if len(rows) != 1 || rows[0].Body != "₹1,600 spent across 2 entries. See your week." {
		t.Fatalf("day 7 without income: %+v", rows)
	}

	salaried := newFirstWeekUser(t)
	logExpense(t, salaried.ID, "Food", "2026-12-02", "12400")
	logIncome(t, salaried.ID, "2026-12-01", "15500")
	runFirstWeekOnce(cfg, at(7, 20), ist)
	rows = firstWeekNotifications(t, salaried.ID)
	if len(rows) != 1 || rows[0].Title != "Your first week with Finnri" || rows[0].Body != "₹12,400 spent, ₹3,100 kept so far. See your week." {
		t.Fatalf("day 7 with income: %+v", rows)
	}

	nothing := newFirstWeekUser(t)
	runFirstWeekOnce(cfg, at(7, 20), ist)
	if rows := firstWeekNotifications(t, nothing.ID); len(rows) != 0 {
		t.Fatal("a recap for an empty week")
	}
}

func TestNoPushesOnOtherDaysOrWhenSwitchedOff(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)
	logExpense(t, user.ID, "Food", "2026-12-02", "500")
	for _, day := range []int{2, 4, 5, 6, 8, 9} {
		runFirstWeekOnce(cfg, at(day, 20), ist)
	}
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatalf("pushed on a non-step day: %+v", rows)
	}
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("first_week_off", true)
	runFirstWeekOnce(cfg, at(3, 20), ist)
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatal("pushed after the switch was turned off")
	}
}

func TestFirstWeekEndpointAndSwitch(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, func(_ *Server, cfg *config.Config) {
		cfg.FirstWeekSince = time.Now().Add(-time.Hour)
	})
	_, token := createPaidBillingTestUserSession(t)

	state := performJSONRequest[firstWeekResponse](t, router, http.MethodGet, "/v1/first-week?tz=Asia/Kolkata", token, nil, http.StatusOK)
	if !state.Active || state.Day != 1 || state.Step != models.FirstWeekDay1 || state.Target != 3 {
		t.Fatalf("new account: %+v", state)
	}

	off := performJSONRequest[map[string]bool](t, router, http.MethodPut, "/v1/user/first-week", token, map[string]any{"off": true}, http.StatusOK)
	if !off["off"] {
		t.Fatal("switch not saved")
	}
	state = performJSONRequest[firstWeekResponse](t, router, http.MethodGet, "/v1/first-week", token, nil, http.StatusOK)
	if state.Active || !state.Off {
		t.Fatalf("after switching off: %+v", state)
	}
	if response := performRawRequest(t, router, http.MethodPut, "/v1/user/first-week", token, strings.NewReader(`{}`)); response.Code != http.StatusBadRequest {
		t.Fatalf("missing off: %d", response.Code)
	}
}

func TestFirstWeekEndpointShowsTheRecapOnDay7(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, func(_ *Server, cfg *config.Config) {
		cfg.FirstWeekSince = time.Now().Add(-30 * 24 * time.Hour)
	})
	user, token := createPaidBillingTestUserSession(t)
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("created_at", time.Now().Add(-6*24*time.Hour))
	logExpense(t, user.ID, "Food", time.Now().In(ist).AddDate(0, 0, -2).Format("2006-01-02"), "800")

	state := performJSONRequest[firstWeekResponse](t, router, http.MethodGet, "/v1/first-week?tz=Asia/Kolkata", token, nil, http.StatusOK)
	if state.Step != models.FirstWeekDay7 || state.Recap == nil || state.Recap.Spent != 800 || state.Recap.Kept != nil || state.Recap.TopCategory != "Food" {
		t.Fatalf("day 7 state: %+v recap %+v", state, state.Recap)
	}
}

func TestFirstWeekStepsAreTheCheckList(t *testing.T) {
	if strings.Join(models.FirstWeekSteps, ",") != "day1,day3,day7" {
		t.Fatalf("steps %v", models.FirstWeekSteps)
	}
}

func TestNoLeakBeforeThreeEntriesOrFromOneCategory(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	logExpense(t, user.ID, "Food", "2026-12-02", "200")
	logExpense(t, user.ID, "Food", "2026-12-02", "300")
	logExpense(t, user.ID, "Food", "2026-12-03", "100")
	facts, err := loadFirstWeekFacts(user, at(3, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.leak != nil {
		t.Fatalf("one category, 100%% of spending, reported as a leak: %+v", facts.leak)
	}
}

func TestFirstWeekEndpointHasNoLeakUnderThreeEntries(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, func(_ *Server, cfg *config.Config) {
		cfg.FirstWeekSince = time.Now().Add(-30 * 24 * time.Hour)
	})
	user, token := createPaidBillingTestUserSession(t)
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("created_at", time.Now().Add(-2*24*time.Hour))
	today := time.Now().In(ist).Format("2006-01-02")
	logExpense(t, user.ID, "Food", today, "200")
	logExpense(t, user.ID, "Transport", today, "100")

	state := performJSONRequest[firstWeekResponse](t, router, http.MethodGet, "/v1/first-week?tz=Asia/Kolkata", token, nil, http.StatusOK)
	if state.Step != models.FirstWeekDay3 || state.Leak != nil || state.Entries != 2 {
		t.Fatalf("day 3 with 2 entries: %+v", state)
	}
}

func TestBackdatedImportsDontCountAsLogging(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	for _, amount := range []string{"100", "200", "300", "400"} {
		// Last month's statement, imported on day 1.
		entry := models.Entry{UserID: user.ID, Title: "Bills", Type: "expense", Amount: testMoney(amount),
			Currency: "INR", Source: models.EntrySourceStatement, Mode: "Credit Card", Category: "Bills", Date: "2026-11-15"}
		if err := database.DB.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
	facts, err := loadFirstWeekFacts(user, at(1, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.entries != 0 {
		t.Fatalf("a statement import counted as %d entries logged", facts.entries)
	}
}

func TestLastNightsDinnerCountsAsLogging(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	// Signed up at 10 am on 1 Dec; logs three things from 30 Nov.
	logExpense(t, user.ID, "Food", "2026-11-30", "400")
	logExpense(t, user.ID, "Transport", "2026-11-30", "150")
	logExpense(t, user.ID, "Food", "2026-11-30", "250")
	facts, err := loadFirstWeekFacts(user, at(1, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.entries != 3 || facts.spent != 800 {
		t.Fatalf("backdated manual entries: %d entries, spent %v", facts.entries, facts.spent)
	}
	runFirstWeekOnce(firstWeekConfig(), at(1, 20), ist)
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatalf("told to log 3 after logging 3: %+v", rows)
	}
}

func TestDay3StaysQuietWhenThreeAreLoggedButNothingStandsOut(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	for _, amount := range []string{"100", "200", "300"} {
		logExpense(t, user.ID, "Food", "2026-12-02", amount)
	}
	runFirstWeekOnce(firstWeekConfig(), at(3, 20), ist)
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatalf("a 'log 3' nudge after 3 were logged: %+v", rows)
	}
}

func TestFirstWeekEventsAreAllowed(t *testing.T) {
	for _, name := range []string{"first_week_step_shown", "first_week_step_tapped"} {
		found := false
		for _, allowed := range productEventNames {
			if allowed == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s is not an allowed product event", name)
		}
	}
}

func TestPushesStopAtTenAtNight(t *testing.T) {
	useSmokeDatabase(t)
	cfg := firstWeekConfig()
	user := newFirstWeekUser(t)
	for _, hour := range []int{0, 9, 19, 22, 23} {
		if sent, _ := runFirstWeekOnce(cfg, at(1, hour), ist); sent != 0 {
			t.Fatalf("pushed at %d:30", hour)
		}
	}
	// 8:30 and 9:30 pm are the window; the step was not used up outside it.
	if sent, _ := runFirstWeekOnce(cfg, at(1, 21), ist); sent != 1 {
		t.Fatal("no push at 9:30 pm")
	}
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 1 {
		t.Fatalf("notifications: %+v", rows)
	}
}

func TestRentHospitalAndMiscAreNeverALeak(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	logExpense(t, user.ID, "Bills", "2026-12-01", "18000")
	logExpense(t, user.ID, "Health", "2026-12-02", "9000")
	logExpense(t, user.ID, "Misc", "2026-12-02", "2000")
	facts, err := loadFirstWeekFacts(user, at(3, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.leak != nil {
		t.Fatalf("called a leak: %+v", facts.leak)
	}
	// The biggest category that can be one is named, with its true share.
	logExpense(t, user.ID, "Food & Drinks", "2026-12-03", "1000")
	if facts, _ = loadFirstWeekFacts(user, at(3, 20), ist); facts.leak != nil {
		t.Fatalf("3%% of the spending called a leak: %+v", facts.leak)
	}
	logExpense(t, user.ID, "Food & Drinks", "2026-12-03", "9000")
	facts, err = loadFirstWeekFacts(user, at(3, 20), ist)
	if err != nil {
		t.Fatal(err)
	}
	if facts.leak == nil || facts.leak.Text != "Food & Drinks is 26% of your spending" {
		t.Fatalf("leak: %+v", facts.leak)
	}
}

func TestNoRecapPushWhenNothingWasSpent(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	logIncome(t, user.ID, "2026-12-01", "50000")
	runFirstWeekOnce(firstWeekConfig(), at(7, 20), ist)
	if rows := firstWeekNotifications(t, user.ID); len(rows) != 0 {
		t.Fatalf("a recap of ₹0 spent: %+v", rows)
	}
}

func TestNoRecapCardForAnEmptyWeek(t *testing.T) {
	useSmokeDatabase(t)
	router := smokeRouter(t, func(_ *Server, cfg *config.Config) {
		cfg.FirstWeekSince = time.Now().Add(-30 * 24 * time.Hour)
	})
	user, token := createPaidBillingTestUserSession(t)
	database.DB.Model(&models.User{}).Where("id = ?", user.ID).Update("created_at", time.Now().Add(-6*24*time.Hour))
	state := performJSONRequest[firstWeekResponse](t, router, http.MethodGet, "/v1/first-week?tz=Asia/Kolkata", token, nil, http.StatusOK)
	if state.Step != "" || state.Recap != nil {
		t.Fatalf("a recap card for a week with nothing logged: %+v", state)
	}
}

func TestMonthlyRentIsNeverALeak(t *testing.T) {
	useSmokeDatabase(t)
	// Rent under its own category, and rent filed under another one.
	for _, category := range []string{"Rent", "Home"} {
		user := newFirstWeekUser(t)
		for _, date := range []string{"2026-11-02", "2026-12-02"} {
			entry := models.Entry{UserID: user.ID, Title: "Rent", Merchant: "Rent", Type: "expense", Amount: testMoney("18000"),
				Currency: "INR", Mode: "UPI", Category: category, Date: date}
			if err := database.DB.Create(&entry).Error; err != nil {
				t.Fatal(err)
			}
		}
		logExpense(t, user.ID, "Food", "2026-12-01", "300")
		logExpense(t, user.ID, "Food", "2026-12-02", "200")
		facts, err := loadFirstWeekFacts(user, at(3, 20), ist)
		if err != nil {
			t.Fatal(err)
		}
		if facts.leak != nil && facts.leak.Kind == firstWeekLeakSubscription {
			t.Fatalf("rent filed under %s called a leak: %+v", category, facts.leak)
		}
	}
}

func TestDay7CountsTheEntriesBehindTheTotal(t *testing.T) {
	useSmokeDatabase(t)
	user := newFirstWeekUser(t)
	logExpense(t, user.ID, "Food", "2026-12-02", "300")
	for range 5 {
		entry := models.Entry{UserID: user.ID, Title: "Card", Type: "expense", Amount: testMoney("8000"),
			Currency: "INR", Source: models.EntrySourceStatement, Mode: "Credit Card", Category: "Shopping", Date: "2026-12-03"}
		if err := database.DB.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
	runFirstWeekOnce(firstWeekConfig(), at(7, 20), ist)
	rows := firstWeekNotifications(t, user.ID)
	if len(rows) != 1 || rows[0].Body != "₹40,300 spent across 6 entries. See your week." {
		t.Fatalf("day 7 with an import: %+v", rows)
	}
}
