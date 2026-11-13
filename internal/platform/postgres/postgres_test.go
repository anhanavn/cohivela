package postgres_test

import (
	"context"
	"errors"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// canaryPassword is a unique marker. If it ever appears in an error, a secret has leaked.
const canaryPassword = "canary-pw-123"

func TestOpenRejectsMalformedURLWithoutLeakingIt(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{name: "not a URL", url: "not a url " + canaryPassword},
		{name: "empty host and bad port", url: "postgres://cohivela:" + canaryPassword + "@:bad"},
		{name: "non-numeric port", url: "postgres://u:" + canaryPassword + "@127.0.0.1:notaport/x"},
		{name: "unknown scheme", url: "mysql://u:" + canaryPassword + "@127.0.0.1:3306/x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			pool, err := postgres.Open(ctx, tt.url)
			if pool != nil {
				pool.Close()
				t.Fatal("postgres.Open returned a pool for a malformed URL")
			}
			if !errors.Is(err, postgres.ErrInvalidConfig) {
				t.Fatalf("error = %v, want postgres.ErrInvalidConfig", err)
			}
			assertNoCanary(t, err)
		})
	}
}

func TestOpenUnreachableHostIsNotAConfigError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := postgres.Open(ctx, "postgres://u:"+canaryPassword+"@"+postgrestest.ClosedAddr(t)+"/x?sslmode=disable")
	if err == nil {
		t.Fatal("postgres.Open succeeded against a closed port")
	}
	if errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("unreachable host reported as configuration error: %v", err)
	}
	assertNoCanary(t, err)
}

func TestOpenHonorsContextDeadline(t *testing.T) {
	// The silent endpoint accepts TCP but never answers, so only the context deadline
	// can end the call. This works the same on any network, including offline CI.
	const deadline = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	start := time.Now()
	_, err := postgres.Open(ctx, "postgres://u:"+canaryPassword+"@"+postgrestest.SilentAddr(t)+"/x?sslmode=disable")
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("postgres.Open took %v, want it to stop near the %v deadline", elapsed, deadline)
	}
	assertNoCanary(t, err)
}

func TestOpenClosesPoolWhenPingFails(t *testing.T) {
	// pgxpool starts background goroutines per pool. If postgres.Open leaked the pool on a
	// failed ping, the goroutine count would stay above the baseline.
	addr := postgrestest.ClosedAddr(t)
	baseline := runtime.NumGoroutine()

	for range 20 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if _, err := postgres.Open(ctx, "postgres://u:x@"+addr+"/x?sslmode=disable"); err == nil {
			cancel()
			t.Fatal("postgres.Open succeeded against a closed port")
		}
		cancel()
	}

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d after 20 failed Opens, baseline %d: pool leaked", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIntegrationOpenAndServerVersion(t *testing.T) {
	dbURL := postgrestest.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := postgres.Open(ctx, dbURL)
	if err != nil {
		t.Fatalf("postgres.Open: %v", err)
	}
	defer pool.Close()

	version, err := postgres.ServerVersion(ctx, pool)
	if err != nil {
		t.Fatalf("postgres.ServerVersion: %v", err)
	}
	if !strings.HasPrefix(version, "18") {
		t.Fatalf("server_version = %q, want PostgreSQL 18 (architecture/01-overview.md §1.8)", version)
	}
}

func TestIntegrationWrongPasswordDoesNotLeakIt(t *testing.T) {
	dbURL := postgrestest.URL(t)
	u, err := url.Parse(dbURL)
	if err != nil {
		// Never format err here: net/url echoes the input, password included.
		t.Fatalf("%s is not a valid URL", postgrestest.EnvTestDatabaseURL)
	}
	u.User = url.UserPassword(u.User.Username(), canaryPassword)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err = postgres.Open(ctx, u.String())
	if err == nil {
		t.Fatal("postgres.Open succeeded with a wrong password")
	}
	if errors.Is(err, postgres.ErrInvalidConfig) {
		t.Fatalf("wrong password reported as configuration error: %v", err)
	}
	assertNoCanary(t, err)
}

func assertNoCanary(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), canaryPassword) {
		t.Fatalf("error leaks the password: %v", err)
	}
}
