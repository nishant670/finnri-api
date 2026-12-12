package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm/logger"

	"finnri/internal/monitoring"
)

func newQueryLogger(writer logger.Writer) logger.Interface {
	return queryLogger{logger.New(writer, logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		IgnoreRecordNotFoundError: true,
		ParameterizedQueries:      true,
	})}
}

type queryLogger struct {
	logger.Interface
}

func (l queryLogger) LogMode(level logger.LogLevel) logger.Interface {
	return queryLogger{l.Interface.LogMode(level)}
}

// GORM detects this method when building a trace and skips interpolating the
// driver arguments. Keep the filter when wrapping or cloning the logger.
func (queryLogger) ParamsFilter(_ context.Context, query string, _ ...interface{}) (string, []interface{}) {
	return query, nil
}

func (l queryLogger) Trace(ctx context.Context, begin time.Time, query func() (string, int64), err error) {
	if err != nil && !errors.Is(err, logger.ErrRecordNotFound) {
		// PostgreSQL error details can include the rejected value even when
		// the statement itself only contains placeholders.
		err = fmt.Errorf("database query failed (%s)", monitoring.ErrorKind(err))
	}
	l.Interface.Trace(ctx, begin, func() (string, int64) {
		// GORM's Scan path can hand us SQL already interpolated by its
		// internal recorder. Never forward the statement text.
		_, rows := query()
		return "", rows
	}, err)
}
