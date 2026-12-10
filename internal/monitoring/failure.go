package monitoring

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
)

var sqlStatePattern = regexp.MustCompile(`^[A-Z0-9]{5}$`)

// ErrorKind describes the cause without sending SQL values, provider responses
// or other user data embedded in an error message to logs or Sentry.
func ErrorKind(err error) string {
	if err == nil {
		return "unspecified"
	}
	var sqlError interface{ SQLState() string }
	if errors.As(err, &sqlError) && sqlStatePattern.MatchString(sqlError.SQLState()) {
		return "SQLSTATE " + sqlError.SQLState()
	}
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	return fmt.Sprintf("%T", err)
}

// ReportFailure takes a fixed operation name and safe diagnostic fields only.
func ReportFailure(operation string, err error, fields ...slog.Attr) {
	kind := ErrorKind(err)
	fields = append(fields, slog.String("operation", operation), slog.String("error_kind", kind))
	slog.LogAttrs(nil, slog.LevelError, "operation failed", fields...)
	if Configured() {
		captureFailure(operation, kind, fields)
	}
}
