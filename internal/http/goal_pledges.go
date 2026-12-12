package http

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Goal pledges (B4b, decision P2). "Pledge ₹X a month" lowers a category
// budget to the category's usual less X and links it to the goal; the budget
// alerts that already exist do the reminding. A pledge budget is an ordinary
// monthly category budget plus goal_id, pledge_amount and pledge_baseline.

// GoalPledge is one pledge as the goal screen shows it.
type GoalPledge struct {
	BudgetID       uint         `json:"budget_id"`
	Category       string       `json:"category"`
	PledgeAmount   models.Money `json:"pledge_amount"`
	Baseline       models.Money `json:"baseline"`
	LimitAmount    models.Money `json:"limit_amount"`
	SpentThisMonth models.Money `json:"spent_this_month"`
}

type goalPledgeInput struct {
	Category     string       `json:"category"`
	PledgeAmount models.Money `json:"pledge_amount"`
	// Usual is the usual month the user was shown with the leak (the months
	// before the one that crept up). Optional. The budget starts from the
	// lower of it and today's baseline, so the month that caused the leak
	// never inflates the budget the pledge is cut from.
	Usual *models.Money `json:"usual"`
}

// pledgeNow is the clock for pledges, the money check's, so tests can pin it.
func pledgeNow() time.Time { return monthlyReviewNow().In(indiaLocation()) }

func pledgeCurrentMonth(now time.Time) (string, string) {
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	return start.Format(apiDateLayout), start.AddDate(0, 1, -1).Format(apiDateLayout)
}

func goalPledgeFrom(db *gorm.DB, budget models.Budget, now time.Time) (GoalPledge, error) {
	start, end := pledgeCurrentMonth(now)
	spent, err := budgetPeriodSpend(db, budget.UserID, budget, start, end)
	if err != nil {
		return GoalPledge{}, err
	}
	pledge := GoalPledge{
		BudgetID: budget.ID, Category: budget.Category, LimitAmount: budget.LimitAmount, SpentThisMonth: spent,
	}
	if budget.PledgeAmount != nil {
		pledge.PledgeAmount = *budget.PledgeAmount
	}
	if budget.PledgeBaseline != nil {
		pledge.Baseline = *budget.PledgeBaseline
	}
	return pledge, nil
}

func loadGoalPledges(db *gorm.DB, userID, goalID uint, now time.Time) ([]GoalPledge, error) {
	var budgets []models.Budget
	if err := db.Where("user_id = ? AND goal_id = ?", userID, goalID).Order("id").Find(&budgets).Error; err != nil {
		return nil, err
	}
	pledges := make([]GoalPledge, 0, len(budgets))
	for _, budget := range budgets {
		pledge, err := goalPledgeFrom(db, budget, now)
		if err != nil {
			return nil, err
		}
		pledges = append(pledges, pledge)
	}
	return pledges, nil
}

// pledgeBaseline is the category's usual: the median of the last three closed
// months, counting only months in which the user logged anything (a month
// before they started is not ₹0). ok is false without a month of history or
// with no spend in the category at all.
func pledgeBaseline(userID uint, category string, now time.Time) (models.Money, bool, error) {
	scope, err := newMoneyCheckScope(userID, now.Format("2006-01"), now.Location(), now)
	if err != nil {
		return 0, false, err
	}
	months := leakPriorMonths(scope)
	withData, hasData, err := leakMonthsWithData(userID, months)
	if err != nil || withData == 0 {
		return 0, false, err
	}
	values := make([]models.Money, len(months))
	for index, month := range months {
		total, err := budgetPeriodSpend(database.DB, userID, models.Budget{Category: category}, month.start, month.end)
		if err != nil {
			return 0, false, err
		}
		values[index] = total
	}
	baseline, _ := leakUsual(values, hasData)
	return baseline, baseline > 0, nil
}

var errPledgedToAnotherGoal = errors.New("category pledged to another goal")

// POST /v1/goals/:id/pledges
func (s *Server) createGoalPledge(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	var input goalPledgeInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	fields := gin.H{}
	category := strings.Join(strings.Fields(input.Category), " ")
	// As the app sends it (the finding's category): budgets match entries by
	// name, so "Food" stays "Food".
	switch {
	case category == "":
		fields["category"] = "is required"
	case utf8.RuneCountInString(category) > maxBudgetCategoryNameLength:
		fields["category"] = "must be at most 80 characters"
	}
	if !input.PledgeAmount.IsPositive() {
		fields["pledge_amount"] = "must be greater than zero"
	}
	if !leakGoalOpen(goal) {
		fields["goal"] = "is archived or already reached"
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_pledge", "fields": fields})
		return
	}

	now := pledgeNow()
	baseline, ok, err := pledgeBaseline(userID, category, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_pledge"}, "failed_create_pledge", err)
		return
	}
	if !ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_pledge", "fields": gin.H{"category": "not enough history"}})
		return
	}
	if input.Usual != nil && input.Usual.IsPositive() && *input.Usual < baseline {
		baseline = *input.Usual
	}
	limit := baseline - input.PledgeAmount
	if limit <= 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_pledge", "fields": gin.H{
			"pledge_amount": "must be less than your usual " + rupeesForCopy(baseline) + " a month",
		}})
		return
	}

	var budget models.Budget
	pledgedAt := time.Now().UTC()
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// An existing budget for the category is lowered, never raised; the
		// one already pledged to this goal first.
		var existing []models.Budget
		if err := tx.Where("user_id = ? AND active = ? AND period = ? AND LOWER(category) = LOWER(?)",
			userID, true, budgetPeriodMonthly, category).
			Order("id").Find(&existing).Error; err != nil {
			return err
		}
		if len(existing) == 0 {
			budget = models.Budget{
				UserID: userID, Name: category, Period: budgetPeriodMonthly, Category: category,
				LimitAmount: limit, Currency: "INR", AlertThresholdPercent: defaultBudgetAlertThreshold, Active: true,
			}
		} else {
			budget = existing[0]
			for _, candidate := range existing {
				if candidate.GoalID != nil && *candidate.GoalID == goal.ID {
					budget = candidate
					break
				}
			}
			switch {
			case budget.GoalID != nil && *budget.GoalID != goal.ID:
				// Pledged to another goal: moving it would quietly take that
				// goal's pledge away.
				return errPledgedToAnotherGoal
			case budget.GoalID != nil:
				// A new pledge for the same goal replaces the old one, up or
				// down, so the screen always adds up.
				budget.LimitAmount = limit
			case limit < budget.LimitAmount:
				// The user's own budget is lowered, never raised.
				budget.LimitAmount = limit
			}
		}
		pledge, base := input.PledgeAmount, baseline
		budget.GoalID, budget.PledgeAmount, budget.PledgeBaseline, budget.PledgedAt = &goal.ID, &pledge, &base, &pledgedAt
		return tx.Save(&budget).Error
	})
	if errors.Is(err, errPledgedToAnotherGoal) {
		c.JSON(http.StatusConflict, gin.H{"error": "pledged_to_another_goal",
			"fields": gin.H{"category": "is already pledged to another goal; stop that pledge first"}})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_pledge"}, "failed_create_pledge", err)
		return
	}
	pledge, err := goalPledgeFrom(database.DB, budget, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_pledge"}, "failed_create_pledge", err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"budget": budget, "pledge": pledge})
}

// DELETE /v1/goals/:id/pledges/:budgetId?keep_budget=true|false
// Unlinks the pledge; keep_budget=false (the default is true) also deletes
// the budget.
func (s *Server) deleteGoalPledge(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	goal, ok := loadOwnedGoal(c, userID)
	if !ok {
		return
	}
	budgetID, ok := parseUintParam(c, "budgetId")
	if !ok {
		return
	}
	keep := true
	switch strings.ToLower(strings.TrimSpace(c.Query("keep_budget"))) {
	case "", "true", "1":
	case "false", "0":
		keep = false
	default:
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_pledge", "fields": gin.H{"keep_budget": "must be true or false"}})
		return
	}
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var budget models.Budget
		if err := tx.Where("id = ? AND user_id = ? AND goal_id = ?", budgetID, userID, goal.ID).First(&budget).Error; err != nil {
			return err
		}
		if keep {
			return tx.Model(&models.Budget{}).Where("id = ? AND user_id = ?", budget.ID, userID).
				Updates(map[string]any{"goal_id": nil, "pledge_amount": nil, "pledge_baseline": nil, "pledged_at": nil}).Error
		}
		if err := tx.Where("user_id = ? AND budget_id = ?", userID, budget.ID).Delete(&models.BudgetAlert{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ? AND user_id = ?", budget.ID, userID).Delete(&models.Budget{}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "pledge_not_found"})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_pledge"}, "failed_delete_pledge", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
