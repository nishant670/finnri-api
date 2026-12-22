package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// SPL-AUTOREMIND: friendly reminders on day 7, 14 and 28 after a friend has
// owed ₹100+; a friend on Finnri hears from Finnri, otherwise the owner gets a
// nudge to send one.

// reminderDay is 10:30 in the morning in India, n days after 1 Dec 2026.
func reminderDay(n int) time.Time {
	return time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC).AddDate(0, 0, n)
}

func syncRemindersAt(t *testing.T, ownerID uint, now time.Time) int {
	t.Helper()
	sent, err := syncSplitRemindersForOwner(database.DB, ownerID, now, true)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return sent
}

func reminderNotifications(t *testing.T, userID uint, notificationType string) []models.Notification {
	t.Helper()
	var notifications []models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", userID, notificationType).
		Order("id ASC").Find(&notifications).Error; err != nil {
		t.Fatalf("notifications: %v", err)
	}
	return notifications
}

// useReminderClient makes userID's newest app the given platform and build.
// Reminders go only to people on an app that can open them.
func useReminderClient(t *testing.T, userID uint, platform, build string) {
	t.Helper()
	seen := time.Now().Add(24 * time.Hour)
	var newest models.UserClient
	database.DB.Where("user_id = ?", userID).Order("last_seen_at DESC").Limit(1).Find(&newest)
	if newest.ID != 0 && !newest.LastSeenAt.Before(seen) {
		seen = newest.LastSeenAt.Add(time.Minute)
	}
	row := models.UserClient{
		UserID: userID, ClientKey: fmt.Sprintf("test-%s-%s-%d", platform, build, seen.UnixNano()),
		Platform: platform, AppBuild: build, FirstSeenAt: seen, LastSeenAt: seen,
	}
	if err := database.DB.Create(&row).Error; err != nil {
		t.Fatalf("client: %v", err)
	}
}

// onReminderCalendar puts what happens at once after an action (a payment,
// an "I've paid", a Remind) on day 3 of the tests' calendar, not on the real
// clock, which would land anywhere among the stages.
func onReminderCalendar(t *testing.T) {
	t.Helper()
	before := splitReminderNow
	splitReminderNow = func() time.Time { return reminderDay(3) }
	t.Cleanup(func() { splitReminderNow = before })
}

// newReminderShareFixture is the owner of a friend not on Finnri, on 1.10.
func newReminderShareFixture(t *testing.T) shareFixture {
	t.Helper()
	onReminderCalendar(t)
	f := newShareFixture(t)
	useReminderClient(t, f.user.ID, "android", "22")
	return f
}

func reminderSends(t *testing.T, cycleID uint) map[string]string {
	t.Helper()
	var sends []models.SplitReminderSend
	if err := database.DB.Where("cycle_id = ?", cycleID).Find(&sends).Error; err != nil {
		t.Fatalf("sends: %v", err)
	}
	channels := map[string]string{}
	for _, send := range sends {
		channels[send.Stage] = send.Channel
	}
	return channels
}

func reminderCycleFor(t *testing.T, ownerID, friendID uint) (models.SplitReminderCycle, bool) {
	t.Helper()
	var cycle models.SplitReminderCycle
	if err := database.DB.Where("user_id = ? AND friend_id = ?", ownerID, friendID).Limit(1).Find(&cycle).Error; err != nil {
		t.Fatalf("cycle: %v", err)
	}
	return cycle, cycle.ID != 0
}

func TestFriendNotOnFinnriNudgesTheOwnerThreeTimesThenStops(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")

	if sent := syncRemindersAt(t, f.user.ID, reminderDay(0)); sent != 0 {
		t.Fatalf("day 0 sent %d", sent)
	}
	cycle, ok := reminderCycleFor(t, f.user.ID, f.friend.ID)
	if !ok || splitReminderDate(cycle.OwedSince) != "2026-12-01" {
		t.Fatalf("cycle should start on day 0, got %+v", cycle)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(6)); sent != 0 {
		t.Fatalf("day 6 sent %d", sent)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(7)); sent != 1 {
		t.Fatalf("day 7 sent %d, want 1", sent)
	}
	// Every tick of the same day sends nothing more.
	syncRemindersAt(t, f.user.ID, reminderDay(7).Add(15*time.Minute))
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 1 {
		t.Fatalf("%d nudges after day 7", len(nudges))
	}
	if nudges[0].Title != "Rahul's ₹850 has waited a week" ||
		nudges[0].Body != "Finnri has a friendly reminder ready. Tap to send it." {
		t.Fatalf("day 7 copy: %q / %q", nudges[0].Title, nudges[0].Body)
	}
	if nudges[0].ActionURL != fmt.Sprintf("/split/friends/%d/remind", f.friend.ID) {
		t.Fatalf("nudge opens %q", nudges[0].ActionURL)
	}

	syncRemindersAt(t, f.user.ID, reminderDay(14))
	syncRemindersAt(t, f.user.ID, reminderDay(28))
	syncRemindersAt(t, f.user.ID, reminderDay(40))
	syncRemindersAt(t, f.user.ID, reminderDay(90))
	nudges = reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 3 {
		t.Fatalf("%d nudges in all, want 3", len(nudges))
	}
	if nudges[2].Title != "Rahul's ₹850, four weeks on" ||
		!strings.Contains(nudges[2].Body, "Finnri stays quiet about it") {
		t.Fatalf("day 28 copy: %q / %q", nudges[2].Title, nudges[2].Body)
	}
}

func TestRemindersWaitForDaytimeInIndia(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))

	// 21:00 in India on day 7, then 07:00 on day 8: too late, too early.
	evening := time.Date(2026, 12, 8, 15, 30, 0, 0, time.UTC)
	morning := time.Date(2026, 12, 9, 1, 30, 0, 0, time.UTC)
	if syncRemindersAt(t, f.user.ID, evening)+syncRemindersAt(t, f.user.ID, morning) != 0 {
		t.Fatal("a reminder went out outside 10 am to 8 pm")
	}
	if sent := syncRemindersAt(t, f.user.ID, time.Date(2026, 12, 9, 4, 45, 0, 0, time.UTC)); sent != 1 {
		t.Fatalf("10:15 on day 8 sent %d, want the day 7 reminder", sent)
	}
}

func TestSmallBalancesAreNeverReminded(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Chai", "2026-11-30", "99.99")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	if _, ok := reminderCycleFor(t, f.user.ID, f.friend.ID); ok {
		t.Fatal("a cycle opened under ₹100")
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(30)); sent != 0 {
		t.Fatalf("sent %d for ₹99.99", sent)
	}
}

func TestNewExpensesDoNotRestartTheClock(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	f.bill(t, "Movie", "2026-12-05", "300.00")
	syncRemindersAt(t, f.user.ID, reminderDay(5))
	syncRemindersAt(t, f.user.ID, reminderDay(7))
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 1 || !strings.Contains(nudges[0].Title, "₹1,150") {
		t.Fatalf("want one nudge for the whole ₹1,150 on day 7, got %+v", nudges)
	}
}

func TestLateStartSendsOnlyTheStageThatFitsToday(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	// Nothing ran for three weeks (reminders were off, say): day 21 is the
	// day-14 reminder alone, not day 7 and day 14 together.
	database.DB.Model(&models.SplitFriend{}).Where("id = ?", f.friend.ID).Update("auto_remind_off", true)
	syncRemindersAt(t, f.user.ID, reminderDay(10))
	database.DB.Model(&models.SplitFriend{}).Where("id = ?", f.friend.ID).Update("auto_remind_off", false)
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(21)); sent != 1 {
		t.Fatalf("day 21 sent %d", sent)
	}
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 1 || nudges[0].Title != "Rahul's ₹850, two weeks on" {
		t.Fatalf("want only the day 14 nudge, got %+v", nudges)
	}
}

func TestSettlingUpEndsTheCycleAndClearsTheNudge(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	syncRemindersAt(t, f.user.ID, reminderDay(7))

	// Rahul pays ₹800: ₹50 is left, under the floor.
	performJSONRequest[models.SplitSettlement](
		t, f.router, http.MethodPost, "/v1/split/settlements", f.token,
		map[string]any{
			"friend_id": f.friend.ID, "amount": "800.00",
			"direction": settlementDirectionFriendPaidUser, "date": "2026-12-08",
		}, http.StatusCreated,
	)
	if _, ok := reminderCycleFor(t, f.user.ID, f.friend.ID); ok {
		t.Fatal("the cycle outlived the balance")
	}
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 1 || nudges[0].ResolvedAt == nil {
		t.Fatalf("the nudge should be marked done, got %+v", nudges)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 0 {
		t.Fatalf("sent %d after settling", sent)
	}
}

func TestIvePaidHoldsRemindersUntilTheOwnerAnswers(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	link := f.link(t)
	performRawRequest(t, f.router, http.MethodPost, "/v1/split/share/"+link.Token+"/paid", "", nil)

	if sent := syncRemindersAt(t, f.user.ID, reminderDay(7)); sent != 0 {
		t.Fatalf("sent %d while I've paid waits", sent)
	}
	// Day 7 came while it waited: skipped for good, not sent once answered.
	cycle, _ := reminderCycleFor(t, f.user.ID, f.friend.ID)
	if got := reminderSends(t, cycle.ID)[models.SplitReminderDay7]; got != models.SplitReminderSkipped {
		t.Fatalf("day 7 while paused recorded as %q", got)
	}
	var claim models.SplitPaymentClaim
	database.DB.Where("user_id = ?", f.user.ID).First(&claim)
	performRawRequest(t, f.router, http.MethodPost, fmt.Sprintf("/v1/split/payment-claims/%d/dismiss", claim.ID), f.token, nil)
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(8)); sent != 0 {
		t.Fatalf("day 8, just after the claim was dismissed, sent %d (day 7 again)", sent)
	}
	// Dismissed, and ₹850 is still open: the next stage goes out.
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 after a dismissed claim sent %d", sent)
	}
}

func TestRemindByHandCountsForTheNextThreeDays(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))

	// Asking for the link is not a Remind: the share sheet may be closed.
	f.link(t)
	if cycle, _ := reminderCycleFor(t, f.user.ID, f.friend.ID); cycle.ManualRemindedAt != nil {
		t.Fatal("making the private link was counted as a Remind")
	}
	// The app says so once the share sheet comes back shared.
	if response := performRawRequest(t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/split/friends/%d/reminded", f.friend.ID), f.token, nil); response.Code != http.StatusNoContent {
		t.Fatalf("reminded: %d %s", response.Code, response.Body.String())
	}
	if cycle, _ := reminderCycleFor(t, f.user.ID, f.friend.ID); cycle.ManualRemindedAt == nil {
		t.Fatal("Remind was not noted on the cycle")
	}

	if err := recordSplitManualRemind(database.DB, f.user.ID, f.friend, reminderDay(5)); err != nil {
		t.Fatalf("remind: %v", err)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(7)); sent != 0 {
		t.Fatalf("day 7 sent %d two days after a Remind by hand", sent)
	}
	var covered int64
	database.DB.Model(&models.SplitReminderSend{}).
		Where("stage = ? AND channel = ?", models.SplitReminderDay7, models.SplitReminderManual).Count(&covered)
	if covered != 1 {
		t.Fatalf("day 7 should be recorded as covered by hand, got %d", covered)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 sent %d", sent)
	}
}

func TestOwnerCanTurnRemindersOffForAFriend(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	syncRemindersAt(t, f.user.ID, reminderDay(7))

	path := fmt.Sprintf("/v1/split/friends/%d/reminders", f.friend.ID)
	settings := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet, path, f.token, nil, http.StatusOK)
	if !settings.AutoRemind || settings.OnFinnri || settings.RemindersToMe != nil {
		t.Fatalf("defaults: %+v", settings)
	}
	settings = performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.token,
		map[string]any{"auto_remind": false}, http.StatusOK)
	if settings.AutoRemind {
		t.Fatal("still on after turning it off")
	}
	if nudge := reminderNotifications(t, f.user.ID, splitReminderNudgeType)[0]; nudge.ResolvedAt == nil {
		t.Fatal("turning it off should clear the nudge")
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 0 {
		t.Fatalf("sent %d with reminders off", sent)
	}
	// Not on Finnri: there is nobody to stop reminding the owner.
	if response := performRawRequest(t, f.router, http.MethodPut, path, f.token,
		strings.NewReader(`{"reminders_to_me":false}`)); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reminders_to_me for a friend not on Finnri: %d", response.Code)
	}
	// Someone else's friend is not theirs to change.
	_, strangerToken := createPaidBillingTestUserSession(t)
	if response := performRawRequest(t, f.router, http.MethodPut, path, strangerToken,
		strings.NewReader(`{"auto_remind":true}`)); response.Code != http.StatusNotFound {
		t.Fatalf("a stranger changed the switch: %d", response.Code)
	}
}

// linkedReminderFixture: the owner splits ₹600 of rent with a member who is on
// Finnri.
type linkedReminderFixture struct {
	router                      *gin.Engine
	ownerToken, memberToken     string
	ownerID, memberID           uint
	ownerRow, memberRowForOwner uint
}

func newLinkedReminderFixture(t *testing.T) linkedReminderFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	router := smokeRouter(t)
	ownerToken, memberToken, ownerFriendForMember, group := joinedSplitGroup(t)
	memberRow := memberRowForOwner(t, router, memberToken, group.ID)
	var friend models.SplitFriend
	database.DB.First(&friend, ownerFriendForMember.ID)
	if friend.LinkedUserID == nil {
		t.Fatal("the member's row is not linked to her account")
	}
	database.DB.Model(&models.User{}).Where("id = ?", friend.UserID).Update("username", "Nishant Munjal")
	database.DB.Model(&models.SplitFriend{}).Where("id = ?", memberRow).Update("name", "Nishant Munjal")
	performJSONRequest[models.SplitBill](
		t, router, http.MethodPost, "/v1/split/bills", ownerToken,
		map[string]any{
			"title": "Rent", "total_amount": "1000.00", "currency": "INR",
			"date": "2026-11-30", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": ownerFriendForMember.ID, "share_amount": "600.00",
				"direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)
	onReminderCalendar(t)
	useReminderClient(t, friend.UserID, "android", "22")
	useReminderClient(t, *friend.LinkedUserID, "android", "22")
	return linkedReminderFixture{
		router: router, ownerToken: ownerToken, memberToken: memberToken,
		ownerID: friend.UserID, memberID: *friend.LinkedUserID,
		ownerRow: friend.ID, memberRowForOwner: memberRow,
	}
}

func TestFriendOnFinnriIsRemindedByFinnri(t *testing.T) {
	f := newLinkedReminderFixture(t)
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(7)); sent != 1 {
		t.Fatalf("day 7 sent %d", sent)
	}
	if nudges := reminderNotifications(t, f.ownerID, splitReminderNudgeType); len(nudges) != 0 {
		t.Fatalf("the owner was nudged about a friend Finnri can reach: %+v", nudges)
	}
	reminders := reminderNotifications(t, f.memberID, splitReminderFriendlyType)
	if len(reminders) != 1 {
		t.Fatalf("%d reminders to the friend", len(reminders))
	}
	got := reminders[0]
	if got.Title != "Splits with Nishant" ||
		got.Body != "₹600 from your shared expenses is still open. Settle up whenever it suits you." {
		t.Fatalf("day 7 copy: %q / %q", got.Title, got.Body)
	}
	if got.ActionURL != fmt.Sprintf("/split/friends/%d", f.memberRowForOwner) {
		t.Fatalf("reminder opens %q", got.ActionURL)
	}
	for _, word := range []string{"owe", "overdue", "due"} {
		if strings.Contains(strings.ToLower(got.Title+" "+got.Body), word) {
			t.Fatalf("reminder says %q: %q / %q", word, got.Title, got.Body)
		}
	}
}

func TestFriendCanStopRemindersAndTheOwnerIsNotTold(t *testing.T) {
	f := newLinkedReminderFixture(t)
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	syncRemindersAt(t, f.ownerID, reminderDay(7))

	path := fmt.Sprintf("/v1/split/friends/%d/reminders", f.memberRowForOwner)
	settings := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet, path, f.memberToken, nil, http.StatusOK)
	if !settings.OnFinnri || settings.RemindersToMe == nil || !*settings.RemindersToMe {
		t.Fatalf("friend's defaults: %+v", settings)
	}
	settings = performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.memberToken,
		map[string]any{"reminders_to_me": false}, http.StatusOK)
	if settings.RemindersToMe == nil || *settings.RemindersToMe {
		t.Fatalf("still on: %+v", settings)
	}
	if reminder := reminderNotifications(t, f.memberID, splitReminderFriendlyType)[0]; reminder.ResolvedAt == nil {
		t.Fatal("the reminder she already had should be cleared")
	}
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(14)) + syncRemindersAt(t, f.ownerID, reminderDay(28)); sent != 0 {
		t.Fatalf("sent %d after she turned reminders off", sent)
	}
	// Nothing tells the owner, and their switch still reads on.
	var toOwner int64
	database.DB.Model(&models.Notification{}).Where("user_id = ? AND type LIKE ?", f.ownerID, "split.reminder.%").Count(&toOwner)
	if toOwner != 0 {
		t.Fatalf("the owner got %d reminder notifications", toOwner)
	}
	owner := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet,
		fmt.Sprintf("/v1/split/friends/%d/reminders", f.ownerRow), f.ownerToken, nil, http.StatusOK)
	if !owner.AutoRemind {
		t.Fatalf("owner's settings changed: %+v", owner)
	}
}

func TestFriendsRecordedPaymentClearsTheReminderAtOnce(t *testing.T) {
	f := newLinkedReminderFixture(t)
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	syncRemindersAt(t, f.ownerID, reminderDay(7))

	// She says she paid ₹600; it waits for the owner's OK.
	settlement := performJSONRequest[models.SplitSettlement](
		t, f.router, http.MethodPost, "/v1/split/settlements", f.memberToken,
		map[string]any{
			"friend_id": f.memberRowForOwner, "amount": "600.00",
			"direction": settlementDirectionUserPaidFriend, "date": "2026-12-08",
		}, http.StatusCreated,
	)
	if settlement.Status != models.SplitSettlementPending {
		t.Fatalf("want a pending claim, got %q", settlement.Status)
	}
	if reminder := reminderNotifications(t, f.memberID, splitReminderFriendlyType)[0]; reminder.ResolvedAt == nil {
		t.Fatal("her reminder still asks after she said she paid")
	}
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(14)); sent != 0 {
		t.Fatalf("sent %d while her payment waits", sent)
	}
}

func TestRemindStageCopyNeverSaysOwe(t *testing.T) {
	for _, stage := range models.SplitReminderStages {
		for _, pair := range [][2]string{
			func() [2]string { a, b := splitReminderFriendCopy(stage, "Nishant", "₹850"); return [2]string{a, b} }(),
			func() [2]string { a, b := splitReminderNudgeCopy(stage, "Priya", "₹850"); return [2]string{a, b} }(),
		} {
			text := strings.ToLower(pair[0] + " " + pair[1])
			for _, word := range []string{"owe", "overdue", "late", "due"} {
				if strings.Contains(text, word) {
					t.Errorf("%s copy says %q: %q", stage, word, text)
				}
			}
		}
	}
}

// A Friend's EMI group has monthly reminders of its own; its balance is not
// counted again here.
func TestFriendsEMIGroupIsLeftToTheEMIReminders(t *testing.T) {
	f := newReminderShareFixture(t)
	group := performJSONRequest[models.SplitGroup](
		t, f.router, http.MethodPost, "/v1/split/groups", f.token,
		map[string]any{"name": "Phone EMI", "friend_ids": []uint{f.friend.ID}}, http.StatusCreated,
	)
	performJSONRequest[models.SplitBill](
		t, f.router, http.MethodPost, "/v1/split/bills", f.token,
		map[string]any{
			"title": "EMI 1 of 6", "total_amount": "5000.00", "currency": "INR",
			"date": "2026-11-30", "group_id": group.ID,
			"participants": []map[string]any{{
				"friend_id": f.friend.ID, "share_amount": "5000.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)
	if err := database.DB.Create(&models.EMIPlanPayer{
		PlanID: 1, UserID: f.user.ID, FriendID: f.friend.ID, GroupID: group.ID,
		MonthlyAmount: 500000, PayByDay: 5, Status: models.EMIPayerAccepted,
	}).Error; err != nil {
		t.Fatalf("payer: %v", err)
	}
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	if _, ok := reminderCycleFor(t, f.user.ID, f.friend.ID); ok {
		t.Fatal("an EMI balance opened a split reminder cycle")
	}

	// An ordinary dinner on top is reminded on its own.
	f.bill(t, "Dinner", "2026-12-01", "400.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	syncRemindersAt(t, f.user.ID, reminderDay(7))
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 1 || nudges[0].Title != "Rahul's ₹400 has waited a week" {
		t.Fatalf("want one nudge for the ₹400 dinner, got %+v", nudges)
	}
}
