package database

import (
	"database/sql"
	"database/sql/driver"
	"errors"

	"gorm.io/gorm"
)

// A single Finnri migration can run in a database at a time. The advisory
// lock and lock timeout both belong to the session, so pin the same database
// connection until the last schema statement has finished.
const migrationLockKey int64 = 0x46696E6E72694442

func withMigrationLock(db *gorm.DB, run func(*gorm.DB) error) error {
	return db.Connection(func(pinned *gorm.DB) (err error) {
		conn := pinned.Session(&gorm.Session{NewDB: true})
		var acquired bool
		if err := conn.Raw("SELECT pg_try_advisory_lock(?)", migrationLockKey).Scan(&acquired).Error; err != nil {
			return err
		}
		if !acquired {
			return errors.New("another Finnri schema migration is running")
		}

		defer func() {
			settingsErr := conn.Exec("RESET lock_timeout").Error
			unlockErr := conn.Exec("SELECT pg_advisory_unlock(?)", migrationLockKey).Error
			err = errors.Join(err, settingsErr, unlockErr)
			if settingsErr != nil || unlockErr != nil {
				// Never return a potentially locked or modified session to
				// the pool, even when cleanup itself fails.
				_ = conn.Statement.ConnPool.(*sql.Conn).Raw(func(any) error { return driver.ErrBadConn })
			}
		}()

		if err := conn.Exec("SET lock_timeout = '5s'").Error; err != nil {
			return err
		}
		return run(conn)
	})
}
