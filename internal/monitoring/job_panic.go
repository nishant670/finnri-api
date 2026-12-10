package monitoring

import (
	"fmt"
	"github.com/getsentry/sentry-go"
	"log/slog"
)

// ReportJobPanic records a recovered panic without logging the panic value.
func ReportJobPanic(job string, recovered any) {
	panicType := fmt.Sprintf("%T", recovered)
	slog.Error("background job panicked", slog.String("job", job), slog.String("panic_type", panicType))
	if !Configured() {
		return
	}
	event := sentry.NewEvent()
	event.Level = sentry.LevelError
	event.Exception = []sentry.Exception{{
		Type:       "BackgroundJobPanic",
		Value:      job,
		Stacktrace: sentry.NewStacktrace(),
	}}
	event.Extra["panic_type"] = panicType
	sentry.CaptureEvent(event)
}
