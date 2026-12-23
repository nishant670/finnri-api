package monitoring

import (
	"fmt"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

func failure(name string) *sentry.Event {
	event := sentry.NewEvent()
	event.Fingerprint = []string{name, "SQLSTATE 08006"}
	return event
}

func TestSameFailureIsSentOnceInAWhile(t *testing.T) {
	limiter := newReportLimiter()
	start := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	sent := 0
	// A job failing every minute for an hour.
	for minute := range 60 {
		if limiter.allow(failure("subscription_automation"), start.Add(time.Duration(minute)*time.Minute)) {
			sent++
		}
	}
	if sent != 2 {
		t.Fatalf("one failure repeated for an hour sent %d reports, want 2", sent)
	}
	if !limiter.allow(failure("something_else"), start.Add(time.Hour)) {
		t.Fatal("a different failure was held back")
	}
}

func TestADayHasACeiling(t *testing.T) {
	limiter := newReportLimiter()
	start := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	sent := 0
	for i := range 500 {
		if limiter.allow(failure(fmt.Sprint(i)), start) {
			sent++
		}
	}
	if sent != reportDailyLimit {
		t.Fatalf("sent %d in a day, want %d", sent, reportDailyLimit)
	}
	if !limiter.allow(failure("tomorrow"), start.Add(24*time.Hour)) {
		t.Fatal("the next day starts empty")
	}
}

func TestReportsWithoutAFingerprintAreToldApart(t *testing.T) {
	limiter := newReportLimiter()
	now := time.Now()
	panicOf := func(value string) *sentry.Event {
		event := sentry.NewEvent()
		event.Exception = []sentry.Exception{{Type: "runtime.Error", Value: value}}
		return event
	}
	if !limiter.allow(panicOf("nil map"), now) || !limiter.allow(panicOf("index out of range"), now) {
		t.Fatal("two different panics counted as one")
	}
	if limiter.allow(panicOf("nil map"), now) {
		t.Fatal("the same panic was sent twice in a row")
	}
}
