// Package postgrestest provides helpers for tests that need a real PostgreSQL database
// or a deterministic network endpoint.
package postgrestest

import (
	"net"
	"os"
	"testing"
)

// Environment variables that control database tests (see Makefile target test-db).
const (
	EnvTestDatabaseURL = "COHIVELA_TEST_DATABASE_URL"
	EnvRequireDB       = "COHIVELA_REQUIRE_DB"
)

// URL returns the test database URL from COHIVELA_TEST_DATABASE_URL.
//
// Without it the calling test is skipped, so `go test ./...` works on any machine.
// When COHIVELA_REQUIRE_DB=1 the test fails instead: database tests must never
// silently skip in `make test-db` or CI.
func URL(t testing.TB) string {
	t.Helper()
	if dbURL := os.Getenv(EnvTestDatabaseURL); dbURL != "" {
		return dbURL
	}
	if os.Getenv(EnvRequireDB) == "1" {
		t.Fatalf("%s is not set but %s=1", EnvTestDatabaseURL, EnvRequireDB)
	}
	t.Skipf("%s not set; run `make test-db` to include database tests", EnvTestDatabaseURL)
	return ""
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
