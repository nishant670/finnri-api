package database

import (
	"database/sql"
	"testing"
	"time"
)

// configurePool must actually cap the pool. sql.Open does not dial, so this
// needs no Postgres: the pgx driver is registered by gorm's postgres driver.
func TestConfigurePoolCapsOpenConnections(t *testing.T) {
	sqlDB, err := sql.Open("pgx", "postgres://finnri:unused@127.0.0.1:1/finnri?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	if got := sqlDB.Stats().MaxOpenConnections; got != 0 {
		t.Fatalf("a fresh handle should be unlimited (0), got %d", got)
	}
	configurePool(sqlDB)
	if got := sqlDB.Stats().MaxOpenConnections; got != poolMaxOpenConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, poolMaxOpenConns)
	}
}

// The limits only make sense together: idle never above open, and two
// overlapping deploys must leave most of Postgres's default 100 connections.
func TestPoolLimitsFitPostgresDefaults(t *testing.T) {
	const postgresDefaultMaxConnections = 100
	if poolMaxIdleConns > poolMaxOpenConns {
		t.Fatalf("idle %d > open %d", poolMaxIdleConns, poolMaxOpenConns)
	}
	if overlap := 2 * poolMaxOpenConns; overlap > postgresDefaultMaxConnections/2 {
		t.Fatalf("old + new container during a deploy could hold %d of %d connections", overlap, postgresDefaultMaxConnections)
	}
	if poolConnMaxIdleTime <= 0 || poolConnMaxLifetime < poolConnMaxIdleTime || poolConnMaxLifetime > time.Hour {
		t.Fatalf("lifetime %s / idle time %s out of range", poolConnMaxLifetime, poolConnMaxIdleTime)
	}
}
