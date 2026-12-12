package http

import "time"

// indiaDay is today's calendar date in India as a date value: UTC midnight,
// the form parseAPIDate gives every stored date, so the two compare correctly
// whatever zone `now` is in. indiaToday (emi_payer.go) is the same day as an
// API date string.
//
// API-12: the server runs in UTC, so between 00:00 and 05:30 IST
// truncateDate(time.Now()) was still yesterday. Autopay entries and reminders
// waited until 05:30, and a payment marked paid at 01:00 on the 1st was dated
// in the month before. Every job and every "today" default goes through these
// two instead.
//
// truncateDate itself is left alone: it keeps its input's zone, which the
// money check relies on (it compares in the person's own zone).
func indiaDay(now time.Time) time.Time {
	local := now.In(indiaLocation())
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}
