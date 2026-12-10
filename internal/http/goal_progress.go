package http

import (
	"time"

	"finnri/internal/models"
)

// Goal progress is plain arithmetic on what the user logged. No interest,
// returns or inflation are assumed anywhere: an SIP counts at what was paid
// in, never at market value.

const (
	goalStateOnTrack = "on_track"
	goalStateBehind  = "behind"
	goalStateDone    = "done"
	goalStatePaused  = "paused"

	// Behind means more than 10% short of the straight-line plan as it stood
	// at the end of last month. The current month is never held against the
	// user: they have until its last day.
	goalBehindTolerancePercent = 10
)

// GoalProgress is how a goal stands this month.
type GoalProgress struct {
	// Saved is the starting amount plus every set-aside and linked
	// investment instalment, less take-outs. Never below zero.
	Saved   models.Money `json:"saved"`
	Percent int          `json:"percent"`
	// Remaining is what is still to put aside to reach the target.
	Remaining models.Money `json:"remaining"`
	// Month is the calendar month (IST) these figures are for, YYYY-MM.
	Month string `json:"month"`
	// MonthNeeded is this month's amount. For a goal with a date it is
	// fixed on the 1st from what was saved by then, so it does not move as
	// the user sets money aside during the month. Zero once done or paused.
	MonthNeeded   models.Money `json:"month_needed"`
	MonthSetAside models.Money `json:"month_set_aside"`
	// MonthsLeft counts the months from this one to the target month, both
	// included. Absent for a goal with no date.
	MonthsLeft *int `json:"months_left,omitempty"`
	// FinishMonth is when a monthly-amount goal gets there at that pace,
	// YYYY-MM. Absent for a goal with a date, or once done.
	FinishMonth *string `json:"finish_month,omitempty"`
	// State is on_track, behind, done or paused.
	State string `json:"state"`
	// BehindBy is how far what is saved now falls short of the plan as it
	// stood at the end of last month; zero unless State is behind.
	BehindBy models.Money `json:"behind_by"`
}

// goalProgressInput is what the maths needs from the database.
type goalProgressInput struct {
	Goal models.Goal
	// Contributed is the net of linked entries ever (set-asides and linked
	// investments minus take-outs); ContributedBeforeMonth is the same up to
	// the end of the previous month; MonthSetAside is this month's net.
	Contributed            models.Money
	ContributedBeforeMonth models.Money
	MonthSetAside          models.Money
	// Today in IST.
	Today time.Time
}

func monthIndex(t time.Time) int {
	return t.Year()*12 + int(t.Month()) - 1
}

func monthFromIndex(index int) string {
	return time.Date(index/12, time.Month(index%12+1), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

// ceilDiv divides money into equal monthly parts, rounding each part up to
// the whole rupee so the parts never add up to less than the amount.
func ceilDivRupees(amount models.Money, parts int) models.Money {
	if amount <= 0 || parts <= 0 {
		return 0
	}
	perPart := (int64(amount) + int64(parts) - 1) / int64(parts)
	const rupee = 100
	return models.Money((perPart + rupee - 1) / rupee * rupee)
}

func computeGoalProgress(input goalProgressInput) GoalProgress {
	goal := input.Goal
	thisMonth := monthIndex(input.Today)
	progress := GoalProgress{Month: monthFromIndex(thisMonth), MonthSetAside: input.MonthSetAside, State: goalStateOnTrack}

	saved := goal.StartingAmount + input.Contributed
	if saved < 0 {
		saved = 0
	}
	savedByMonthStart := goal.StartingAmount + input.ContributedBeforeMonth
	if savedByMonthStart < 0 {
		savedByMonthStart = 0
	}
	progress.Saved = saved
	if goal.TargetAmount > 0 {
		percent := int(int64(saved) * 100 / int64(goal.TargetAmount))
		if percent > 100 {
			percent = 100
		}
		progress.Percent = percent
	}
	if remaining := goal.TargetAmount - saved; remaining > 0 {
		progress.Remaining = remaining
	}

	var targetMonth *int
	if goal.TargetDate != nil {
		if parsed, err := time.Parse("2006-01-02", *goal.TargetDate); err == nil {
			index := monthIndex(parsed)
			targetMonth = &index
			monthsLeft := index - thisMonth + 1
			if monthsLeft < 1 {
				monthsLeft = 1
			}
			progress.MonthsLeft = &monthsLeft
		}
	}

	if saved >= goal.TargetAmount || goal.Status == models.GoalStatusAchieved {
		progress.State = goalStateDone
		return progress
	}

	// This month's amount, fixed from what was saved by the 1st.
	remainingAtMonthStart := goal.TargetAmount - savedByMonthStart
	switch {
	case targetMonth != nil:
		progress.MonthNeeded = ceilDivRupees(remainingAtMonthStart, *progress.MonthsLeft)
		if goal.MonthlyAmount != nil && *goal.MonthlyAmount > progress.MonthNeeded {
			// The user chose to put aside more than the date needs, but never
			// more than is left.
			progress.MonthNeeded = *goal.MonthlyAmount
			if left := ceilDivRupees(remainingAtMonthStart, 1); progress.MonthNeeded > left {
				progress.MonthNeeded = left
			}
		}
	case goal.MonthlyAmount != nil:
		progress.MonthNeeded = *goal.MonthlyAmount
		if progress.MonthNeeded > remainingAtMonthStart {
			progress.MonthNeeded = ceilDivRupees(remainingAtMonthStart, 1)
		}
		// At this pace, counting this month whether or not it is done yet.
		left := progress.Remaining + input.MonthSetAside
		months := int((int64(left) + int64(*goal.MonthlyAmount) - 1) / int64(*goal.MonthlyAmount))
		if months < 1 {
			months = 1
		}
		finish := monthFromIndex(thisMonth + months - 1)
		progress.FinishMonth = &finish
	}

	// Reached by the 1st, then taken out of this month: ask for what is
	// missing rather than nothing.
	if progress.MonthNeeded == 0 && progress.Remaining > 0 {
		progress.MonthNeeded = ceilDivRupees(progress.Remaining, 1)
	}

	if goal.Status == models.GoalStatusPaused {
		progress.State = goalStatePaused
		progress.MonthNeeded = 0
		return progress
	}

	// Behind: measured against the straight-line plan at the end of last
	// month, so a goal is never behind in the month it was created and this
	// month's amount is never counted against the user before it ends.
	created := monthIndex(goal.CreatedAt.In(indiaLocation()))
	fullMonths := thisMonth - created
	if fullMonths <= 0 {
		return progress
	}
	var expected models.Money
	switch {
	case targetMonth != nil:
		total := *targetMonth - created + 1
		if total < 1 {
			total = 1
		}
		if fullMonths > total {
			fullMonths = total
		}
		gap := goal.TargetAmount - goal.StartingAmount
		expected = goal.StartingAmount + models.Money(int64(gap)*int64(fullMonths)/int64(total))
	case goal.MonthlyAmount != nil:
		expected = goal.StartingAmount + models.Money(int64(*goal.MonthlyAmount)*int64(fullMonths))
	}
	if expected > goal.TargetAmount {
		expected = goal.TargetAmount
	}
	// Against what is saved now, so catching up this month clears it.
	if int64(saved)*100 < int64(expected)*(100-goalBehindTolerancePercent) {
		progress.State = goalStateBehind
		progress.BehindBy = expected - saved
	}
	return progress
}
