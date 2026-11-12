// Package postgrestest provides helpers for tests that need a real PostgreSQL database
// or a deterministic network endpoint.
package postgrestest

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Environment variables that control database tests (see Makefile target test-db).
const (
	EnvTestDatabaseURL        = "COHIVELA_TEST_DATABASE_URL"
	EnvTestMigrateDatabaseURL = "COHIVELA_TEST_MIGRATE_DATABASE_URL"
	EnvRequireDB              = "COHIVELA_REQUIRE_DB"
)

// URL returns the test database URL for the application role (cohivela_app)
// from COHIVELA_TEST_DATABASE_URL. Service and role tests connect with it.
//
// Without it the calling test is skipped, so `go test ./...` works on any machine.
// When COHIVELA_REQUIRE_DB=1 the test fails instead: database tests must never
// silently skip in `make test-db` or CI.
func URL(t testing.TB) string {
	t.Helper()
	return lookup(t, EnvTestDatabaseURL)
}

// OwnerURL returns the test database URL for the owner role (cohivela_owner)
// from COHIVELA_TEST_MIGRATE_DATABASE_URL. Only migration tests use it; it
// skips or fails exactly like URL.
func OwnerURL(t testing.TB) string {
	t.Helper()
	return lookup(t, EnvTestMigrateDatabaseURL)
}

func lookup(t testing.TB, name string) string {
	t.Helper()
	if dbURL := os.Getenv(name); dbURL != "" {
		return dbURL
	}
	if os.Getenv(EnvRequireDB) == "1" {
		t.Fatalf("%s is not set but %s=1", name, EnvRequireDB)
	}
	t.Skipf("%s not set; run `make test-db` to include database tests", name)
	return ""
}

// Pool opens a connection pool to dbURL, closed when the test ends. The URL is
// never printed: a failure reports the error kind only.
func Pool(t testing.TB, dbURL string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("open test pool: invalid configuration")
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %T", err)
	}
	return pool
}

// RequirePgError fails the test unless err carries a PostgreSQL error with the
// given SQLSTATE and, when constraint is not "", that constraint name.
func RequirePgError(t testing.TB, err error, code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("error = %v, want PostgreSQL error %s (%s)", err, code, constraint)
	}
	if pgErr.Code != code || (constraint != "" && pgErr.ConstraintName != constraint) {
		t.Fatalf("PostgreSQL error = %s on %q, want %s on %q", pgErr.Code, pgErr.ConstraintName, code, constraint)
	}
}

// ClosedAddr returns a loopback "host:port" on which nothing is listening, so a dial
// fails fast with "connection refused" without assuming any fixed port is free.
func ClosedAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the loopback port: %v", err)
	}
	return addr
}

// SilentAddr returns a loopback "host:port" that accepts TCP connections but never
// speaks the PostgreSQL protocol. A client talking to it waits until its context
// deadline expires, which makes deadline tests deterministic and network-independent.
func SilentAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}
