package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Review fixes for SPL-AUTOREMIND before release 1.10.

// One current item: day 14 marks day 7 done, in Needs you and in the
// friend's inbox.
func TestALaterReminderReplacesTheEarlierOne(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	syncRemindersAt(t, f.user.ID, reminderDay(7))
	syncRemindersAt(t, f.user.ID, reminderDay(14))
	nudges := reminderNotifications(t, f.user.ID, splitReminderNudgeType)
	if len(nudges) != 2 || nudges[0].ResolvedAt == nil || nudges[1].ResolvedAt != nil {
		t.Fatalf("want day 7 done and day 14 showing, got %+v", nudges)
	}

	linked := newLinkedReminderFixture(t)
	syncRemindersAt(t, linked.ownerID, reminderDay(0))
	syncRemindersAt(t, linked.ownerID, reminderDay(7))
	syncRemindersAt(t, linked.ownerID, reminderDay(14))
	reminders := reminderNotifications(t, linked.memberID, splitReminderFriendlyType)
	if len(reminders) != 2 || reminders[0].ResolvedAt == nil || reminders[1].ResolvedAt != nil {
		t.Fatalf("want the friend's day 7 done and day 14 showing, got %+v", reminders)
	}
}

// Play builds before 1.10 have no switch and can't open the nudge: nothing
// goes to them, and what came due meanwhile is not sent on update.
func TestOldAppBuildsGetNoRemindersAndNoBurstOnUpdate(t *testing.T) {
	onReminderCalendar(t)
	f := newShareFixture(t)
	useReminderClient(t, f.user.ID, "android", "21")
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(7)); sent != 0 {
		t.Fatalf("build 21 got %d nudges", sent)
	}
	cycle, _ := reminderCycleFor(t, f.user.ID, f.friend.ID)
	if got := reminderSends(t, cycle.ID)[models.SplitReminderDay7]; got != models.SplitReminderSkipped {
		t.Fatalf("day 7 for build 21 recorded as %q", got)
	}
	// They update on day 10: day 7 stays skipped, day 14 is the next.
	useReminderClient(t, f.user.ID, "android", "22")
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(10)); sent != 0 {
		t.Fatalf("updating sent %d at once", sent)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 after updating sent %d", sent)
	}

	// The website counts; an app too old to say its build doesn't.
	for _, client := range []struct {
		platform, build string
		ready           bool
	}{{"web", "", true}, {"android", "", false}, {"android", "abc", false}, {"ios", "40", false}, {"unknown", "", false}, {"android", "23", true}} {
		g := newShareFixture(t)
		useReminderClient(t, g.user.ID, client.platform, client.build)
		if ready, err := splitReminderClientReady(database.DB, g.user.ID); err != nil || ready != client.ready {
			t.Errorf("%s %q: ready=%v err=%v, want %v", client.platform, client.build, ready, err, client.ready)
		}
	}
	if ready, _ := splitReminderClientReady(database.DB, 999999); ready {
		t.Error("somebody with no client at all is ready")
	}
}

func TestFriendOnAnOldBuildIsSkippedNotSwappedForANudge(t *testing.T) {
	f := newLinkedReminderFixture(t)
	useReminderClient(t, f.memberID, "android", "20")
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(7)); sent != 0 {
		t.Fatalf("sent %d to a friend on build 20", sent)
	}
	if got := len(reminderNotifications(t, f.ownerID, splitReminderNudgeType)); got != 0 {
		t.Fatalf("owner nudged %d times", got)
	}
}

// The friend is on 1.10 but the owner is not: the owner has no switch to stop
// reminders going out in their name, so none go (1.10 re-review S1).
func TestOwnerOnAnOldBuildSendsNoRemindersInTheirName(t *testing.T) {
	f := newLinkedReminderFixture(t)
	useReminderClient(t, f.ownerID, "android", "21")
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(7)); sent != 0 {
		t.Fatalf("sent %d for an owner on build 21", sent)
	}
	if got := len(reminderNotifications(t, f.memberID, splitReminderFriendlyType)); got != 0 {
		t.Fatalf("the friend got %d reminders in an old-build owner's name", got)
	}
	// Once the owner updates, the next stage goes out as usual.
	useReminderClient(t, f.ownerID, "android", "22")
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 after the owner updated sent %d", sent)
	}
}

// Off, then on again: what came due while off is not sent on resume.
func TestStagesThatCameDueWhileOffAreNotSentOnResume(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	syncRemindersAt(t, f.user.ID, reminderDay(0))
	path := fmt.Sprintf("/v1/split/friends/%d/reminders", f.friend.ID)
	performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.token, map[string]any{"auto_remind": false}, http.StatusOK)
	syncRemindersAt(t, f.user.ID, reminderDay(7))
	performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.token, map[string]any{"auto_remind": true}, http.StatusOK)
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(9)); sent != 0 {
		t.Fatalf("turning reminders back on sent day 7 late (%d)", sent)
	}
	if sent := syncRemindersAt(t, f.user.ID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 sent %d", sent)
	}

	// The friend's switch the same way.
	linked := newLinkedReminderFixture(t)
	syncRemindersAt(t, linked.ownerID, reminderDay(0))
	friendPath := fmt.Sprintf("/v1/split/friends/%d/reminders", linked.memberRowForOwner)
	performJSONRequest[splitReminderSettings](t, linked.router, http.MethodPut, friendPath, linked.memberToken, map[string]any{"reminders_to_me": false}, http.StatusOK)
	syncRemindersAt(t, linked.ownerID, reminderDay(7))
	performJSONRequest[splitReminderSettings](t, linked.router, http.MethodPut, friendPath, linked.memberToken, map[string]any{"reminders_to_me": true}, http.StatusOK)
	if sent := syncRemindersAt(t, linked.ownerID, reminderDay(8)); sent != 0 {
		t.Fatalf("the friend turning reminders back on sent day 7 late (%d)", sent)
	}
}

// A friend on Finnri with no live row for the owner has no switch to stop a
// reminder: the owner is nudged instead. When they come back (or join) and a
// reminder reaches them, the owner's nudges are done.
func TestFriendWithNoRowForTheOwnerFallsBackToTheNudge(t *testing.T) {
	f := newLinkedReminderFixture(t)
	database.DB.Model(&models.SplitFriend{}).Where("id = ?", f.memberRowForOwner).Update("archived", true)
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(7)); sent != 1 {
		t.Fatalf("day 7 sent %d", sent)
	}
	if got := len(reminderNotifications(t, f.memberID, splitReminderFriendlyType)); got != 0 {
		t.Fatalf("the friend got %d reminders with no row to switch them off", got)
	}
	nudges := reminderNotifications(t, f.ownerID, splitReminderNudgeType)
	if len(nudges) != 1 || nudges[0].ActionURL != fmt.Sprintf("/split/friends/%d/remind", f.ownerRow) {
		t.Fatalf("want one nudge to the owner, got %+v", nudges)
	}
	settings := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet,
		fmt.Sprintf("/v1/split/friends/%d/reminders", f.ownerRow), f.ownerToken, nil, http.StatusOK)
	if !settings.OnFinnri || settings.RemindsFriend {
		t.Fatalf("settings should say the owner is nudged: %+v", settings)
	}

	database.DB.Model(&models.SplitFriend{}).Where("id = ?", f.memberRowForOwner).Update("archived", false)
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(14)); sent != 1 {
		t.Fatalf("day 14 sent %d", sent)
	}
	if got := len(reminderNotifications(t, f.memberID, splitReminderFriendlyType)); got != 1 {
		t.Fatalf("the friend got %d reminders", got)
	}
	if nudge := reminderNotifications(t, f.ownerID, splitReminderNudgeType)[0]; nudge.ResolvedAt == nil {
		t.Fatal("the owner's nudge still asks after Finnri reminded the friend")
	}
}

// Two rows of the owner's linked to one account are one person: one cycle,
// one reminder for the whole amount, from the lowest row.
func TestDuplicateRowsForOneAccountShareOneCycle(t *testing.T) {
	f := newLinkedReminderFixture(t)
	second := models.SplitFriend{UserID: f.ownerID, Name: "Wife (work)", LinkedUserID: &f.memberID}
	if err := database.DB.Create(&second).Error; err != nil {
		t.Fatalf("second row: %v", err)
	}
	performJSONRequest[models.SplitBill](
		t, f.router, http.MethodPost, "/v1/split/bills", f.ownerToken,
		map[string]any{
			"title": "Cab", "total_amount": "500.00", "currency": "INR", "date": "2026-11-30",
			"participants": []map[string]any{{
				"friend_id": second.ID, "share_amount": "250.00", "direction": splitDirectionFriendOwesUser,
			}},
		}, http.StatusCreated,
	)
	syncRemindersAt(t, f.ownerID, reminderDay(0))
	var cycles []models.SplitReminderCycle
	database.DB.Where("user_id = ?", f.ownerID).Find(&cycles)
	if len(cycles) != 1 || cycles[0].FriendID != f.ownerRow {
		t.Fatalf("want one cycle on the first row %d, got %+v", f.ownerRow, cycles)
	}
	if sent := syncRemindersAt(t, f.ownerID, reminderDay(7)); sent != 1 {
		t.Fatalf("day 7 sent %d", sent)
	}
	reminders := reminderNotifications(t, f.memberID, splitReminderFriendlyType)
	if len(reminders) != 1 || !strings.Contains(reminders[0].Body, "₹850") {
		t.Fatalf("want one reminder for ₹600 + ₹250, got %+v", reminders)
	}
	// Either row's settings name the same amount, and one switch covers both.
	path := fmt.Sprintf("/v1/split/friends/%d/reminders", second.ID)
	settings := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet, path, f.ownerToken, nil, http.StatusOK)
	if settings.RemindAmount != 85000 {
		t.Fatalf("remind_amount %v", settings.RemindAmount)
	}
	performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.ownerToken, map[string]any{"auto_remind": false}, http.StatusOK)
	var off int64
	database.DB.Model(&models.SplitFriend{}).Where("user_id = ? AND auto_remind_off = ?", f.ownerID, true).Count(&off)
	if off != 2 {
		t.Fatalf("switching one row off turned %d rows off", off)
	}
}

// The settings name the amount the job reminds about: Friend's EMI left out.
func TestReminderSettingsNameTheAmountTheJobUses(t *testing.T) {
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
	database.DB.Create(&models.EMIPlanPayer{
		PlanID: 1, UserID: f.user.ID, FriendID: f.friend.ID, GroupID: group.ID,
		MonthlyAmount: 500000, PayByDay: 5, Status: models.EMIPayerAccepted,
	})
	f.bill(t, "Dinner", "2026-12-01", "40.00")
	path := fmt.Sprintf("/v1/split/friends/%d/reminders", f.friend.ID)
	settings := performJSONRequest[splitReminderSettings](t, f.router, http.MethodGet, path, f.token, nil, http.StatusOK)
	if settings.RemindAmount != 4000 || settings.RemindsFriend {
		t.Fatalf("want ₹40 outside the EMI, nudged to the owner: %+v", settings)
	}
	// Under ₹100 the owner can still turn reminders off for them.
	settings = performJSONRequest[splitReminderSettings](t, f.router, http.MethodPut, path, f.token, map[string]any{"auto_remind": false}, http.StatusOK)
	if settings.AutoRemind {
		t.Fatal("could not turn reminders off under ₹100")
	}
}

// Remind before the job has opened a cycle still counts, and makes one.
func TestRemindedBeforeTheCycleOpensStillCounts(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	if response := performRawRequest(t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/split/friends/%d/reminded", f.friend.ID), f.token, nil); response.Code != http.StatusNoContent {
		t.Fatalf("reminded: %d", response.Code)
	}
	cycle, ok := reminderCycleFor(t, f.user.ID, f.friend.ID)
	if !ok || cycle.ManualRemindedAt == nil || splitReminderDate(cycle.OwedSince) != indiaToday(reminderDay(3)) {
		t.Fatalf("want a cycle from today with the Remind on it, got %+v", cycle)
	}
	_, strangerToken := createPaidBillingTestUserSession(t)
	if response := performRawRequest(t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/split/friends/%d/reminded", f.friend.ID), strangerToken, nil); response.Code != http.StatusNotFound {
		t.Fatalf("a stranger marked a Remind: %d", response.Code)
	}
}

// The job does nothing outside 10 am to 8 pm India time.
func TestTheJobSleepsOutsideSendingHours(t *testing.T) {
	f := newReminderShareFixture(t)
	f.bill(t, "Dinner", "2026-11-30", "850.00")
	night := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC) // 21:30 in India
	if _, err := syncSplitAutoReminders(night); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, ok := reminderCycleFor(t, f.user.ID, f.friend.ID); ok {
		t.Fatal("the job worked at night")
	}
	if _, err := syncSplitAutoReminders(reminderDay(0)); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, ok := reminderCycleFor(t, f.user.ID, f.friend.ID); !ok {
		t.Fatal("the job did nothing in the day")
	}
}
