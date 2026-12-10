package http

import (
	"testing"
	"time"

	"finnri/internal/models"
)

func goalRupees(value int64) models.Money { return models.Money(value * 100) }

func goalDate(value string) *string { return &value }

func goalMoney(value models.Money) *models.Money { return &value }

func TestGoalProgressDateGoalFixesTheMonthOnTheFirst(t *testing.T) {
	ist := indiaLocation()
	goal := models.Goal{
		TargetAmount: goalRupees(300000), TargetDate: goalDate("2027-12-31"),
		StartingAmount: goalRupees(10000), Status: models.GoalStatusActive,
		CreatedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, ist),
	}
	// 10 Dec 2026: Dec 2026 to Dec 2027 is 13 months; 2,90,000 / 13 rounds
	// up to ₹22,308 a month.
	progress := computeGoalProgress(goalProgressInput{Goal: goal, Today: time.Date(2026, 12, 10, 9, 0, 0, 0, ist)})
	if progress.MonthsLeft == nil || *progress.MonthsLeft != 13 {
		t.Fatalf("months left = %v", progress.MonthsLeft)
	}
	if progress.MonthNeeded != goalRupees(22308) {
		t.Fatalf("month needed = %v", progress.MonthNeeded)
	}
	if progress.State != goalStateOnTrack || progress.Percent != 3 || progress.Saved != goalRupees(10000) {
		t.Fatalf("progress = %+v", progress)
	}

	// Setting money aside this month does not move this month's amount.
	progress = computeGoalProgress(goalProgressInput{
		Goal: goal, Contributed: goalRupees(8000), MonthSetAside: goalRupees(8000),
		Today: time.Date(2026, 12, 20, 9, 0, 0, 0, ist),
	})
	if progress.MonthNeeded != goalRupees(22308) || progress.MonthSetAside != goalRupees(8000) || progress.Saved != goalRupees(18000) {
		t.Fatalf("mid-month set-aside moved the month: %+v", progress)
	}
}

func TestGoalProgressBehindOnlyAfterAFullMonth(t *testing.T) {
	ist := indiaLocation()
	goal := models.Goal{
		TargetAmount: goalRupees(120000), TargetDate: goalDate("2027-11-30"),
		Status: models.GoalStatusActive, CreatedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, ist),
	}
	// Created this month with nothing saved: not behind.
	progress := computeGoalProgress(goalProgressInput{Goal: goal, Today: time.Date(2026, 12, 28, 9, 0, 0, 0, ist)})
	if progress.State != goalStateOnTrack {
		t.Fatalf("a new goal is never behind, got %s", progress.State)
	}
	// February with nothing saved: two of twelve months gone, ₹20,000 short.
	progress = computeGoalProgress(goalProgressInput{Goal: goal, Today: time.Date(2027, 2, 5, 9, 0, 0, 0, ist)})
	if progress.State != goalStateBehind || progress.BehindBy != goalRupees(20000) {
		t.Fatalf("expected behind by 20,000, got %+v", progress)
	}
	// Catching up this month clears it.
	progress = computeGoalProgress(goalProgressInput{
		Goal: goal, Contributed: goalRupees(19000), MonthSetAside: goalRupees(19000),
		Today: time.Date(2027, 2, 5, 9, 0, 0, 0, ist),
	})
	if progress.State != goalStateOnTrack {
		t.Fatalf("within 10%% of the plan is on track, got %+v", progress)
	}
}

func TestGoalProgressMonthlyAmountGoalShowsFinishMonth(t *testing.T) {
	ist := indiaLocation()
	goal := models.Goal{
		TargetAmount: goalRupees(60000), MonthlyAmount: goalMoney(goalRupees(5000)),
		Status: models.GoalStatusActive, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, ist),
	}
	progress := computeGoalProgress(goalProgressInput{Goal: goal, Today: time.Date(2026, 12, 10, 0, 0, 0, 0, ist)})
	if progress.MonthsLeft != nil || progress.FinishMonth == nil || *progress.FinishMonth != "2027-11" {
		t.Fatalf("12 months at 5,000 from Dec 2026 ends Nov 2027, got %+v", progress)
	}
	if progress.MonthNeeded != goalRupees(5000) {
		t.Fatalf("month needed = %v", progress.MonthNeeded)
	}
	// The last month asks only for what is left.
	progress = computeGoalProgress(goalProgressInput{
		Goal: goal, Contributed: goalRupees(58000), ContributedBeforeMonth: goalRupees(58000),
		Today: time.Date(2027, 11, 3, 0, 0, 0, 0, ist),
	})
	if progress.MonthNeeded != goalRupees(2000) || progress.FinishMonth == nil || *progress.FinishMonth != "2027-11" {
		t.Fatalf("last month = %+v", progress)
	}
}

func TestGoalProgressDonePausedAndTakeOuts(t *testing.T) {
	ist := indiaLocation()
	today := time.Date(2027, 3, 10, 0, 0, 0, 0, ist)
	goal := models.Goal{
		TargetAmount: goalRupees(50000), TargetDate: goalDate("2027-06-30"),
		Status: models.GoalStatusActive, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, ist),
	}
	done := computeGoalProgress(goalProgressInput{Goal: goal, Contributed: goalRupees(52000), Today: today})
	if done.State != goalStateDone || done.Percent != 100 || done.MonthNeeded != 0 || done.Remaining != 0 {
		t.Fatalf("done = %+v", done)
	}
	paused := goal
	paused.Status = models.GoalStatusPaused
	progress := computeGoalProgress(goalProgressInput{Goal: paused, Today: today})
	if progress.State != goalStatePaused || progress.MonthNeeded != 0 {
		t.Fatalf("paused = %+v", progress)
	}
	// Taking out more than was put in never shows negative savings.
	progress = computeGoalProgress(goalProgressInput{Goal: goal, Contributed: goalRupees(-500), Today: today})
	if progress.Saved != 0 || progress.Percent != 0 {
		t.Fatalf("negative saved = %+v", progress)
	}
	// A date already passed asks for everything left this month.
	late := goal
	late.TargetDate = goalDate("2027-01-31")
	progress = computeGoalProgress(goalProgressInput{Goal: late, Contributed: goalRupees(10000), ContributedBeforeMonth: goalRupees(10000), Today: today})
	if progress.MonthsLeft == nil || *progress.MonthsLeft != 1 || progress.MonthNeeded != goalRupees(40000) || progress.State != goalStateBehind {
		t.Fatalf("overdue = %+v", progress)
	}
}

func TestCeilDivRupeesRoundsUpToWholeRupees(t *testing.T) {
	if got := ceilDivRupees(goalRupees(100), 3); got != goalRupees(34) {
		t.Fatalf("got %v", got)
	}
	if got := ceilDivRupees(0, 3); got != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestGoalProgressNeverAsksForMoreThanIsLeft(t *testing.T) {
	ist := indiaLocation()
	today := time.Date(2027, 1, 10, 0, 0, 0, 0, ist)
	goal := models.Goal{
		TargetAmount: goalRupees(30000), TargetDate: goalDate("2027-03-31"), MonthlyAmount: goalMoney(goalRupees(5000)),
		Status: models.GoalStatusActive, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, ist),
	}
	progress := computeGoalProgress(goalProgressInput{
		Goal: goal, Contributed: goalRupees(29000), ContributedBeforeMonth: goalRupees(29000), Today: today,
	})
	if progress.MonthNeeded != goalRupees(1000) {
		t.Fatalf("only 1,000 is left, asked for %v", progress.MonthNeeded)
	}
	// Reached by the 1st, then 4,000 taken out this month.
	progress = computeGoalProgress(goalProgressInput{
		Goal: goal, Contributed: goalRupees(26000), ContributedBeforeMonth: goalRupees(30000),
		MonthSetAside: goalRupees(-4000), Today: today,
	})
	if progress.State == goalStateDone || progress.MonthNeeded != goalRupees(4000) {
		t.Fatalf("after a take-out = %+v", progress)
	}
}
