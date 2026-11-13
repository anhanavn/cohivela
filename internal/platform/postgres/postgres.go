// Package postgres provides PostgreSQL connectivity for Cohivela.
//
// Connection URLs contain credentials. Nothing in this package formats a URL,
// or a parser error that may echo one, into an error message or log line.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrInvalidConfig reports that the connection settings are malformed. Callers treat it
// as a configuration error (exit code 2), distinct from a failure to reach the database.
var ErrInvalidConfig = errors.New("invalid database configuration")

// Open parses databaseURL, creates a connection pool whose sessions use the time zone
// UTC, and verifies connectivity with a ping bounded by ctx. The caller owns the returned pool and must Close it.
//
// A malformed URL yields an error wrapping ErrInvalidConfig. The underlying parser
// error is deliberately dropped because it can contain the original URL.
func Open(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot parse database URL", ErrInvalidConfig)
	}
	// Times are UTC everywhere (architecture/07-cross-cutting.md §7.6): the session
	// time zone makes goose's now() in goose_db_version record UTC, and the codec
	// returns scanned timestamptz values in UTC instead of time.Local, so no store
	// has to convert them.
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC}})
		return nil
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create connection pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close() // do not leak the pool when the initial check fails
		return nil, fmt.Errorf("connect: %w", err)
	}

	return pool, nil
}

// ServerVersion returns the server_version setting reported by the connected server,
// for example "18.6 (Debian 18.6-1.pgdg13+2)". The query is bounded by ctx.
func ServerVersion(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var version string
	if err := pool.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil {
		return "", fmt.Errorf("query server version: %w", err)
	}
	return version, nil
}
