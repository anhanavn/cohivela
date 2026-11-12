// Package app is the composition root: it opens connections from the
// configuration and calls the platform and domain packages, so adapters never
// touch the database directly (architecture/02-modules.md §2.1).
//
// Services and app.New arrive with the first domain service; today it holds
// the operator commands doctor and migrate.
package app

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/migrations"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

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
