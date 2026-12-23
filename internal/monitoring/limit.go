package monitoring

import (
	"strings"
	"sync"
	"time"

	"github.com/getsentry/sentry-go"
)

// The free Sentry plan takes 5,000 errors a month across the app, the API and
// the website. Several jobs here run every minute: with the database down for
// an hour they would send hundreds of copies of one fact. So the same failure
// is sent once in a while, and a day has a ceiling. Every failure is still in
// the server log; only what goes to Sentry is limited.
const (
	reportRepeatAfter = 30 * time.Minute
	reportDailyLimit  = 60
)

type reportLimiter struct {
	mu       sync.Mutex
	lastSent map[string]time.Time
	day      string
	sent     int
}

func newReportLimiter() *reportLimiter {
	return &reportLimiter{lastSent: map[string]time.Time{}}
}

func (l *reportLimiter) allow(event *sentry.Event, now time.Time) bool {
	key := reportKey(event)
	l.mu.Lock()
	defer l.mu.Unlock()
	if day := now.UTC().Format("2006-01-02"); day != l.day {
		l.day, l.sent = day, 0
	}
	if last, seen := l.lastSent[key]; seen && now.Sub(last) < reportRepeatAfter {
		return false
	}
	if l.sent >= reportDailyLimit {
		return false
	}
	// Old keys are of no more use; without this the map only grows.
	for old, at := range l.lastSent {
		if now.Sub(at) >= reportRepeatAfter {
			delete(l.lastSent, old)
		}
	}
	l.lastSent[key] = now
	l.sent++
	return true
}

// reportKey says when two reports are the same failure.
func reportKey(event *sentry.Event) string {
	if len(event.Fingerprint) > 0 {
		return strings.Join(event.Fingerprint, "|")
	}
	parts := []string{event.Message}
	for _, exception := range event.Exception {
		parts = append(parts, exception.Type, exception.Value)
	}
	return strings.Join(parts, "|")
}
