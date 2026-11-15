// Package app is the composition root: it opens connections from the
// configuration and calls the platform and domain packages, so adapters never
// touch the database directly (architecture/02-modules.md §2.1).
//
// New builds the domain services over one application-role pool; Doctor and
// the migrate functions are the operator commands.
package app

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/brief"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/migrations"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// Services are the domain services an adapter calls. Close releases their
// pool; call it once the command is done.
type Services struct {
	Tenancy   *tenancy.Service
	Tasks     *task.Service
	Decisions *decision.Service
	Validity  *validity.Service
	Briefs    *brief.Service
	pool      *pgxpool.Pool

	// The start-up and readiness checks of `serve`; tests replace them.
	checkRole   func(context.Context, *pgxpool.Pool) error
	checkSchema func(context.Context, *pgxpool.Pool) error
}

// Close releases the database pool.
func (s *Services) Close() { s.pool.Close() }

// New opens the application-role pool and builds every service with the
// system clock and UUIDv7 identifiers.
func New(ctx context.Context, cfg config.Config) (*Services, error) {
	const op = "app.New"
	if err := cfg.RequireDatabaseURL(); err != nil {
		return nil, err
	}
	pool, err := open(ctx, op, cfg.DatabaseURL, config.EnvDatabaseURL)
	if err != nil {
		return nil, err
	}
	return newWithPool(pool, clock.System{}, ids.UUIDv7{}), nil
}

// NewServer is New for `cohivela serve`: it also refuses a database role that
// would bypass row-level security and a schema that is not at this binary's
// latest migration (architecture/09-server-mode.md §9.2).
func NewServer(ctx context.Context, cfg config.Config) (*Services, error) {
	s, err := New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := s.checkServer(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// checkServer runs the role check, then the schema check.
func (s *Services) checkServer(ctx context.Context) error {
	if err := s.checkRole(ctx, s.pool); err != nil {
		return err
	}
	return s.checkSchema(ctx, s.pool)
}

// Ready reports whether the database answers and the schema is current; it
// backs GET /readyz.
func (s *Services) Ready(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return errs.E(errs.Unavailable, "app.Ready", nil, err)
	}
	return s.checkSchema(ctx, s.pool)
}

// newWithPool builds the services over an existing pool with the given clock
// and identifiers. Close closes pool.
func newWithPool(pool *pgxpool.Pool, clk clock.Clock, gen ids.Generator) *Services {
	return &Services{
		Tenancy:   tenancy.NewService(pool, clk, gen),
		Tasks:     task.NewService(pool, clk, gen),
		Decisions: decision.NewService(pool, clk, gen),
		Validity:  validity.NewService(pool, clk, gen),
		Briefs:    brief.NewService(pool, clk),
		pool:      pool,

		checkRole:   postgres.CheckAppRole,
		checkSchema: migrations.CheckCurrent,
	}
}

// Migration is one embedded migration and when it was applied (nil: pending).
type Migration = migrations.Migration

// Doctor connects with the application-role URL and returns the server version.
func Doctor(ctx context.Context, cfg config.Config) (string, error) {
	const op = "app.Doctor"
	if err := cfg.RequireDatabaseURL(); err != nil {
		return "", err
	}
	pool, err := open(ctx, op, cfg.DatabaseURL, config.EnvDatabaseURL)
	if err != nil {
		return "", err
	}
	defer pool.Close()

	version, err := postgres.ServerVersion(ctx, pool)
	if err != nil {
		return "", errs.E(errs.Unavailable, op, nil, err)
	}
	return version, nil
}

// MigrateUp applies pending migrations with the owner-role URL and returns the
// migrations it applied.
func MigrateUp(ctx context.Context, cfg config.Config) ([]Migration, error) {
	return withOwnerPool(ctx, cfg, "app.MigrateUp", migrations.Up)
}

// MigrateStatus lists every embedded migration with the owner-role URL.
func MigrateStatus(ctx context.Context, cfg config.Config) ([]Migration, error) {
	return withOwnerPool(ctx, cfg, "app.MigrateStatus", migrations.Status)
}

func withOwnerPool(ctx context.Context, cfg config.Config, op string,
	fn func(context.Context, *pgxpool.Pool) ([]Migration, error)) ([]Migration, error) {
	if err := cfg.RequireMigrateDatabaseURL(); err != nil {
		return nil, err
	}
	pool, err := open(ctx, op, cfg.MigrateDatabaseURL, config.EnvMigrateDatabaseURL)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	return fn(ctx, pool)
}

// open opens a pool and classifies the failure: a malformed URL is invalid
// configuration (exit 2), anything else means the database is unavailable.
// Detail names the variable, never its value.
func open(ctx context.Context, op, url, variable string) (*pgxpool.Pool, error) {
	pool, err := postgres.Open(ctx, url)
	if err != nil {
		if errors.Is(err, postgres.ErrInvalidConfig) {
			return nil, errs.E(errs.Invalid, op, map[string]string{"variable": variable, "rule": "malformed"}, err)
		}
		// The SQLSTATE (e.g. 28P01, wrong password) is safe to show; the message is not.
		var detail map[string]string
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
			detail = map[string]string{"sqlstate": pgErr.Code}
		}
		return nil, errs.E(errs.Unavailable, op, detail, err)
	}
	return pool, nil
}
