package http

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/monitoring"
)

/*
Friendly split reminders (SPL-AUTOREMIND).

Asking a friend for money feels awkward on both sides, so Finnri does the
asking, gently and rarely:

  - The clock starts the first day a friend owes the user ₹100 or more
    (OwedSince). New expenses on top don't restart it.
  - On day 7, 14 and 28 after that, one reminder. Then nothing more for that
    balance. A friend on Finnri gets it from Finnri; for a friend who isn't,
    the user gets a nudge that opens Remind, because Finnri can't message
    anybody outside the app.
  - Only between 10 am and 8 pm India time.
  - It holds back while an "I've paid" waits, when the user reminded them by
    hand in the last three days, and when either person has turned it off. A
    friend turning it off is never told to the person they owe. A stage that
    comes due while it is held back is skipped, never sent late.
  - Only to people on Android build 22 (1.10) or later, or the website: older
    builds can neither switch it off nor open it.
  - A later reminder replaces the earlier one in the same inbox.
  - Once the balance drops under ₹100 the cycle ends and whatever is still
    showing in either inbox is marked done.

Friend's EMI groups are left out: that job reminds the friend monthly already.
The wording is friendly on purpose (owner, 19 Dec 2026): never "overdue",
never "you owe".
*/

const (
	splitReminderFriendlyType = "split.reminder.friendly"
	splitReminderNudgeType    = "split.reminder.nudge"
)

// splitReminderMin is the ₹100 floor (the app's OWED_ROW_MIN), in paise.
const splitReminderMin = models.Money(100 * 100)

// splitReminderManualCovers is how long a Remind the user sent by hand counts
// as the reminder for a stage that comes due after it.
const splitReminderManualCovers = 3

// Sending hours, India time: from 10:00 until 20:00.
const (
	splitReminderFromHour  = 10
	splitReminderUntilHour = 20
)

var splitReminderSchedule = []struct {
	stage string
	days  int
}{
	{models.SplitReminderDay7, 7},
	{models.SplitReminderDay14, 14},
	{models.SplitReminderDay28, 28},
}

// splitReminderStageFor is the latest stage whose day has come, or "". Only
// the latest: a friend who joins Finnri on day 20 gets the day-14 reminder,
// not day 7 and day 14 back to back.
func splitReminderStageFor(owedSince, today string) (string, string) {
	since, err := time.Parse(apiDateLayout, splitReminderDate(owedSince))
	if err != nil {
		return "", ""
	}
	stage, day := "", ""
	for _, step := range splitReminderSchedule {
		on := since.AddDate(0, 0, step.days).Format(apiDateLayout)
		if on <= today {
			stage, day = step.stage, on
		}
	}
	return stage, day
}

// splitReminderDate trims a DATE column read back as a timestamp
// ("2026-12-19T00:00:00Z" from some drivers) to the day.
func splitReminderDate(value string) string {
	if len(value) > len(apiDateLayout) {
		return value[:len(apiDateLayout)]
	}
	return value
}

func splitReminderSendingHours(now time.Time) bool {
	hour := now.In(indiaLocation()).Hour()
	return hour >= splitReminderFromHour && hour < splitReminderUntilHour
}

// splitReminderMinAndroidBuild is the first Android build (release 1.10) that
// has the reminder switch and opens the nudge's link. Builds before it can
// neither turn a reminder off nor open what it points at, so nobody whose
// newest app is older hears from this job.
const splitReminderMinAndroidBuild = 22

// splitReminderNow is the clock for the work done at once after an action (a
// settlement, an "I've paid", a Remind), so tests can place it on their
// calendar. The job itself is handed its time.
var splitReminderNow = time.Now

func startSplitAutoReminders(jobs *backgroundJobs) {
	jobs.start("split_auto_reminders", 15*time.Minute, func() {
		if _, err := syncSplitAutoReminders(time.Now()); err != nil {
			monitoring.ReportFailure("split_auto_reminders", err)
		}
	})
}

// syncSplitAutoReminders walks everybody who has a friend on their Splits, or
// a cycle still open, and sends what has come due. It returns how many
// notifications it made. Outside sending hours it does nothing: nothing could
// go out, and a settlement or "I've paid" already ends or holds a cycle at once
// (refreshSplitRemindersForFriendRow).
func syncSplitAutoReminders(now time.Time) (int, error) {
	if !splitReminderSendingHours(now) {
		return 0, nil
	}
	var owners []uint
	if err := database.DB.Model(&models.SplitFriend{}).
		Where("archived = ?", false).
		Distinct().Pluck("user_id", &owners).Error; err != nil {
		return 0, err
	}
	var withCycles []uint
	if err := database.DB.Model(&models.SplitReminderCycle{}).
		Distinct().Pluck("user_id", &withCycles).Error; err != nil {
		return 0, err
	}
	seen := map[uint]bool{}
	sent := 0
	for _, ownerID := range append(owners, withCycles...) {
		if seen[ownerID] {
			continue
		}
		seen[ownerID] = true
		count, err := syncSplitRemindersForOwner(database.DB, ownerID, now, true)
		sent += count
		if err != nil {
			// One person's failure is not everybody's; the next tick retries.
			log.Printf("split reminders user=%d: sync failed: %v", ownerID, err)
		}
	}
	return sent, nil
}

// refreshSplitRemindersForFriendRow brings the reminders on both sides of one
// friend row up to date at once, without sending anything: called after a
// settlement or an "I've paid", so a reminder the friend has just answered
// doesn't sit in their inbox until the next tick.
func refreshSplitRemindersForFriendRow(db *gorm.DB, friendID uint) {
	if friendID == 0 {
		return
	}
	var friend models.SplitFriend
	if err := db.Where("id = ?", friendID).Limit(1).Find(&friend).Error; err != nil || friend.ID == 0 {
		return
	}
	owners := []uint{friend.UserID}
	if friend.LinkedUserID != nil {
		owners = append(owners, *friend.LinkedUserID)
	}
	for _, ownerID := range owners {
		if _, err := syncSplitRemindersForOwner(db, ownerID, splitReminderNow(), false); err != nil {
			log.Printf("[WARN] split reminders refresh user=%d: %v", ownerID, err)
		}
	}
}

// splitReminderTarget is one person a user may be reminding about: usually
// one friend row, but every live row the user keeps for the same Finnri
// account counts as one person, so two rows linked to one account never mean
// two reminders. The cycle lives on Friend: the row that already has one, else
// the lowest id.
type splitReminderTarget struct {
	Friend models.SplitFriend
	Rows   []models.SplitFriend
	// What the person owes the user, net, across Rows, leaving out Friend's
	// EMI groups. This is the amount a reminder names.
	Owed models.Money
}

func (target splitReminderTarget) has(friendID uint) bool {
	for _, row := range target.Rows {
		if row.ID == friendID {
			return true
		}
	}
	return false
}

// remindersOff: the user turned reminders off on any of the person's rows.
func (target splitReminderTarget) remindersOff() bool {
	for _, row := range target.Rows {
		if row.AutoRemindOff {
			return true
		}
	}
	return false
}

func (target splitReminderTarget) rowIDs() []uint {
	ids := make([]uint, 0, len(target.Rows))
	for _, row := range target.Rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// splitReminderPersonKey groups a user's rows by the person behind them.
func splitReminderPersonKey(ownerID uint, friend models.SplitFriend) string {
	if friend.LinkedUserID != nil && *friend.LinkedUserID != ownerID {
		return fmt.Sprintf("user:%d", *friend.LinkedUserID)
	}
	return fmt.Sprintf("row:%d", friend.ID)
}

// splitReminderTargets is everybody on the user's live Splits list, one entry
// per person, with what they owe the user. withCycle names the rows that
// already hold a cycle, so a cycle stays where it is.
func splitReminderTargets(db *gorm.DB, ownerID uint, withCycle map[uint]bool) ([]splitReminderTarget, error) {
	balances, err := buildSplitBalances(db, ownerID)
	if err != nil {
		return nil, err
	}
	inEMI, err := splitReminderEMIOwed(db, ownerID)
	if err != nil {
		return nil, err
	}
	byPerson := map[string]*splitReminderTarget{}
	var order []string
	for _, balance := range balances {
		friend := balance.Friend
		if friend.Archived {
			continue
		}
		key := splitReminderPersonKey(ownerID, friend)
		target := byPerson[key]
		if target == nil {
			target = &splitReminderTarget{}
			byPerson[key] = target
			order = append(order, key)
		}
		target.Rows = append(target.Rows, friend)
		target.Owed += balance.NetBalance - inEMI[friend.ID]
	}
	targets := make([]splitReminderTarget, 0, len(order))
	for _, key := range order {
		target := byPerson[key]
		sort.Slice(target.Rows, func(i, j int) bool { return target.Rows[i].ID < target.Rows[j].ID })
		target.Friend = target.Rows[0]
		for _, row := range target.Rows {
			if withCycle[row.ID] {
				target.Friend = row
				break
			}
		}
		targets = append(targets, *target)
	}
	return targets, nil
}

// syncSplitRemindersForOwner opens, advances and ends one user's cycles. With
// send false it only opens, ends, holds and clears: nothing new goes out.
func syncSplitRemindersForOwner(db *gorm.DB, ownerID uint, now time.Time, send bool) (int, error) {
	var cycles []models.SplitReminderCycle
	if err := db.Where("user_id = ?", ownerID).Order("id ASC").Find(&cycles).Error; err != nil {
		return 0, err
	}
	byFriend := map[uint]models.SplitReminderCycle{}
	withCycle := map[uint]bool{}
	for _, cycle := range cycles {
		byFriend[cycle.FriendID] = cycle
		withCycle[cycle.FriendID] = true
	}
	targets, err := splitReminderTargets(db, ownerID, withCycle)
	if err != nil {
		return 0, err
	}

	today := indiaToday(now)
	open := map[uint]bool{}
	sent := 0
	var owner *models.User
	for _, target := range targets {
		if target.Owed < splitReminderMin {
			continue
		}
		open[target.Friend.ID] = true
		cycle, has := byFriend[target.Friend.ID]
		if !has {
			if cycle, err = openSplitReminderCycle(db, ownerID, target.Friend.ID, today); err != nil {
				return sent, err
			}
		}
		if owner == nil {
			var loaded models.User
			if err := db.First(&loaded, ownerID).Error; err != nil {
				return sent, err
			}
			owner = &loaded
		}
		count, err := advanceSplitReminderCycle(db, *owner, target, cycle, now, send)
		sent += count
		if err != nil {
			return sent, err
		}
	}
	for _, cycle := range cycles {
		if open[cycle.FriendID] {
			continue
		}
		if err := endSplitReminderCycle(db, cycle); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// splitReminderEMIOwed is what each friend owes the user inside Friend's EMI
// groups, which have reminders of their own.
func splitReminderEMIOwed(db *gorm.DB, ownerID uint) (map[uint]models.Money, error) {
	var groupIDs []uint
	if err := db.Model(&models.EMIPlanPayer{}).Where("user_id = ?", ownerID).
		Distinct().Pluck("group_id", &groupIDs).Error; err != nil {
		return nil, err
	}
	owed := map[uint]models.Money{}
	if len(groupIDs) == 0 {
		return owed, nil
	}
	groups := make([]models.SplitGroup, len(groupIDs))
	for index, id := range groupIDs {
		groups[index].ID = id
	}
	if err := markSplitGroupsHoldingEMI(db, groups); err != nil {
		return nil, err
	}
	byGroup, err := buildSplitGroupBalances(db, ownerID)
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if !group.HoldsEMI {
			continue
		}
		for friendID, amount := range byGroup[group.ID] {
			owed[friendID] += amount
		}
	}
	return owed, nil
}

func openSplitReminderCycle(db *gorm.DB, ownerID, friendID uint, today string) (models.SplitReminderCycle, error) {
	cycle := models.SplitReminderCycle{UserID: ownerID, FriendID: friendID, OwedSince: today}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&cycle).Error; err != nil {
		return cycle, err
	}
	err := db.Where("user_id = ? AND friend_id = ?", ownerID, friendID).First(&cycle).Error
	return cycle, err
}

// endSplitReminderCycle is the balance dropping under ₹100, or the friend
// leaving the user's list: every reminder of the cycle is done, on both lists.
func endSplitReminderCycle(db *gorm.DB, cycle models.SplitReminderCycle) error {
	if err := resolveSplitReminderNotifications(db, cycle.ID, ""); err != nil {
		return err
	}
	if err := db.Where("cycle_id = ?", cycle.ID).Delete(&models.SplitReminderSend{}).Error; err != nil {
		return err
	}
	return db.Delete(&models.SplitReminderCycle{}, cycle.ID).Error
}

// resolveSplitReminderNotifications marks a cycle's reminders done; with a
// channel, only those that went that way.
func resolveSplitReminderNotifications(db *gorm.DB, cycleID uint, channel string) error {
	sent := db.Model(&models.SplitReminderSend{}).Select("notification_id").
		Where("cycle_id = ? AND notification_id IS NOT NULL", cycleID)
	if channel != "" {
		sent = sent.Where("channel = ?", channel)
	}
	return resolveNotificationsChecked(db.Where("id IN (?)", sent))
}

// splitReminderStageRecorded: this stage of the cycle went out, was covered by
// hand, or was skipped.
func splitReminderStageRecorded(db *gorm.DB, cycleID uint, stage string) (bool, error) {
	var done int64
	err := db.Model(&models.SplitReminderSend{}).
		Where("cycle_id = ? AND stage = ?", cycleID, stage).Count(&done).Error
	return done > 0, err
}

func advanceSplitReminderCycle(
	db *gorm.DB, owner models.User, target splitReminderTarget, cycle models.SplitReminderCycle,
	now time.Time, send bool,
) (int, error) {
	friend := target.Friend
	stage, stageDay := splitReminderStageFor(cycle.OwedSince, indiaToday(now))
	recorded := true
	if stage != "" {
		var err error
		if recorded, err = splitReminderStageRecorded(db, cycle.ID, stage); err != nil {
			return 0, err
		}
	}
	// A stage that comes due while it can't go out is skipped for good, so
	// turning reminders back on (or the owner answering an "I've paid") never
	// lets it out late: only a later stage sends.
	skip := func() error {
		if recorded {
			return nil
		}
		_, err := claimSplitReminder(db, cycle.ID, stage, models.SplitReminderSkipped, nil)
		return err
	}

	paused, err := splitReminderPaused(db, owner.ID, target)
	if err != nil {
		return 0, err
	}
	if paused || target.remindersOff() {
		// The friend said they paid, or the user turned this off: whatever is
		// still asking is answered.
		if err := resolveSplitReminderNotifications(db, cycle.ID, ""); err != nil {
			return 0, err
		}
		return 0, skip()
	}
	friendUser, friendRow, err := splitReminderFriendAccount(db, owner.ID, friend)
	if err != nil {
		return 0, err
	}
	if friendUser != nil {
		optedOut, err := splitReminderOptedOut(db, friendUser.ID, owner.ID)
		if err != nil {
			return 0, err
		}
		if optedOut {
			// Nothing goes to them, and nothing tells the owner either.
			if err := resolveSplitReminderNotifications(db, cycle.ID, models.SplitReminderToFriend); err != nil {
				return 0, err
			}
			return 0, skip()
		}
	}
	if !send || !splitReminderSendingHours(now) || recorded {
		return 0, nil
	}
	if splitReminderCoveredByHand(cycle, stageDay) {
		_, err := claimSplitReminder(db, cycle.ID, stage, models.SplitReminderManual, nil)
		return 0, err
	}

	// A friend on Finnri hears from Finnri, but only through a row they keep
	// for the owner: that row is where their switch to stop it lives. With no
	// such row (archived, or never made) the owner is nudged instead.
	reachable := friendUser != nil && friendRow != nil
	recipient := owner.ID
	if reachable {
		recipient = friendUser.ID
	}
	ready, err := splitReminderClientReady(db, recipient)
	if err != nil {
		return 0, err
	}
	// A reminder to the friend goes out in the owner's name, and the owner's
	// switch to stop it (and their Remind that holds it back) only exist from
	// 1.10. An owner on an older build gets none sent for them.
	if ready && reachable {
		if ready, err = splitReminderClientReady(db, owner.ID); err != nil {
			return 0, err
		}
	}
	if !ready {
		_, err := claimSplitReminder(db, cycle.ID, stage, models.SplitReminderSkipped, nil)
		return 0, err
	}

	owed := target.Owed
	amount := rupeesForCopy(owed)
	var notification models.Notification
	channel := models.SplitReminderToOwner
	if reachable {
		channel = models.SplitReminderToFriend
		ownerName := splitReminderOwnerName(owner, friendRow)
		title, body := splitReminderFriendCopy(stage, ownerName, amount)
		notification = models.Notification{
			UserID: friendUser.ID, Type: splitReminderFriendlyType,
			Title: title, Body: body, ActionURL: fmt.Sprintf("/split/friends/%d", friendRow.ID), Amount: moneyPointer(owed),
		}
	} else {
		title, body := splitReminderNudgeCopy(stage, splitReminderFriendName(friend), amount)
		notification = models.Notification{
			UserID: owner.ID, Type: splitReminderNudgeType,
			Title: title, Body: body, ActionURL: splitReminderRemindURL(friend.ID), Amount: moneyPointer(owed),
		}
	}
	created, err := claimSplitReminder(db, cycle.ID, stage, channel, &notification)
	if err != nil || !created {
		return 0, err
	}
	return 1, nil
}

// splitReminderClientReady: the person's newest app is one that can open a
// reminder and switch it off (Android build splitReminderMinAndroidBuild or
// later), or they last used Finnri on the website.
func splitReminderClientReady(db *gorm.DB, userID uint) (bool, error) {
	var client models.UserClient
	if err := db.Where("user_id = ?", userID).Order("last_seen_at DESC, id DESC").Limit(1).Find(&client).Error; err != nil {
		return false, err
	}
	switch client.Platform {
	case clientPlatformWeb:
		return true, nil
	case clientPlatformAndroid:
		build, err := strconv.Atoi(strings.TrimSpace(client.AppBuild))
		return err == nil && build >= splitReminderMinAndroidBuild, nil
	}
	return false, nil
}

// splitReminderRemindURL opens Remind for one friend (the app's Splits tab).
func splitReminderRemindURL(friendID uint) string {
	return fmt.Sprintf("/split/friends/%d/remind", friendID)
}

// splitReminderCoveredByHand: the user tapped Remind within the three days
// before this stage's day, or since it came.
func splitReminderCoveredByHand(cycle models.SplitReminderCycle, stageDay string) bool {
	if cycle.ManualRemindedAt == nil {
		return false
	}
	day, err := time.Parse(apiDateLayout, stageDay)
	if err != nil {
		return false
	}
	from := day.AddDate(0, 0, -splitReminderManualCovers).Format(apiDateLayout)
	return indiaToday(*cycle.ManualRemindedAt) >= from
}

// splitReminderPaused: an "I've paid" is waiting, from the settle page or a
// payment the friend recorded in the app that the user hasn't answered, on any
// of the person's rows.
func splitReminderPaused(db *gorm.DB, ownerID uint, target splitReminderTarget) (bool, error) {
	for _, row := range target.Rows {
		if _, pending := pendingSplitPaymentClaim(db, ownerID, row.ID); pending {
			return true, nil
		}
	}
	friend := target.Friend
	if friend.LinkedUserID == nil {
		return false, nil
	}
	theirRows := db.Model(&models.SplitFriend{}).Select("id").
		Where("user_id = ? AND linked_user_id = ?", *friend.LinkedUserID, ownerID)
	var claims int64
	if err := db.Model(&models.SplitSettlement{}).
		Where("user_id = ? AND status = ? AND direction = ? AND friend_id IN (?)",
			*friend.LinkedUserID, models.SplitSettlementPending, settlementDirectionUserPaidFriend, theirRows).
		Count(&claims).Error; err != nil {
		return false, err
	}
	return claims > 0, nil
}

// splitReminderFriendAccount is the friend's own Finnri account, when the row
// is linked to one that still exists, and the live row they keep for the user
// (for the name they know them by, the link the reminder opens and their
// switch to stop it). The row is nil when they have none.
func splitReminderFriendAccount(db *gorm.DB, ownerID uint, friend models.SplitFriend) (*models.User, *models.SplitFriend, error) {
	if friend.LinkedUserID == nil || *friend.LinkedUserID == ownerID {
		return nil, nil, nil
	}
	var user models.User
	if err := db.Where("id = ?", *friend.LinkedUserID).Limit(1).Find(&user).Error; err != nil {
		return nil, nil, err
	}
	if user.ID == 0 {
		return nil, nil, nil
	}
	var row models.SplitFriend
	if err := db.Where("user_id = ? AND linked_user_id = ? AND archived = ?", user.ID, ownerID, false).
		Order("id ASC").Limit(1).Find(&row).Error; err != nil {
		return nil, nil, err
	}
	if row.ID == 0 {
		return &user, nil, nil
	}
	return &user, &row, nil
}

func splitReminderOptedOut(db *gorm.DB, userID, fromUserID uint) (bool, error) {
	var count int64
	err := db.Model(&models.SplitReminderOptOut{}).
		Where("user_id = ? AND from_user_id = ?", userID, fromUserID).Count(&count).Error
	return count > 0, err
}

// claimSplitReminder records one stage of one cycle at most once, then writes
// the notification in the same transaction and pushes it after the commit. A
// stage covered by the user's own Remind, or skipped, has no notification.
//
// A new reminder takes the place of the cycle's earlier ones on the same
// channel, so Needs you and the friend's inbox show one current item. One to
// the friend also answers the owner's earlier nudges: Finnri is asking for
// them now (the friend joined Finnri mid-cycle).
func claimSplitReminder(db *gorm.DB, cycleID uint, stage, channel string, notification *models.Notification) (bool, error) {
	created := false
	err := db.Transaction(func(tx *gorm.DB) error {
		send := models.SplitReminderSend{CycleID: cycleID, Stage: stage, Channel: channel}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&send)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		created = true
		if notification == nil {
			return nil
		}
		notification.Title = emiNotificationTitle(notification.Title)
		if err := tx.Create(notification).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.SplitReminderSend{}).Where("id = ?", send.ID).
			Update("notification_id", notification.ID).Error; err != nil {
			return err
		}
		replaces := []string{channel}
		if channel == models.SplitReminderToFriend {
			replaces = append(replaces, models.SplitReminderToOwner)
		}
		earlier := tx.Model(&models.SplitReminderSend{}).Select("notification_id").
			Where("cycle_id = ? AND id <> ? AND channel IN ? AND notification_id IS NOT NULL", cycleID, send.ID, replaces)
		return resolveNotificationsChecked(tx.Where("id IN (?)", earlier))
	})
	if err != nil {
		return false, err
	}
	if created && notification != nil {
		startUserPush(database.DB, notification.UserID, notification.Title, notification.Body, map[string]any{
			"action_url": notification.ActionURL,
			"type":       notification.Type,
		})
	}
	return created, nil
}

// --- copy ---------------------------------------------------------------------

// The owner's name as the friend knows them: the name on the friend's own row
// for them, or the name on their account. First names only, as people say them.
func splitReminderOwnerName(owner models.User, friendRow *models.SplitFriend) string {
	if friendRow != nil {
		if name := firstName(friendRow.Name); name != "" {
			return name
		}
	}
	if name := firstName(owner.ShownName()); name != "" {
		return name
	}
	return displayNameForUser(owner)
}

func splitReminderFriendName(friend models.SplitFriend) string {
	if name := firstName(friend.Name); name != "" {
		return name
	}
	return fallbackSplitFriendName(friend)
}

// splitReminderFriendCopy is what a friend on Finnri reads. Friendly and
// guilt-free (owner, 19 Dec 2026): no "owe", no "overdue", no hurry.
func splitReminderFriendCopy(stage, ownerName, amount string) (string, string) {
	switch stage {
	case models.SplitReminderDay7:
		return fmt.Sprintf("Splits with %s", ownerName),
			fmt.Sprintf("%s from your shared expenses is still open. Settle up whenever it suits you.", amount)
	case models.SplitReminderDay14:
		return "A friendly nudge from Finnri",
			fmt.Sprintf("%s with %s is still open. Tap to see what it's for.", amount, ownerName)
	default:
		return "One last nudge from Finnri",
			fmt.Sprintf("%s with %s is still open. We won't remind you about it again.", amount, ownerName)
	}
}

// splitReminderNudgeCopy is what the user reads about a friend who isn't on
// Finnri: a reminder is ready for them to send.
func splitReminderNudgeCopy(stage, friendName, amount string) (string, string) {
	switch stage {
	case models.SplitReminderDay7:
		return fmt.Sprintf("%s's %s has waited a week", friendName, amount),
			"Finnri has a friendly reminder ready. Tap to send it."
	case models.SplitReminderDay14:
		return fmt.Sprintf("%s's %s, two weeks on", friendName, amount),
			"Want to send a friendly reminder? It's written for you."
	default:
		return fmt.Sprintf("%s's %s, four weeks on", friendName, amount),
			"One last friendly reminder? After this, Finnri stays quiet about it."
	}
}

// --- manual Remind -------------------------------------------------------------

// recordSplitManualRemind notes that the user sent a reminder by hand, so the
// automatic one due in the next three days stays quiet. The cycle is made if
// the job hasn't opened it yet, so a Remind sent before then still counts; one
// opened for a balance under ₹100 is ended by the next sync.
func recordSplitManualRemind(db *gorm.DB, ownerID uint, friend models.SplitFriend, now time.Time) error {
	rows := []uint{friend.ID}
	if friend.LinkedUserID != nil && *friend.LinkedUserID != ownerID {
		if err := db.Model(&models.SplitFriend{}).
			Where("user_id = ? AND linked_user_id = ? AND archived = ?", ownerID, *friend.LinkedUserID, false).
			Pluck("id", &rows).Error; err != nil {
			return err
		}
	}
	var cycle models.SplitReminderCycle
	if err := db.Where("user_id = ? AND friend_id IN ?", ownerID, rows).Order("id ASC").Limit(1).Find(&cycle).Error; err != nil {
		return err
	}
	if cycle.ID == 0 {
		opened, err := openSplitReminderCycle(db, ownerID, friend.ID, indiaToday(now))
		if err != nil {
			return err
		}
		cycle = opened
	}
	if err := db.Model(&models.SplitReminderCycle{}).Where("id = ?", cycle.ID).
		Update("manual_reminded_at", now).Error; err != nil {
		return err
	}
	// What was nudging the user to send one is answered.
	return resolveSplitReminderNotifications(db, cycle.ID, models.SplitReminderToOwner)
}

// markSplitFriendReminded is the app saying the user shared a reminder from
// Remind (the share sheet came back "shared"). Asking for the private link is
// not enough: the user may close the sheet without sending anything.
func (s *Server) markSplitFriendReminded(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	friend, ok := loadOwnSplitFriendForReminders(c)
	if !ok {
		return
	}
	if err := recordSplitManualRemind(database.DB, userID, friend, splitReminderNow()); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_update_failed"}, "split_reminders_update_failed", err)
		return
	}
	c.Status(http.StatusNoContent)
}

// --- settings ------------------------------------------------------------------

type splitReminderSettings struct {
	// The caller's own reminders for this friend: on unless turned off.
	AutoRemind bool `json:"auto_remind"`
	// Whether the friend has a Finnri account. Decides whether the caller can
	// be reminded about money they owe them (reminders_to_me).
	OnFinnri bool `json:"on_finnri"`
	// Whether a reminder about this friend goes to them (on Finnri, with a row
	// for the caller) rather than to the caller as a nudge to send one.
	RemindsFriend bool `json:"reminds_friend"`
	// What a reminder about this friend names: what they owe the caller, net,
	// leaving out Friend's EMI groups (those remind on their own). Zero when
	// nothing is owed. Reminders go only while this is ₹100 or more.
	RemindAmount models.Money `json:"remind_amount"`
	// Whether Finnri may remind the caller about money they owe this friend.
	// Only for a friend on Finnri; there is nobody to remind them otherwise.
	RemindersToMe *bool `json:"reminders_to_me,omitempty"`
}

type splitReminderSettingsInput struct {
	AutoRemind    *bool `json:"auto_remind"`
	RemindersToMe *bool `json:"reminders_to_me"`
}

// loadOwnSplitFriendForReminders answers the request itself when the row is
// not the caller's.
func loadOwnSplitFriendForReminders(c *gin.Context) (models.SplitFriend, bool) {
	userID := c.MustGet("userID").(uint)
	var friend models.SplitFriend
	friendID, ok := parseFriendIDParam(c)
	if !ok {
		return friend, false
	}
	resolved, err := resolveMergedSplitFriendID(database.DB, userID, friendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return friend, false
	}
	err = database.DB.Where("id = ? AND user_id = ? AND archived = ?", resolved, userID, false).First(&friend).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_friend_not_found"})
		return friend, false
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return friend, false
	}
	return friend, true
}

// splitReminderTargetFor is the person behind one of the caller's rows, as
// the job sees them.
func splitReminderTargetFor(db *gorm.DB, userID uint, friend models.SplitFriend) (splitReminderTarget, error) {
	targets, err := splitReminderTargets(db, userID, nil)
	if err != nil {
		return splitReminderTarget{}, err
	}
	for _, target := range targets {
		if target.has(friend.ID) {
			return target, nil
		}
	}
	return splitReminderTarget{Friend: friend, Rows: []models.SplitFriend{friend}}, nil
}

func splitReminderSettingsFor(db *gorm.DB, userID uint, friend models.SplitFriend) (splitReminderSettings, error) {
	target, err := splitReminderTargetFor(db, userID, friend)
	if err != nil {
		return splitReminderSettings{}, err
	}
	settings := splitReminderSettings{AutoRemind: !target.remindersOff()}
	if target.Owed > 0 {
		settings.RemindAmount = target.Owed
	}
	account, row, err := splitReminderFriendAccount(db, userID, friend)
	if err != nil || account == nil {
		return settings, err
	}
	settings.OnFinnri = true
	settings.RemindsFriend = row != nil
	optedOut, err := splitReminderOptedOut(db, userID, account.ID)
	if err != nil {
		return settings, err
	}
	toMe := !optedOut
	settings.RemindersToMe = &toMe
	return settings, nil
}

func (s *Server) getSplitFriendReminders(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	friend, ok := loadOwnSplitFriendForReminders(c)
	if !ok {
		return
	}
	settings, err := splitReminderSettingsFor(database.DB, userID, friend)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_lookup_failed"}, "split_reminders_lookup_failed", err)
		return
	}
	c.JSON(http.StatusOK, settings)
}

func (s *Server) updateSplitFriendReminders(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input splitReminderSettingsInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if input.AutoRemind == nil && input.RemindersToMe == nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "validation_failed",
			"fields": gin.H{"auto_remind": "send auto_remind or reminders_to_me"},
		})
		return
	}
	friend, ok := loadOwnSplitFriendForReminders(c)
	if !ok {
		return
	}
	account, _, err := splitReminderFriendAccount(database.DB, userID, friend)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_lookup_failed"}, "split_reminders_lookup_failed", err)
		return
	}
	if input.RemindersToMe != nil && account == nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "split_friend_not_on_finnri",
			"fields": gin.H{"reminders_to_me": "only for a friend on Finnri"},
		})
		return
	}

	err = database.DB.Transaction(func(tx *gorm.DB) error {
		if input.AutoRemind != nil {
			off := !*input.AutoRemind
			// Every live row the caller keeps for the same person: they are
			// one person to remind, and one switch.
			rows := tx.Model(&models.SplitFriend{}).Where("id = ?", friend.ID)
			if friend.LinkedUserID != nil && *friend.LinkedUserID != userID {
				rows = tx.Model(&models.SplitFriend{}).
					Where("user_id = ? AND archived = ? AND (id = ? OR linked_user_id = ?)", userID, false, friend.ID, *friend.LinkedUserID)
			}
			var ids []uint
			if err := rows.Pluck("id", &ids).Error; err != nil {
				return err
			}
			if err := tx.Model(&models.SplitFriend{}).Where("id IN ?", ids).
				Update("auto_remind_off", off).Error; err != nil {
				return err
			}
			if off {
				var cycles []models.SplitReminderCycle
				if err := tx.Where("user_id = ? AND friend_id IN ?", userID, ids).Find(&cycles).Error; err != nil {
					return err
				}
				for _, cycle := range cycles {
					if err := resolveSplitReminderNotifications(tx, cycle.ID, ""); err != nil {
						return err
					}
				}
			}
		}
		if input.RemindersToMe != nil {
			if *input.RemindersToMe {
				return tx.Where("user_id = ? AND from_user_id = ?", userID, account.ID).
					Delete(&models.SplitReminderOptOut{}).Error
			}
			optOut := models.SplitReminderOptOut{UserID: userID, FromUserID: account.ID}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&optOut).Error; err != nil {
				return err
			}
			// Whatever reminders from them are still showing are done. The
			// cycle is theirs, on their row for the caller.
			theirRows := tx.Model(&models.SplitFriend{}).Select("id").
				Where("user_id = ? AND linked_user_id = ?", account.ID, userID)
			var cycles []models.SplitReminderCycle
			if err := tx.Where("user_id = ? AND friend_id IN (?)", account.ID, theirRows).Find(&cycles).Error; err != nil {
				return err
			}
			for _, cycle := range cycles {
				if err := resolveSplitReminderNotifications(tx, cycle.ID, models.SplitReminderToFriend); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_update_failed"}, "split_reminders_update_failed", err)
		return
	}
	if err := database.DB.First(&friend, friend.ID).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_lookup_failed"}, "split_reminders_lookup_failed", err)
		return
	}
	settings, err := splitReminderSettingsFor(database.DB, userID, friend)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_reminders_lookup_failed"}, "split_reminders_lookup_failed", err)
		return
	}
	c.JSON(http.StatusOK, settings)
}
