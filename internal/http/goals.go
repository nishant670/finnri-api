package http

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Savings goals (B2). See models.Goal for what a goal is and what counts
// towards it. Everything here is rules over the user's own rows: free.

const (
	maxGoalsPerUser       = 50
	maxGoalNameLength     = 60
	maxGoalEmojiLength    = 16
	goalHistoryMonths     = 6
	maxGoalAmountInRupees = 1_000_000_000 // ₹100 crore: past any real goal
)

type goalInput struct {
	Name           string        `json:"name"`
	Emoji          string        `json:"emoji"`
	Kind           string        `json:"kind"`
	TargetAmount   models.Money  `json:"target_amount"`
	TargetDate     *string       `json:"target_date"`
	MonthlyAmount  *models.Money `json:"monthly_amount"`
	StartingAmount models.Money  `json:"starting_amount"`
}

type goalPatchInput struct {
	Status *string `json:"status"`
	Pinned *bool   `json:"pinned"`
}

// GoalView is a goal with where it stands.
type GoalView struct {
	models.Goal
	Progress GoalProgress `json:"progress"`
}

// GoalMonth is one month of a goal's history: the net set aside that month.
type GoalMonth struct {
	Month    string       `json:"month"`
	SetAside models.Money `json:"set_aside"`
}

// GoalLinkedInvestment is a recurring investment counting towards a goal.
type GoalLinkedInvestment struct {
	ID              uint         `json:"id"`
	Name            string       `json:"name"`
	Amount          models.Money `json:"amount"`
	BillingInterval string       `json:"billing_interval"`
	Status          string       `json:"status"`
}

type GoalDetailResponse struct {
	Goal        GoalView               `json:"goal"`
	Months      []GoalMonth            `json:"months"`
	Investments []GoalLinkedInvestment `json:"investments"`
	// Pledges are the category budgets lowered for this goal (B4b).
	Pledges []GoalPledge `json:"pledges"`
	// Leaks are last month's money-check leaks that concern this goal: up to
	// five, biggest first, none the user already decided.
	Leaks []MoneyCheckFinding `json:"leaks"`
}

func goalToday() time.Time {
	return time.Now().In(indiaLocation())
}

// normalize cleans the input in place and returns what is wrong with it.
// today decides the earliest month a target date may be.
func (input *goalInput) normalize(today time.Time, storedDate *string) map[string]string {
	fields := map[string]string{}

	input.Name = strings.Join(strings.Fields(input.Name), " ")
	if input.Name == "" {
		fields["name"] = "is required"
	} else if utf8.RuneCountInString(input.Name) > maxGoalNameLength {
		fields["name"] = "must be at most 60 characters"
	}
	input.Emoji = strings.TrimSpace(input.Emoji)
	if utf8.RuneCountInString(input.Emoji) > maxGoalEmojiLength {
		fields["emoji"] = "must be at most 16 characters"
	}
	input.Kind = strings.ToLower(strings.TrimSpace(input.Kind))
	if input.Kind == "" {
		input.Kind = "other"
	} else if !containsString(models.GoalKinds, input.Kind) {
		fields["kind"] = "must be one of " + strings.Join(models.GoalKinds, ", ")
	}

	maxAmount := models.Money(maxGoalAmountInRupees * 100)
	if !input.TargetAmount.IsPositive() {
		fields["target_amount"] = "must be greater than zero"
	} else if input.TargetAmount > maxAmount {
		fields["target_amount"] = "is too large"
	}
	if input.StartingAmount < 0 {
		fields["starting_amount"] = "must not be negative"
	} else if input.StartingAmount > maxAmount {
		fields["starting_amount"] = "is too large"
	}
	if input.MonthlyAmount != nil {
		switch {
		case !input.MonthlyAmount.IsPositive():
			fields["monthly_amount"] = "must be greater than zero"
		case input.TargetAmount.IsPositive() && *input.MonthlyAmount > input.TargetAmount:
			fields["monthly_amount"] = "must not be more than the target"
		}
	}

	input.TargetDate = cleanGoalMonth(input.TargetDate, today, storedDate, fields)
	if input.TargetDate == nil && input.MonthlyAmount == nil {
		if _, bad := fields["target_date"]; !bad {
			fields["target_date"] = "give a month to reach it by, or a monthly amount"
		}
	}
	return fields
}

// cleanGoalMonth accepts YYYY-MM or YYYY-MM-DD and stores the last day of
// that month: a goal is "by Dec 2027", not by a day. The month may not be in
// the past, unless it is the one already stored (an old goal can still be
// renamed after its month).
func cleanGoalMonth(value *string, today time.Time, stored *string, fields map[string]string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	var parsed time.Time
	var err error
	if len(trimmed) == len("2006-01") {
		parsed, err = time.Parse("2006-01", trimmed)
	} else {
		parsed, err = time.Parse("2006-01-02", trimmed)
	}
	if err != nil {
		fields["target_date"] = "must use YYYY-MM"
		return nil
	}
	last := time.Date(parsed.Year(), parsed.Month()+1, 0, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	if stored != nil && *stored == last {
		return &last
	}
	if monthIndex(parsed) < monthIndex(today) {
		fields["target_date"] = "must not be in the past"
		return nil
	}
	if parsed.Year() > today.Year()+50 {
		fields["target_date"] = "is too far ahead"
		return nil
	}
	return &last
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func (input goalInput) apply(goal *models.Goal) {
	goal.Name = input.Name
	goal.Emoji = input.Emoji
	goal.Kind = input.Kind
	goal.TargetAmount = input.TargetAmount
	goal.TargetDate = input.TargetDate
	goal.MonthlyAmount = input.MonthlyAmount
	goal.StartingAmount = input.StartingAmount
}

// goalContributionRow is one goal's linked money, signed: set-asides and
// investment instalments add, take-outs subtract.
type goalContributionRow struct {
	GoalID      uint
	Total       models.Money
	BeforeMonth models.Money
	Month       models.Money
}

// goalContributionEntries is the rows that can count towards a goal. The goal
// link is only ever written on these (see entryGoalProblem); the filter is
// here too so a row that slipped through never moves a bar.
func goalContributionEntries(db *gorm.DB, userID uint) *gorm.DB {
	return db.Model(&models.Entry{}).
		Where("user_id = ? AND goal_id IS NOT NULL AND LOWER(type) IN ('expense', 'income')", userID).
		Where("(" + savingsEntryCondition + " OR " + investmentEntryCondition + ")")
}

func loadGoalContributions(db *gorm.DB, userID uint, goalIDs []uint, today time.Time) (map[uint]goalContributionRow, error) {
	result := map[uint]goalContributionRow{}
	if len(goalIDs) == 0 {
		return result, nil
	}
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	start := monthStart.Format("2006-01-02")
	end := monthStart.AddDate(0, 1, -1).Format("2006-01-02")
	signed := "CASE WHEN LOWER(type) = 'income' THEN -amount ELSE amount END"
	var rows []goalContributionRow
	if err := goalContributionEntries(db, userID).
		Select(`goal_id,
			COALESCE(SUM(`+signed+`), 0) AS total,
			COALESCE(SUM(CASE WHEN date < ? THEN `+signed+` ELSE 0 END), 0) AS before_month,
			COALESCE(SUM(CASE WHEN date >= ? AND date <= ? THEN `+signed+` ELSE 0 END), 0) AS month`,
			start, start, end).
		Where("goal_id IN ?", goalIDs).
		Group("goal_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.GoalID] = row
	}
	return result, nil
}

func goalViews(db *gorm.DB, userID uint, goals []models.Goal, today time.Time) ([]GoalView, error) {
	ids := make([]uint, len(goals))
	for index, goal := range goals {
		ids[index] = goal.ID
	}
	contributions, err := loadGoalContributions(db, userID, ids, today)
	if err != nil {
		return nil, err
	}
	views := make([]GoalView, len(goals))
	for index, goal := range goals {
		row := contributions[goal.ID]
		views[index] = GoalView{Goal: goal, Progress: computeGoalProgress(goalProgressInput{
			Goal: goal, Contributed: row.Total, ContributedBeforeMonth: row.BeforeMonth,
			MonthSetAside: row.Month, Today: today,
		})}
	}
	return views, nil
}

func goalView(db *gorm.DB, userID uint, goal models.Goal) (GoalView, error) {
	views, err := goalViews(db, userID, []models.Goal{goal}, goalToday())
	if err != nil {
		return GoalView{}, err
	}
	return views[0], nil
}

// goalStatusRank orders the list: pinned first, then active, paused, done,
// archived; newest first within each.
func goalStatusRank(status string) int {
	switch status {
	case models.GoalStatusActive:
		return 0
	case models.GoalStatusPaused:
		return 1
	case models.GoalStatusAchieved:
		return 2
	default:
		return 3
	}
}

func loadOwnedGoal(c *gin.Context, userID uint) (models.Goal, bool) {
	var goal models.Goal
	id, ok := parseUintParam(c, "id")
	if !ok {
		return goal, false
	}
	err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&goal).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "goal_not_found"})
		return goal, false
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return goal, false
	}
	return goal, true
}

// listGoals returns the user's goals with their progress. Archived goals are
// left out unless ?status=all.
func (s *Server) listGoals(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	query := database.DB.Where("user_id = ?", userID)
	if c.Query("status") != "all" {
		query = query.Where("status <> ?", models.GoalStatusArchived)
	}
	var goals []models.Goal
	if err := query.Order("created_at desc, id desc").Find(&goals).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_goals"}, "failed_list_goals", err)
		return
	}
	sort.SliceStable(goals, func(i, j int) bool {
		if goals[i].Pinned != goals[j].Pinned {
			return goals[i].Pinned
		}
		return goalStatusRank(goals[i].Status) < goalStatusRank(goals[j].Status)
	})
	views, err := goalViews(database.DB, userID, goals, goalToday())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_goals"}, "failed_list_goals", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"goals": views})
}

// createGoal makes a goal. The first active goal is pinned, so Home shows it
// without another step.
func (s *Server) createGoal(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input goalInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.normalize(goalToday(), nil); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_goal", "fields": fields})
		return
	}

	goal := models.Goal{UserID: userID, Status: models.GoalStatusActive}
	input.apply(&goal)
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&models.Goal{}).Where("user_id = ?", userID).Count(&count).Error; err != nil {
			return err
		}
		if count >= maxGoalsPerUser {
			return errGoalLimit
		}
		return tx.Create(&goal).Error
	})
	if err == nil {
		// Pin it when nothing else is. One statement, so two creates at once
		// cannot both pin; the loser simply stays unpinned.
		result := database.DB.Exec(`UPDATE goals SET pinned = TRUE
			WHERE id = ? AND NOT EXISTS (SELECT 1 FROM goals WHERE user_id = ? AND pinned)`, goal.ID, userID)
		if result.Error != nil && !isUniqueViolation(result.Error) {
			err = result.Error
		} else if result.Error == nil && result.RowsAffected == 1 {
			goal.Pinned = true
		}
	}
	if errors.Is(err, errGoalLimit) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error": "invalid_goal", "fields": gin.H{"name": "you have reached the limit of 50 goals"},
		})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_goal"}, "failed_create_goal", err)
		return
	}
	view, err := goalView(database.DB, userID, goal)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	c.JSON(http.StatusCreated, view)
}

var errGoalLimit = errors.New("goal limit reached")

func (s *Server) getGoal(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	today := goalToday()
	view, err := goalView(database.DB, userID, goal)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	months, err := loadGoalMonths(database.DB, userID, goal.ID, today)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	var subscriptions []models.Subscription
	if err := database.DB.Where("user_id = ? AND goal_id = ?", userID, goal.ID).
		Order("id").Find(&subscriptions).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	investments := make([]GoalLinkedInvestment, len(subscriptions))
	for index, subscription := range subscriptions {
		investments[index] = GoalLinkedInvestment{
			ID: subscription.ID, Name: subscription.Name, Amount: subscription.Amount,
			BillingInterval: subscription.BillingInterval, Status: subscription.Status,
		}
	}
	now := pledgeNow()
	pledges, err := loadGoalPledges(database.DB, userID, goal.ID, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	leaks, err := buildGoalLeaks(userID, goal.ID, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	c.JSON(http.StatusOK, GoalDetailResponse{
		Goal: view, Months: months, Investments: investments, Pledges: pledges, Leaks: leaks,
	})
}

// loadGoalMonths is the net set aside in each of the last six months, oldest
// first, this month included. Worked out in Go so it reads the same in both
// SQL dialects.
func loadGoalMonths(db *gorm.DB, userID, goalID uint, today time.Time) ([]GoalMonth, error) {
	first := time.Date(today.Year(), today.Month()-(goalHistoryMonths-1), 1, 0, 0, 0, 0, time.UTC)
	var entries []models.Entry
	if err := goalContributionEntries(db, userID).
		Select("id", "type", "amount", "date").
		Where("goal_id = ? AND date >= ?", goalID, first.Format("2006-01-02")).
		Find(&entries).Error; err != nil {
		return nil, err
	}
	months := make([]GoalMonth, goalHistoryMonths)
	position := map[string]int{}
	for index := range months {
		month := first.AddDate(0, index, 0).Format("2006-01")
		months[index] = GoalMonth{Month: month}
		position[month] = index
	}
	for _, entry := range entries {
		if len(entry.Date) < 7 {
			continue
		}
		index, ok := position[entry.Date[:7]]
		if !ok {
			continue
		}
		if strings.EqualFold(entry.Type, "income") {
			months[index].SetAside -= entry.Amount
		} else {
			months[index].SetAside += entry.Amount
		}
	}
	return months, nil
}

func (s *Server) updateGoal(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	var input goalInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.normalize(goalToday(), goal.TargetDate); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_goal", "fields": fields})
		return
	}
	input.apply(&goal)
	// Only the details: a pin or pause that landed since the load stays.
	if err := database.DB.Model(&goal).
		Select("name", "emoji", "kind", "target_amount", "target_date", "monthly_amount", "starting_amount", "updated_at").
		Updates(&goal).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_goal"}, "failed_update_goal", err)
		return
	}
	if err := database.DB.First(&goal, goal.ID).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	view, err := goalView(database.DB, userID, goal)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// patchGoal pins, pauses, resumes, marks done or archives a goal.
func (s *Server) patchGoal(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	var input goalPatchInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if input.Status == nil && input.Pinned == nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_goal", "fields": gin.H{"status": "give status or pinned"}})
		return
	}
	if input.Status != nil {
		status := strings.ToLower(strings.TrimSpace(*input.Status))
		if !containsString(models.GoalStatuses, status) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_goal", "fields": gin.H{"status": "must be one of " + strings.Join(models.GoalStatuses, ", ")}})
			return
		}
		if status == models.GoalStatusAchieved && goal.Status != models.GoalStatusAchieved {
			now := time.Now().UTC()
			goal.AchievedAt = &now
		} else if status != models.GoalStatusAchieved {
			goal.AchievedAt = nil
		}
		goal.Status = status
	}
	pin := input.Pinned != nil && *input.Pinned
	unpin := input.Pinned != nil && !*input.Pinned
	if goal.Status == models.GoalStatusArchived {
		if pin {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_goal", "fields": gin.H{"pinned": "an archived goal cannot be pinned"}})
			return
		}
		unpin = goal.Pinned
	}

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		wasPinned := goal.Pinned
		if pin && !goal.Pinned {
			if err := tx.Model(&models.Goal{}).Where("user_id = ? AND pinned", userID).Update("pinned", false).Error; err != nil {
				return err
			}
			goal.Pinned = true
		}
		if unpin {
			goal.Pinned = false
		}
		// Only what this request changes: an edit to the details that lands
		// at the same moment keeps its name and amounts.
		if err := tx.Model(&goal).
			Select("status", "achieved_at", "pinned", "updated_at").
			Updates(&goal).Error; err != nil {
			return err
		}
		// Archiving the pinned goal hands Home to the next active one.
		if wasPinned && !goal.Pinned && goal.Status == models.GoalStatusArchived {
			return pinNextGoal(tx, userID, goal.ID)
		}
		return nil
	})
	if isUniqueViolation(err) {
		// Another pin landed at the same moment; the app reloads and shows it.
		c.JSON(http.StatusConflict, gin.H{"error": "goal_pin_conflict"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_goal"}, "failed_update_goal", err)
		return
	}
	view, err := goalView(database.DB, userID, goal)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_load_goal"}, "failed_load_goal", err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// pinNextGoal pins the newest active goal other than skipID, if there is one.
func pinNextGoal(tx *gorm.DB, userID, skipID uint) error {
	var next models.Goal
	err := tx.Where("user_id = ? AND id <> ? AND status = ?", userID, skipID, models.GoalStatusActive).
		Order("created_at desc, id desc").First(&next).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.Model(&models.Goal{}).Where("id = ?", next.ID).Update("pinned", true).Error
}

// deleteGoal removes the goal and keeps every transaction that counted
// towards it. The links are cleared here rather than left to the foreign
// keys: a key GORM made would be NO ACTION and block the delete.
func (s *Server) deleteGoal(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	var unlinked int64
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.Entry{}).
			Where("user_id = ? AND goal_id = ?", userID, goal.ID).
			Update("goal_id", nil)
		if result.Error != nil {
			return result.Error
		}
		unlinked = result.RowsAffected
		if err := tx.Model(&models.Subscription{}).
			Where("user_id = ? AND goal_id = ?", userID, goal.ID).
			Update("goal_id", nil).Error; err != nil {
			return err
		}
		// Pledge budgets stay, as ordinary budgets.
		if err := tx.Model(&models.Budget{}).
			Where("user_id = ? AND goal_id = ?", userID, goal.ID).
			Updates(map[string]any{"goal_id": nil, "pledge_amount": nil, "pledge_baseline": nil, "pledged_at": nil}).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ? AND user_id = ?", goal.ID, userID).Delete(&models.Goal{}).Error; err != nil {
			return err
		}
		if goal.Pinned {
			return pinNextGoal(tx, userID, goal.ID)
		}
		return nil
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_goal"}, "failed_delete_goal", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"unlinked": unlinked})
}

// entryFitsGoal says whether an entry can count towards a goal: a set-aside
// or a take-out (purpose savings), or an investment or its redemption.
func entryFitsGoal(entryType, purposeType, tag string) bool {
	kind := strings.ToLower(strings.TrimSpace(entryType))
	if kind != "expense" && kind != "income" {
		return false
	}
	purpose := strings.ToLower(strings.TrimSpace(purposeType))
	return purpose == savingsPurposeType || purpose == "investment" ||
		strings.EqualFold(strings.TrimSpace(tag), "Investment")
}

const entryGoalMessage = "can be set only on money set aside, taken out or invested"

// A set-aside is one person's money moved for their own goal; shared spending
// cannot be one, nor can an occasion's cost.
const savingsSplitMessage = "money set aside for a goal cannot be split"

func isSavingsPurpose(purposeType string) bool {
	return strings.EqualFold(strings.TrimSpace(purposeType), savingsPurposeType)
}

// entryGoalProblem is the field error for goal_id on an entry, or "".
func entryGoalProblem(userID, goalID uint, entryType, purposeType, tag string) (string, error) {
	if goalID == 0 {
		return "must be a positive integer", nil
	}
	if !entryFitsGoal(entryType, purposeType, tag) {
		return entryGoalMessage, nil
	}
	return goalOwnershipProblem(database.DB, userID, goalID)
}

func goalOwnershipProblem(db *gorm.DB, userID, goalID uint) (string, error) {
	var count int64
	if err := db.Model(&models.Goal{}).
		Where("id = ? AND user_id = ?", goalID, userID).
		Count(&count).Error; err != nil {
		return "", err
	}
	if count != 1 {
		return "must belong to the current user", nil
	}
	return "", nil
}

// loadSetAsideTotal is the net set aside in a window: set-asides less
// take-outs, never below zero. Only purpose savings counts; an SIP linked to
// a goal stays in "invested".
func loadSetAsideTotal(db *gorm.DB, userID uint, start, end string) (float64, error) {
	var row struct{ Total float64 }
	if err := db.Model(&models.Entry{}).
		Select("COALESCE(SUM(CASE WHEN LOWER(type) = 'income' THEN -amount ELSE amount END), 0) AS total").
		Where("user_id = ? AND date >= ? AND date <= ? AND LOWER(type) IN ('expense', 'income') AND "+savingsEntryCondition,
			userID, start, end).
		Scan(&row).Error; err != nil {
		return 0, err
	}
	if row.Total < 0 {
		return 0, nil
	}
	return row.Total, nil
}
