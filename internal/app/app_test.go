package app

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

var errSchema = errors.New("schema behind")

func failingSchema(context.Context, *pgxpool.Pool) error { return errSchema }

// TestIntegrationServerChecks runs the real checks on the application role,
// then a failing schema check, which the shared test database cannot be made
// to fail for real.
func TestIntegrationServerChecks(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	s := newWithPool(postgrestest.Pool(t, postgrestest.URL(t)), clock.System{}, ids.UUIDv7{})
	if err := s.checkServer(ctx); err != nil {
		t.Fatalf("checkServer(application role, current schema) = %v, want nil", err)
	}
	if err := s.Ready(ctx); err != nil {
		t.Fatalf("Ready = %v, want nil", err)
	}
	s.checkSchema = failingSchema
	if err := s.checkServer(ctx); !errors.Is(err, errSchema) {
		t.Errorf("checkServer with a failing schema check = %v, want it", err)
	}
	if err := s.Ready(ctx); !errors.Is(err, errSchema) {
		t.Errorf("Ready with a failing schema check = %v, want it", err)
	}
}

func TestIntegrationServerChecksRefuseTheOwnerRoleFirst(t *testing.T) {
	t.Parallel()
	s := newWithPool(postgrestest.Pool(t, postgrestest.OwnerURL(t)), clock.System{}, ids.UUIDv7{})
	s.checkSchema = failingSchema
	if err := s.checkServer(postgrestest.Context(t)); errs.KindOf(err) != errs.Invalid {
		t.Errorf("checkServer(owner role) = %v, want the role refusal before the schema check", err)
	}
}

func TestIntegrationNewServerRefusesTheOwnerRole(t *testing.T) {
	t.Parallel()
	_, err := NewServer(postgrestest.Context(t), config.Config{DatabaseURL: postgrestest.OwnerURL(t)})
	if errs.KindOf(err) != errs.Invalid {
		t.Errorf("NewServer(owner role) = %v, want invalid", err)
	}
}

func TestReadyReportsAnUnreachableDatabase(t *testing.T) {
	t.Parallel()
	cfg, err := pgxpool.ParseConfig("postgres://u:p@" + postgrestest.ClosedAddr(t) + "/db?connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := newWithPool(pool, clock.System{}, ids.UUIDv7{})
	defer s.Close()
	s.checkSchema = func(context.Context, *pgxpool.Pool) error { t.Error("schema checked without a database"); return nil }
	if err := s.Ready(postgrestest.Context(t)); errs.KindOf(err) != errs.Unavailable {
		t.Errorf("Ready(unreachable) = %v, want unavailable", err)
	}
}
