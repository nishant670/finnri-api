package http

import (
	"fmt"
	"log"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
	"finnri/internal/monitoring"
)

/*
Reminders for a friend's EMI.

This is the only job in Finnri that reminds somebody other than the account
owner on a schedule, so its limits are part of what it is:

  - Consent first. A monthly reminder goes only to a payer who accepted.
  - A hard cap. One instalment can send its payer seven reminders, ever: three
    days before the pay-by date, the day, three days after, then weekly four
    times. Each is a row in emi_payer_reminders under a unique (due, stage)
    index, so the ticker can run every minute and still send each one once.
  - Quiet hours. Nothing goes out between 9 pm and 9 am India time.
  - They can stop it, and the owner is told when they do.

In-app reminders are the primary channel. When they are not getting through —
the reminder sat unseen for 48 hours, the pay-by date passed, or the friend
cannot be reached in the app at all — the owner gets one suggestion per
instalment to nudge on WhatsApp. Finnri never messages anybody there itself.
*/

// Notification types. All under "split.emi." so pushChannelFor files them on
// the Splits channel with the rest of what two people owe each other.
const (
	emiNotificationRequest        = "split.emi.request"
	emiNotificationAccepted       = "split.emi.accepted"
	emiNotificationDeclined       = "split.emi.declined"
	emiNotificationDueSoon        = "split.emi.due_soon"
	emiNotificationDue            = "split.emi.due"
	emiNotificationOverdue        = "split.emi.overdue"
	emiNotificationNudgeSuggested = "split.emi.nudge_suggested"
	emiNotificationStopped        = "split.emi.stopped"
	emiNotificationChanged        = "split.emi.changed"
)

const (
	// A request nobody answered is sent once more after this long, then never.
	emiRequestFollowUpAfter = 72 * time.Hour
	// How long a reminder may sit unseen before the owner is offered a nudge.
	emiUnseenNudgeAfter = 48 * time.Hour
	// Quiet hours, India time: nothing from 21:00 until 09:00.
	emiQuietFromHour  = 21
	emiQuietUntilHour = 9
)

// emiReminderSchedule is the whole of what one instalment may send its payer,
// as days from the pay-by date.
var emiReminderSchedule = []struct {
	stage  string
	offset int
}{
	{models.EMIReminderDueSoon, -3},
	{models.EMIReminderDue, 0},
	{models.EMIReminderOverdue1, 3},
	{models.EMIReminderOverdue2, 10},
	{models.EMIReminderOverdue3, 17},
	{models.EMIReminderOverdue4, 24},
	{models.EMIReminderOverdue5, 31},
}

// emiReminderStageFor is the latest stage whose day has arrived, or "" before
// the first. Only ever the latest: a payer who accepts late, or a month that
// reopens after a denied payment, gets the one reminder that fits today, not
// every stage that went by in the meantime.
func emiReminderStageFor(payBy, today string) string {
	due, err := time.Parse(apiDateLayout, payBy)
	if err != nil {
		return ""
	}
	stage := ""
	for _, step := range emiReminderSchedule {
		if due.AddDate(0, 0, step.offset).Format(apiDateLayout) <= today {
			stage = step.stage
		}
	}
	return stage
}

// emiReminderNotificationType maps a stage onto the type the app shows. The
// five overdue stages are one type: to the reader they are the same message.
func emiReminderNotificationType(stage string) string {
	switch stage {
	case models.EMIReminderDueSoon:
		return emiNotificationDueSoon
	case models.EMIReminderDue:
		return emiNotificationDue
	case models.EMIReminderNudgeSuggested:
		return emiNotificationNudgeSuggested
	default:
		return emiNotificationOverdue
	}
}

// emiQuietHours says whether it is too late or too early in India to send.
func emiQuietHours(now time.Time) bool {
	hour := now.In(indiaLocation()).Hour()
	return hour >= emiQuietFromHour || hour < emiQuietUntilHour
}

// The payer's screen, and one month on it. Every stage of a month shares one
// link, which is what lets the app stack them as one job rather than seven.
func emiRequestActionURL(payerID uint) string {
	return fmt.Sprintf("/split/emi-requests/%d", payerID)
}

func emiDueActionURL(payerID, dueID uint) string {
	return fmt.Sprintf("/split/emi-requests/%d/dues/%d", payerID, dueID)
}

// The owner's plan screen, and one month on it.
func emiPlanActionURL(planID uint) string {
	return fmt.Sprintf("/emi-plans/%d", planID)
}

func emiPlanDueActionURL(planID, dueID uint) string {
	return fmt.Sprintf("/emi-plans/%d/dues/%d", planID, dueID)
}

// The plan's group. What a friend is sent to once the plan itself is gone:
// the payer row went with it, and the group still holds what was paid.
func emiGroupActionURL(groupID uint) string {
	return fmt.Sprintf("/split/groups/%d", groupID)
}

// startEMIPayerAutomation runs the reminder sweep every minute, in the style
// of StartRefundAutomation. Everything it sends is claimed through a unique
// index or a guarded update first, so a minute ticker can revisit the same
// rows forever.
func startEMIPayerAutomation(jobs *backgroundJobs, cfg *config.Config) {
	jobs.start("emi_payer_reminders", time.Minute, func() {
		if _, err := syncEMIPayers(time.Now(), cfg.EMIAdjustEnabled); err != nil {
			monitoring.ReportFailure("emi_payer_reminders", err)
		}
	})
}

// syncEMIPayers is one run of the sweep. EMIs both ways are adjusted for every
// pair first, before anybody is reminded: one friend's reminder must not go
// out with the full amount because the other friend's EMI comes later in the
// list. A pair that could not be adjusted is not reminded this time.
func syncEMIPayers(now time.Time, adjust bool) (int, error) {
	var held map[uint]bool
	if adjust {
		var err error
		if held, err = applyEMIOffsets(now); err != nil {
			return 0, err
		}
	}
	return syncEMIPayerRemindersExcept(now, held)
}

func syncEMIPayerReminders(now time.Time) (int, error) { return syncEMIPayers(now, false) }

// syncEMIPayerRemindersExcept walks every payer whose months are still building up
// and sends whatever has come due. It returns how many notifications it made.
func syncEMIPayerRemindersExcept(now time.Time, held map[uint]bool) (int, error) {
	var payers []models.EMIPlanPayer
	if err := database.DB.
		Where("status IN ?", []string{models.EMIPayerPending, models.EMIPayerAccepted}).
		Order("id ASC").
		Find(&payers).Error; err != nil {
		return 0, err
	}
	sent := 0
	for index := range payers {
		if held[payers[index].ID] {
			continue
		}
		count, err := syncEMIPayerReminderFor(database.DB, &payers[index], now)
		sent += count
		if err != nil {
			// One arrangement's failure is not everybody's; the next tick
			// retries it for free.
			log.Printf("emi payer %d: reminder sync failed: %v", payers[index].ID, err)
		}
	}
	return sent, nil
}

func syncEMIPayerReminderFor(db *gorm.DB, payer *models.EMIPlanPayer, now time.Time) (int, error) {
	quiet := emiQuietHours(now)
	sent := 0

	if !quiet {
		// A friend who joined Finnri since the payer was added gets the
		// request now; one who has not answered gets it once more.
		before := payer.RequestedAt
		if err := reachEMIPayer(db, payer, now, false); err != nil {
			return sent, err
		}
		if before == nil && payer.RequestedAt != nil {
			sent++
		}
		followedUp, err := followUpEMIPayerRequest(db, payer, now)
		if err != nil {
			return sent, err
		}
		if followedUp {
			sent++
		}
	}

	var dues []models.EMIPayerDue
	if err := db.Where("payer_id = ?", payer.ID).Order("seq ASC").Find(&dues).Error; err != nil {
		return sent, err
	}
	if len(dues) == 0 {
		return sent, nil
	}
	today := indiaToday(now)
	// At any hour: a month becomes owed on its day, quiet hours or not.
	if err := billKeptEMIPayerDues(db, *payer, dues, today); err != nil {
		return sent, err
	}
	progress, err := loadEMIPayerProgress(db, *payer, dues)
	if err != nil {
		return sent, err
	}

	var covered []uint
	var open []models.EMIPayerDue
	for _, due := range dues {
		if emiDueCovered(emiDueState(due, progress[due.ID], today)) {
			covered = append(covered, due.ID)
			continue
		}
		// Every message below is about what is left of the month: a friend who
		// paid part of it, or ahead, is never asked for the whole again.
		due.Amount -= progress[due.ID].Paid + progress[due.ID].Pending
		open = append(open, due)
	}
	// Paid, or said to be: whatever was asking about that month is done.
	if err := resolveEMIDueNotifications(db, covered, nil); err != nil {
		return sent, err
	}
	if quiet || len(open) == 0 {
		return sent, nil
	}

	var plan models.CardEMIPlan
	if err := db.First(&plan, payer.PlanID).Error; err != nil {
		return sent, err
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return sent, err
	}
	var friend models.SplitFriend
	if err := db.Where("id = ?", payer.FriendID).Limit(1).Find(&friend).Error; err != nil {
		return sent, err
	}
	copyFor := emiReminderCopy{
		plan: plan, owner: displayNameForUser(owner), friend: fallbackSplitFriendName(friend), now: now,
	}

	openIDs := make([]uint, 0, len(open))
	for _, due := range open {
		openIDs = append(openIDs, due.ID)
	}
	var reminders []models.EMIPayerReminder
	if err := db.Where("due_id IN ?", openIDs).Order("created_at ASC, id ASC").
		Find(&reminders).Error; err != nil {
		return sent, err
	}
	sentStages := map[uint]map[string]bool{}
	lastPayerReminder := map[uint]models.EMIPayerReminder{}
	var notificationIDs []uint
	for _, reminder := range reminders {
		if sentStages[reminder.DueID] == nil {
			sentStages[reminder.DueID] = map[string]bool{}
		}
		sentStages[reminder.DueID][reminder.Stage] = true
		if reminder.Stage == models.EMIReminderNudgeSuggested {
			continue
		}
		lastPayerReminder[reminder.DueID] = reminder
		if reminder.NotificationID != nil {
			notificationIDs = append(notificationIDs, *reminder.NotificationID)
		}
	}
	notificationRead := map[uint]bool{}
	if len(notificationIDs) > 0 {
		var read []uint
		if err := db.Model(&models.Notification{}).
			Where("id IN ? AND read_at IS NOT NULL", notificationIDs).
			Pluck("id", &read).Error; err != nil {
			return sent, err
		}
		for _, id := range read {
			notificationRead[id] = true
		}
	}

	if copyFor.adjusted, err = emiDueAdjustmentViews(db, *payer, progress); err != nil {
		return sent, err
	}

	reach := emiPayerReach(db, *payer)
	// The friend is reminded in the app whenever they have agreed and have not
	// turned it off. A phone with no working push still gets the inbox row;
	// that case also counts as unreachable below.
	remindsPayer := payer.Status == models.EMIPayerAccepted && !payer.RemindersMuted && payer.CounterpartyUserID != nil

	for _, due := range open {
		stage := emiReminderStageFor(due.PayBy, today)
		if stage == "" {
			continue
		}
		// "Due" and "overdue" are about money that is owed, and a month is
		// only owed once the card has billed it.
		if stage != models.EMIReminderDueSoon && due.SplitBillID == nil {
			continue
		}

		if remindsPayer && !sentStages[due.ID][stage] {
			title, body := copyFor.payer(due, stage, today)
			created, err := claimEMIReminder(db, due.ID, stage, models.Notification{
				UserID: *payer.CounterpartyUserID, Type: emiReminderNotificationType(stage),
				Title: title, Body: body, ActionURL: emiDueActionURL(payer.ID, due.ID),
				Amount: moneyPointer(due.Amount), DueDate: datePointer(due.PayBy),
			})
			if err != nil {
				return sent, err
			}
			if created {
				sent++
			}
		}

		if due.NudgedAt != nil || sentStages[due.ID][models.EMIReminderNudgeSuggested] {
			continue
		}
		reason := ""
		switch {
		case reach != emiReachOK:
			reason = reach
		case today > due.PayBy:
			reason = emiNudgeOverdue
		default:
			last, has := lastPayerReminder[due.ID]
			if has && now.Sub(last.CreatedAt) >= emiUnseenNudgeAfter &&
				!emiReminderSeen(*payer, last, notificationRead) {
				reason = emiNudgeUnseen
			}
		}
		if reason == "" {
			continue
		}
		title, body := copyFor.nudge(due, reason, today)
		created, err := claimEMIReminder(db, due.ID, models.EMIReminderNudgeSuggested, models.Notification{
			UserID: payer.UserID, Type: emiNotificationNudgeSuggested,
			Title: title, Body: body, ActionURL: emiPlanDueActionURL(payer.PlanID, due.ID),
			Amount: moneyPointer(due.Amount), DueDate: datePointer(due.PayBy),
		})
		if err != nil {
			return sent, err
		}
		if created {
			sent++
		}
	}
	return sent, nil
}

// Why the owner is being offered a nudge, beyond the reach values.
const (
	emiNudgeUnseen  = "unseen"
	emiNudgeOverdue = "overdue"
)

// claimEMIReminder sends one stage of one due at most once. The reminder row
// is inserted first; when the unique (due_id, stage) index says it already
// exists, nothing else happens. The notification is written in the same
// transaction and pushed after it commits.
func claimEMIReminder(db *gorm.DB, dueID uint, stage string, notification models.Notification) (bool, error) {
	notification.Title = emiNotificationTitle(notification.Title)
	created := false
	err := db.Transaction(func(tx *gorm.DB) error {
		reminder := models.EMIPayerReminder{DueID: dueID, Stage: stage}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&reminder)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		if err := tx.Create(&notification).Error; err != nil {
			return err
		}
		created = true
		return tx.Model(&models.EMIPayerReminder{}).
			Where("due_id = ? AND stage = ?", dueID, stage).
			Update("notification_id", notification.ID).Error
	})
	if err != nil {
		return false, err
	}
	if created {
		pushEMINotification(notification)
	}
	return created, nil
}

// emiNotificationTitle keeps a title inside the notifications column (140
// characters). These titles carry a friend's or an owner's name, which can be
// a long one or an email address; PostgreSQL would refuse the row, and for a
// reminder that means failing again every minute.
func emiNotificationTitle(title string) string {
	const limit = 140
	runes := []rune(strings.TrimSpace(title))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}

func pushEMINotification(notification models.Notification) {
	startUserPush(database.DB, notification.UserID, notification.Title, notification.Body, map[string]any{
		"action_url": notification.ActionURL,
		"type":       notification.Type,
		// Which row this push is, so a tap marks that one seen.
		"notification_id": notification.ID,
	})
}

// createEMINotification writes one of the one-off messages (request, answer,
// stopped) with the amount and date it is about, and pushes it. The row is
// what counts; a push that fails never fails the action that raised it.
func createEMINotification(db *gorm.DB, notification models.Notification) error {
	notification.Title = emiNotificationTitle(notification.Title)
	if err := db.Create(&notification).Error; err != nil {
		return err
	}
	pushEMINotification(notification)
	return nil
}

// followUpEMIPayerRequest sends the one follow-up to a request nobody has
// answered for three days. Claimed with a guarded update, so it is sent once.
func followUpEMIPayerRequest(db *gorm.DB, payer *models.EMIPlanPayer, now time.Time) (bool, error) {
	if payer.Status != models.EMIPayerPending || payer.CounterpartyUserID == nil ||
		payer.RequestedAt == nil || payer.RequestRemindedAt != nil ||
		now.Sub(*payer.RequestedAt) < emiRequestFollowUpAfter {
		return false, nil
	}
	result := db.Model(&models.EMIPlanPayer{}).
		Where("id = ? AND status = ? AND request_reminded_at IS NULL", payer.ID, models.EMIPayerPending).
		Update("request_reminded_at", now)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	payer.RequestRemindedAt = &now
	return true, sendEMIPayerRequest(db, *payer, now)
}

// sendEMIPayerRequest asks the friend to accept: who it is from, what for, how
// much a month, for how many months, from when.
func sendEMIPayerRequest(db *gorm.DB, payer models.EMIPlanPayer, now time.Time) error {
	if payer.CounterpartyUserID == nil {
		return nil
	}
	var plan models.CardEMIPlan
	if err := db.First(&plan, payer.PlanID).Error; err != nil {
		return err
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return err
	}
	var dues []models.EMIPayerDue
	if err := db.Where("payer_id = ?", payer.ID).Order("seq ASC").Find(&dues).Error; err != nil {
		return err
	}

	title := strings.TrimSpace(plan.Title)
	body := fmt.Sprintf("%s · %s a month. Accept if this is right.", title, emiMonthlyCopy(payer))
	notification := models.Notification{
		UserID: *payer.CounterpartyUserID, Type: emiNotificationRequest,
		Title:     fmt.Sprintf("%s added you to an EMI", displayNameForUser(owner)),
		ActionURL: emiRequestActionURL(payer.ID),
		Amount:    moneyPointer(payer.MonthlyAmount),
	}
	if len(dues) > 0 {
		months := "months"
		if len(dues) == 1 {
			months = "month"
		}
		body = fmt.Sprintf("%s · %s a month for %d %s, from %s. Accept if this is right.",
			title, emiMonthlyCopy(payer), len(dues), months, dateForCopy(dues[0].PayBy, now))
		notification.DueDate = datePointer(dues[0].PayBy)
	}
	notification.Body = body
	return createEMINotification(db, notification)
}

// emiMonthlyCopy is "₹5,000", or "about ₹10,147" when each month follows what
// the card bills and GST makes them differ.
func emiMonthlyCopy(payer models.EMIPlanPayer) string {
	if payer.FollowCard {
		return "about " + rupeesForCopy(payer.MonthlyAmount)
	}
	return rupeesForCopy(payer.MonthlyAmount)
}

// notifyEMIPayerAnswered tells the owner what the friend said.
func notifyEMIPayerAnswered(db *gorm.DB, payer models.EMIPlanPayer, accepted bool) {
	plan, friend, ok := emiPayerPlanAndFriend(db, payer)
	if !ok {
		return
	}
	notification := models.Notification{
		UserID: payer.UserID, ActionURL: emiPlanActionURL(payer.PlanID),
		Amount: moneyPointer(payer.MonthlyAmount),
	}
	if accepted {
		notification.Type = emiNotificationAccepted
		notification.Title = fmt.Sprintf("%s accepted the EMI", friend)
		notification.Body = fmt.Sprintf("%s · %s a month. Finnri will remind %s each month.",
			strings.TrimSpace(plan.Title), emiMonthlyCopy(payer), friend)
	} else {
		notification.Type = emiNotificationDeclined
		notification.Title = fmt.Sprintf("%s said this EMI is not theirs", friend)
		notification.Body = fmt.Sprintf("%s · No reminders will go to %s. Your own record stays as it is.",
			strings.TrimSpace(plan.Title), friend)
	}
	if err := createEMINotification(db, notification); err != nil {
		log.Printf("emi payer %d: could not tell the owner: %v", payer.ID, err)
	}
}

// Why the reminders stopped.
const (
	emiStoppedMuted = "muted"
	emiStoppedLeft  = "left"
)

// notifyEMIPayerStopped tells the owner the friend turned reminders off or
// left the group: from here, chasing is the owner's to do.
func notifyEMIPayerStopped(db *gorm.DB, payer models.EMIPlanPayer, reason string) {
	plan, friend, ok := emiPayerPlanAndFriend(db, payer)
	if !ok {
		return
	}
	title := fmt.Sprintf("%s turned off EMI reminders", friend)
	if reason == emiStoppedLeft {
		title = fmt.Sprintf("%s left the EMI group", friend)
	}
	if err := createEMINotification(db, models.Notification{
		UserID: payer.UserID, Type: emiNotificationStopped, Title: title,
		Body: fmt.Sprintf("%s · Finnri will not remind %s any more. You can still nudge them yourself.",
			strings.TrimSpace(plan.Title), friend),
		ActionURL: emiPlanActionURL(payer.PlanID),
	}); err != nil {
		log.Printf("emi payer %d: could not tell the owner: %v", payer.ID, err)
	}
}

// notifyEMIPayerEndedByOwner tells the friend the owner took them off the
// plan, so reminders that stop are not a mystery.
func notifyEMIPayerEndedByOwner(db *gorm.DB, payer models.EMIPlanPayer, plan models.CardEMIPlan) {
	notifyEMIPayerEnded(db, payer, plan, emiRequestActionURL(payer.ID))
}

// notifyEMIPayerPlanDeleted is the same message for a plan the owner deleted.
// The payer row is deleted with the plan, so a link to the friend's EMI screen
// would open on nothing. A friend who accepted is in the plan's group, which
// keeps the months that had money against them, and is sent there. One who
// never answered is not in the group either, so theirs opens the list it
// arrived in.
func notifyEMIPayerPlanDeleted(db *gorm.DB, payer models.EMIPlanPayer, plan models.CardEMIPlan) {
	actionURL := "/notifications"
	if payer.Status == models.EMIPayerAccepted {
		actionURL = emiGroupActionURL(payer.GroupID)
	}
	notifyEMIPayerEnded(db, payer, plan, actionURL)
}

func notifyEMIPayerEnded(db *gorm.DB, payer models.EMIPlanPayer, plan models.CardEMIPlan, actionURL string) {
	if payer.CounterpartyUserID == nil {
		return
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return
	}
	if err := createEMINotification(db, models.Notification{
		UserID: *payer.CounterpartyUserID, Type: emiNotificationStopped,
		Title: fmt.Sprintf("%s stopped the EMI reminders", displayNameForUser(owner)),
		Body: fmt.Sprintf("%s · No more monthly reminders. Anything already due still shows in your Splits.",
			strings.TrimSpace(plan.Title)),
		ActionURL: actionURL,
	}); err != nil {
		log.Printf("emi payer %d: could not tell the friend: %v", payer.ID, err)
	}
}

// emiTermsChanged is what moved for a friend who had already accepted: the
// first month still to come whose amount or pay-by date is no longer what
// they agreed to.
type emiTermsChanged struct {
	before, after models.EMIPayerDue
	// The amount a month before and after, set by the caller.
	monthlyBefore, monthlyAfter models.Money
}

// loadUnbilledEMIPayerDues is the months still to come, in order. Months the
// card has billed are never rewritten, so they cannot change under anybody.
func loadUnbilledEMIPayerDues(db *gorm.DB, payerID uint) ([]models.EMIPayerDue, error) {
	dues := []models.EMIPayerDue{}
	err := db.Where("payer_id = ? AND split_bill_id IS NULL", payerID).
		Order("seq ASC").Find(&dues).Error
	return dues, err
}

// emiTermsChange compares the months to come before and after an edit. A save
// that left every one of them as it was changed nothing the friend agreed to,
// whatever the form sent.
func emiTermsChange(before, after []models.EMIPayerDue) (emiTermsChanged, bool) {
	was := make(map[uint]models.EMIPayerDue, len(before))
	for _, due := range before {
		was[due.ID] = due
	}
	for _, due := range after {
		old, ok := was[due.ID]
		if !ok {
			continue
		}
		if old.Amount != due.Amount || models.CalendarDay(old.PayBy) != models.CalendarDay(due.PayBy) {
			return emiTermsChanged{before: old, after: due}, true
		}
	}
	return emiTermsChanged{}, false
}

// notifyEMIPayerTermsChanged tells a friend who accepted that the amount or
// the pay-by date is no longer what they said yes to, with what it was and
// what it is now. It goes out even when they turned the monthly reminders
// off: that switch stops the nagging, not news about what they owe.
func notifyEMIPayerTermsChanged(db *gorm.DB, payer models.EMIPlanPayer, plan models.CardEMIPlan, change emiTermsChanged, now time.Time) {
	if payer.CounterpartyUserID == nil {
		return
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return
	}
	label := emiDueLabel(change.after.Seq, plan.TenureMonths)
	var parts []string
	switch {
	case change.monthlyBefore != change.monthlyAfter:
		parts = append(parts, fmt.Sprintf("Now %s a month, was %s.",
			rupeesForCopy(change.monthlyAfter), rupeesForCopy(change.monthlyBefore)))
	case change.before.Amount != change.after.Amount:
		// Only the extra on the first month moved.
		parts = append(parts, fmt.Sprintf("%s is now %s, was %s.",
			label, rupeesForCopy(change.after.Amount), rupeesForCopy(change.before.Amount)))
	}
	if models.CalendarDay(change.before.PayBy) != models.CalendarDay(change.after.PayBy) {
		parts = append(parts, fmt.Sprintf("%s is now due on %s, was %s.",
			label, dateForCopy(change.after.PayBy, now), dateForCopy(change.before.PayBy, now)))
	}
	if err := createEMINotification(db, models.Notification{
		UserID: *payer.CounterpartyUserID, Type: emiNotificationChanged,
		Title:     fmt.Sprintf("%s changed your EMI", displayNameForUser(owner)),
		Body:      strings.TrimSpace(plan.Title) + " · " + strings.Join(parts, " "),
		ActionURL: emiRequestActionURL(payer.ID),
		Amount:    moneyPointer(change.after.Amount),
		DueDate:   datePointer(change.after.PayBy),
	}); err != nil {
		log.Printf("emi payer %d: could not tell the friend the terms changed: %v", payer.ID, err)
	}
}

// notifyEMIPayerAskedForRest tells the friend the months still to come are one
// amount now, and by when. Why is the owner's business: the friend is never
// told about the card. It goes out even with reminders off, like any other
// change to what they owe. What they had paid ahead is taken off; when that
// covers it all there is nothing to ask for.
func notifyEMIPayerAskedForRest(db *gorm.DB, payer models.EMIPlanPayer, plan models.CardEMIPlan, rest models.EMIPayerDue, now time.Time) {
	if payer.CounterpartyUserID == nil {
		return
	}
	var dues []models.EMIPayerDue
	if err := db.Where("payer_id = ?", payer.ID).Order("seq ASC").Find(&dues).Error; err != nil {
		log.Printf("emi payer %d: could not tell the friend the rest was asked for: %v", payer.ID, err)
		return
	}
	progress, err := loadEMIPayerProgress(db, payer, dues)
	if err != nil {
		log.Printf("emi payer %d: could not tell the friend the rest was asked for: %v", payer.ID, err)
		return
	}
	rest.Amount -= progress[rest.ID].Paid + progress[rest.ID].Pending
	if rest.Amount <= 0 {
		return
	}
	var owner models.User
	if err := db.First(&owner, payer.UserID).Error; err != nil {
		return
	}
	if err := createEMINotification(db, models.Notification{
		UserID: *payer.CounterpartyUserID, Type: emiNotificationChanged,
		Title: fmt.Sprintf("%s asked for the rest of the EMI", displayNameForUser(owner)),
		Body: fmt.Sprintf("%s · %s for %s, by %s. It takes the place of the months still to come.",
			strings.TrimSpace(plan.Title), rupeesForCopy(rest.Amount),
			emiDueLabelFor(rest, plan.TenureMonths), dateForCopy(rest.PayBy, now)),
		ActionURL: emiDueActionURL(payer.ID, rest.ID),
		Amount:    moneyPointer(rest.Amount),
		DueDate:   datePointer(rest.PayBy),
	}); err != nil {
		log.Printf("emi payer %d: could not tell the friend the rest was asked for: %v", payer.ID, err)
	}
}

func emiPayerPlanAndFriend(db *gorm.DB, payer models.EMIPlanPayer) (models.CardEMIPlan, string, bool) {
	var plan models.CardEMIPlan
	if err := db.First(&plan, payer.PlanID).Error; err != nil {
		return plan, "", false
	}
	var friend models.SplitFriend
	if err := db.Where("id = ?", payer.FriendID).Limit(1).Find(&friend).Error; err != nil {
		return plan, "", false
	}
	return plan, fallbackSplitFriendName(friend), true
}

// emiReminderCopy writes the reminders. The wording stays factual — "due",
// "overdue by 6 days" — and never offers to pay: Finnri does not move money.
type emiReminderCopy struct {
	plan   models.CardEMIPlan
	owner  string
	friend string
	now    time.Time
	// What was set against the owner's own EMI with this friend, by due.
	adjusted map[uint][]emiDueAdjustmentView
}

func (r emiReminderCopy) payer(due models.EMIPayerDue, stage, today string) (string, string) {
	label := emiDueLabelFor(due, r.plan.TenureMonths)
	amount := rupeesForCopy(due.Amount)
	what := strings.TrimSpace(r.plan.Title)
	when := dateForCopy(due.PayBy, r.now)
	// Why it is less than the month's full amount.
	after := emiAdjustedCopy(r.adjusted[due.ID])
	if after != "" {
		after = ", " + after
	}
	switch stage {
	case models.EMIReminderDueSoon:
		return fmt.Sprintf("%s to %s", label, r.owner),
			fmt.Sprintf("%s for %s is due on %s%s.", amount, what, when, after)
	case models.EMIReminderDue:
		return fmt.Sprintf("%s to %s is due today", label, r.owner),
			fmt.Sprintf("%s for %s%s. Mark it paid once you have sent it.", amount, what, after)
	default:
		return fmt.Sprintf("%s to %s is overdue", label, r.owner),
			fmt.Sprintf("%s for %s was due on %s%s. %s.", amount, what, when, after, overdueByCopy(daysBetween(due.PayBy, today)))
	}
}

func (r emiReminderCopy) nudge(due models.EMIPayerDue, reason, today string) (string, string) {
	label := emiDueLabelFor(due, r.plan.TenureMonths)
	when := dateForCopy(due.PayBy, r.now)
	tense := "is due"
	if today > due.PayBy {
		tense = "was due"
	}
	body := fmt.Sprintf("%s · %s %s %s. Nudge %s on WhatsApp?", label, rupeesForCopy(due.Amount), tense, when, r.friend)

	switch reason {
	case emiNudgeUnseen:
		return fmt.Sprintf("%s hasn't seen the reminder", r.friend), body
	case emiNudgeOverdue:
		return emiNudgeOverdueTitle(due, r.friend), body
	case emiReachNotOnFinnri:
		return fmt.Sprintf("%s is not on Finnri yet", r.friend), body
	case emiReachNotAccepted:
		return fmt.Sprintf("%s has not accepted the EMI yet", r.friend), body
	case emiReachRemindersOff:
		return fmt.Sprintf("%s turned off EMI reminders", r.friend), body
	default:
		return fmt.Sprintf("%s's notifications are off", r.friend), body
	}
}

func emiNudgeOverdueTitle(due models.EMIPayerDue, friend string) string {
	if due.LastSeq != nil {
		return fmt.Sprintf("The rest of the EMI from %s is overdue", friend)
	}
	return fmt.Sprintf("EMI %d from %s is overdue", due.Seq, friend)
}

func overdueByCopy(days int) string {
	if days <= 1 {
		return "Overdue by 1 day"
	}
	return fmt.Sprintf("Overdue by %d days", days)
}

// resolveEMIDueNotifications marks the reminders of some dues as done: the
// month was paid, or the owner acted on the suggestion. With no stages it
// clears every reminder of those dues, on both people's lists.
//
// The error matters to a caller inside a transaction (see
// resolveNotificationsChecked); everybody else may drop it, because clearing a
// reminder never fails the action that made it unnecessary.
func resolveEMIDueNotifications(db *gorm.DB, dueIDs []uint, stages []string) error {
	if len(dueIDs) == 0 {
		return nil
	}
	sent := db.Model(&models.EMIPayerReminder{}).Select("notification_id").
		Where("due_id IN ? AND notification_id IS NOT NULL", dueIDs)
	if len(stages) > 0 {
		sent = sent.Where("stage IN ?", stages)
	}
	return resolveNotificationsChecked(db.Where("id IN (?)", sent))
}

// resolveEMIPayerNotifications clears everything still asking about a payer:
// the request, and every reminder of every month. For when the arrangement is
// over — declined, removed, left.
func resolveEMIPayerNotifications(db *gorm.DB, payer models.EMIPlanPayer) error {
	if err := resolveNotificationsChecked(db.
		Where("type = ? AND action_url = ?", emiNotificationRequest, emiRequestActionURL(payer.ID))); err != nil {
		return err
	}
	var dueIDs []uint
	if err := db.Model(&models.EMIPayerDue{}).Where("payer_id = ?", payer.ID).
		Pluck("id", &dueIDs).Error; err != nil {
		return err
	}
	return resolveEMIDueNotifications(db, dueIDs, nil)
}

// syncEMIPayerResolutions clears the reminders of months a group's settlements
// now cover. Called when a settlement is recorded or answered in a group, so
// "I've paid" stops the reminder at once instead of at the next tick. A group
// that is not an EMI group costs one indexed lookup.
func syncEMIPayerResolutions(db *gorm.DB, groupID uint, now time.Time) {
	if groupID == 0 {
		return
	}
	var payers []models.EMIPlanPayer
	if err := db.Where("group_id = ?", groupID).Find(&payers).Error; err != nil {
		return
	}
	today := indiaToday(now)
	for _, payer := range payers {
		var dues []models.EMIPayerDue
		if err := db.Where("payer_id = ?", payer.ID).Find(&dues).Error; err != nil {
			continue
		}
		progress, err := loadEMIPayerProgress(db, payer, dues)
		if err != nil {
			continue
		}
		var covered []uint
		for _, due := range dues {
			if emiDueCovered(emiDueState(due, progress[due.ID], today)) {
				covered = append(covered, due.ID)
			}
		}
		_ = resolveEMIDueNotifications(db, covered, nil)
	}
}

// stopEMIPayerForLeavingMember is the friend leaving the plan's group, or
// archiving their row for the owner: reminders stop and the owner is told.
// What was already billed stays owed in the owner's record.
func stopEMIPayerForLeavingMember(db *gorm.DB, groupID, memberUserID uint) {
	var payers []models.EMIPlanPayer
	if err := db.Where("group_id = ? AND counterparty_user_id = ? AND status IN ?", groupID, memberUserID,
		[]string{models.EMIPayerPending, models.EMIPayerAccepted}).
		Find(&payers).Error; err != nil {
		return
	}
	for _, payer := range payers {
		stopped := false
		err := db.Transaction(func(tx *gorm.DB) error {
			changed, err := closeEMIPayer(tx, payer, models.EMIPayerStopped)
			stopped = changed
			if err == nil && changed {
				_, _, err = endEMIOffsetAgreement(tx, payer.UserID, memberUserID)
			}
			return err
		})
		if err != nil || !stopped {
			continue
		}
		payer.Status = models.EMIPayerStopped
		notifyEMIPayerStopped(db, payer, emiStoppedLeft)
	}
}

// closeEMIPayer moves a payer who was still being asked or reminded to a
// status where they are not — declined, or stopped. Their reminders and the
// owner's suggestions are done, and the months the card has not billed yet are
// dropped: from here those are the owner's own, so they must not sit on the
// schedule looking owed. Months already billed stay as they were.
//
// Status-guarded, so two taps cannot both win; it reports whether this call
// was the one that changed it.
func closeEMIPayer(tx *gorm.DB, payer models.EMIPlanPayer, status string) (bool, error) {
	from := []string{models.EMIPayerPending, models.EMIPayerAccepted}
	if status == models.EMIPayerDeclined {
		from = []string{models.EMIPayerPending}
	}
	changes := map[string]any{"status": status}
	if status == models.EMIPayerDeclined {
		changes["responded_at"] = time.Now()
	}
	result := tx.Model(&models.EMIPlanPayer{}).
		Where("id = ? AND status IN ?", payer.ID, from).
		Updates(changes)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	if err := resolveEMIPayerNotifications(tx, payer); err != nil {
		return false, err
	}
	return true, deleteUnbilledEMIPayerDues(tx, payer.ID)
}

// stopEMIPayersForArchivedOwnerRow is the payer archiving their own friend row
// for a plan's owner. That is walking away from the arrangement, the same as
// leaving its group: reminders stop and the owner is told.
func stopEMIPayersForArchivedOwnerRow(db *gorm.DB, payerUserID, friendID uint) {
	var friend models.SplitFriend
	if err := db.Where("id = ? AND user_id = ?", friendID, payerUserID).Limit(1).Find(&friend).Error; err != nil ||
		friend.LinkedUserID == nil {
		return
	}
	var groupIDs []uint
	if err := db.Model(&models.EMIPlanPayer{}).
		Where("user_id = ? AND counterparty_user_id = ? AND status IN ?", *friend.LinkedUserID, payerUserID,
			[]string{models.EMIPayerPending, models.EMIPayerAccepted}).
		Pluck("group_id", &groupIDs).Error; err != nil {
		return
	}
	for _, groupID := range groupIDs {
		stopEMIPayerForLeavingMember(db, groupID, payerUserID)
	}
}

// endEMIPayersForArchivedGroup runs inside the transaction that deletes a
// group. The group's bills go with it, so the dues that pointed at them go
// too — a due must never outlive its bill — and the payer ends.
func endEMIPayersForArchivedGroup(tx *gorm.DB, groupID uint) error {
	var payers []models.EMIPlanPayer
	if err := tx.Where("group_id = ?", groupID).Find(&payers).Error; err != nil {
		return err
	}
	for _, payer := range payers {
		if err := resolveEMIPayerNotifications(tx, payer); err != nil {
			return err
		}
		var dues []models.EMIPayerDue
		if err := tx.Where("payer_id = ?", payer.ID).Find(&dues).Error; err != nil {
			return err
		}
		// Read before the group's settlements go. A billed month the friend
		// never covered is owed by nobody once its bill is deleted, so its
		// entry goes back to being the owner's own spending. A month they
		// paid stays theirs.
		progress, err := loadEMIPayerProgress(tx, payer, dues)
		if err != nil {
			return err
		}
		dueIDs := make([]uint, 0, len(dues))
		var unpaidInstallments []uint
		for _, due := range dues {
			dueIDs = append(dueIDs, due.ID)
			if due.InstallmentID != nil && due.SplitBillID != nil && progress[due.ID].Paid+progress[due.ID].Pending < due.Amount {
				unpaidInstallments = append(unpaidInstallments, *due.InstallmentID)
			}
		}
		if len(unpaidInstallments) > 0 {
			if err := tx.Model(&models.Entry{}).
				Where("user_id = ? AND purpose_type = ?", payer.UserID, friendEMIPurposeType).
				Where("id IN (?)", tx.Model(&models.CardEMIInstallment{}).Select("entry_id").
					Where("id IN ? AND entry_id IS NOT NULL", unpaidInstallments)).
				Update("purpose_type", "").Error; err != nil {
				return err
			}
		}
		// Every adjustment made here goes, billed or not: this group's half is
		// deleted with it, so the other half cannot stay.
		if err := undoEMIOffsetsForGroup(tx, groupID); err != nil {
			return err
		}
		if payer.CounterpartyUserID != nil {
			if _, _, err := endEMIOffsetAgreement(tx, payer.UserID, *payer.CounterpartyUserID); err != nil {
				return err
			}
		}
		if err := deleteEMIPayerDues(tx, dueIDs); err != nil {
			return err
		}
		if err := tx.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
			Update("status", models.EMIPayerEnded).Error; err != nil {
			return err
		}
	}
	return nil
}

// endEMIPayersForArchivedFriend runs inside the transaction that archives a
// friend row. As the owner's row for a payer, archiving it removes the payer.
func endEMIPayersForArchivedFriend(tx *gorm.DB, ownerID, friendID uint) error {
	var payers []models.EMIPlanPayer
	if err := tx.Where("user_id = ? AND friend_id = ? AND status <> ?", ownerID, friendID, models.EMIPayerEnded).
		Find(&payers).Error; err != nil {
		return err
	}
	for index := range payers {
		if err := endEMIPayer(tx, &payers[index]); err != nil {
			return err
		}
		if other := payers[index].CounterpartyUserID; other != nil {
			if _, _, err := endEMIOffsetAgreement(tx, ownerID, *other); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleteEMIPayerDataForUser clears the friend's-EMI rows ahead of an account
// being deleted, child rows first.
//
// As the owner: every payer on their plans goes, with its dues and reminders,
// before the plans, instalments, groups and friend rows those point at. As the
// payer of somebody else's plan: the arrangement stays for its owner, who is
// owed the money either way, but it no longer names an account — so it reads
// as "not on Finnri" and the owner is offered the nudge.
func deleteEMIPayerDataForUser(tx *gorm.DB, userID uint) error {
	if err := deleteEMIOffsetDataForUser(tx, userID); err != nil {
		return err
	}
	var payerIDs []uint
	if err := tx.Model(&models.EMIPlanPayer{}).Where("user_id = ?", userID).
		Pluck("id", &payerIDs).Error; err != nil {
		return err
	}
	if len(payerIDs) > 0 {
		var dueIDs []uint
		if err := tx.Model(&models.EMIPayerDue{}).Where("payer_id IN ?", payerIDs).
			Pluck("id", &dueIDs).Error; err != nil {
			return err
		}
		if err := deleteEMIPayerDues(tx, dueIDs); err != nil {
			return err
		}
		if err := tx.Where("id IN ?", payerIDs).Delete(&models.EMIPlanPayer{}).Error; err != nil {
			return err
		}
	}

	// Reminders that point at this person's notifications keep their place in
	// the cap; they just stop naming a row that is about to go.
	if err := tx.Model(&models.EMIPayerReminder{}).
		Where("notification_id IN (?)", tx.Model(&models.Notification{}).Select("id").Where("user_id = ?", userID)).
		Update("notification_id", nil).Error; err != nil {
		return err
	}
	return tx.Model(&models.EMIPlanPayer{}).
		Where("counterparty_user_id = ?", userID).
		Updates(map[string]any{
			"counterparty_user_id": nil,
			"status": gorm.Expr("CASE WHEN status = ? THEN ? ELSE status END",
				models.EMIPayerAccepted, models.EMIPayerPending),
			"requested_at":        nil,
			"request_reminded_at": nil,
			"reminders_muted":     false,
		}).Error
}

// linkEMIPayersForJoinedMember runs when somebody accepts the invite to a
// group. If that group holds an EMI the owner put them on, they have an
// account now, so the request to accept it is sent — joining the group is not
// the same as agreeing to pay.
func linkEMIPayersForJoinedMember(db *gorm.DB, groupID, friendID uint, now time.Time) {
	var payers []models.EMIPlanPayer
	if err := db.Where("group_id = ? AND friend_id = ? AND status = ?", groupID, friendID, models.EMIPayerPending).
		Find(&payers).Error; err != nil {
		return
	}
	for index := range payers {
		if err := reachEMIPayer(db, &payers[index], now, false); err != nil {
			log.Printf("emi payer %d: could not reach the friend: %v", payers[index].ID, err)
		}
	}
}
