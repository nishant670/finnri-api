package database

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var DB *gorm.DB

// connectMaxWait bounds the startup retry loop. Railway's private network
// (*.railway.internal) needs a few seconds after the container starts before
// DNS resolves, so the first attempts fail with "no such host".
const connectMaxWait = 90 * time.Second

// Connection pool limits (PERF-3). Without them database/sql opens as many
// connections as there are concurrent queries, with no ceiling, and keeps them
// forever. Postgres allows 100 connections by default (a few reserved for the
// superuser), and the API runs as ONE Railway replica — but during a deploy the
// old and new containers overlap for a moment, so two pools can be live at
// once. 25 per process keeps that overlap at 50, leaving half of Postgres for
// migrations, `railway ssh` psql sessions and anything else that connects.
// 25 is far above what the API needs today; when it is reached, requests wait
// for a free connection instead of failing.
//
// These are constants, not config, on purpose: change them here, with the
// arithmetic above, if the replica count or Postgres's max_connections changes.
const (
	// poolMaxOpenConns caps connections this process may hold at once.
	poolMaxOpenConns = 25
	// poolMaxIdleConns keeps enough warm connections for normal traffic and
	// the background tickers without parking the whole pool when quiet.
	poolMaxIdleConns = 10
	// poolConnMaxLifetime recycles every connection, so a Postgres restart,
	// failover or credential rotation is picked up within this window.
	poolConnMaxLifetime = 30 * time.Minute
	// poolConnMaxIdleTime closes connections idle this long, giving the
	// slots back to Postgres after a burst.
	poolConnMaxIdleTime = 5 * time.Minute
)

func Connect() {
	dsn := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dsn == "" {
		var missing []string
		for _, key := range []string{"DB_HOST", "DB_PORT", "DB_USER", "DB_NAME", "DB_SSLMODE"} {
			if strings.TrimSpace(os.Getenv(key)) == "" {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			log.Fatalf("missing PostgreSQL configuration: set DATABASE_URL or %s", strings.Join(missing, ", "))
		}

		dsn = buildPostgresDSN()
	}

	db, err := connectWithRetry(dsn)
	if err != nil {
		log.Fatalf("failed to connect to PostgreSQL after %s: %v", connectMaxWait, err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		log.Fatalf("failed to reach the PostgreSQL connection pool: %v", err)
	}
	configurePool(sqlDB)

	log.Println("connected to PostgreSQL successfully")
	DB = db
}

// connectWithRetry dials Postgres until it succeeds or connectMaxWait elapses,
// backing off between attempts. Misconfiguration still fails, just later; a
// slow-to-appear network now recovers on its own.
func connectWithRetry(dsn string) (*gorm.DB, error) {
	deadline := time.Now().Add(connectMaxWait)
	delay := time.Second

	for attempt := 1; ; attempt++ {
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: newQueryLogger(log.Default())})
		if err == nil {
			return db, nil
		}

		if time.Now().After(deadline) {
			return nil, err
		}

		log.Printf("PostgreSQL not reachable (attempt %d): %v; retrying in %s", attempt, err, delay)
		time.Sleep(delay)

		if delay < 8*time.Second {
			delay *= 2
		}
	}
}

// configurePool applies the pool limits above to an open database handle.
func configurePool(sqlDB *sql.DB) {
	sqlDB.SetMaxOpenConns(poolMaxOpenConns)
	sqlDB.SetMaxIdleConns(poolMaxIdleConns)
	sqlDB.SetConnMaxLifetime(poolConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(poolConnMaxIdleTime)
}

func buildPostgresDSN() string {
	host := os.Getenv("DB_HOST")
	port := os.Getenv("DB_PORT")
	user := os.Getenv("DB_USER")
	password := os.Getenv("DB_PASSWORD")
	dbname := os.Getenv("DB_NAME")
	sslmode := os.Getenv("DB_SSLMODE")

	return fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=%s",
		user, password, host, port, dbname, sslmode,
	)
}
