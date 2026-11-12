// Package migrations holds Cohivela's SQL migrations, embedded in the binary,
// and applies them with goose (architecture/04-data-model.md §4.11).
//
// Migrations run only through `cohivela migrate` with the owner role; the
// application never migrates on start. Goose takes a PostgreSQL session
// advisory lock, so two migrators running at once apply each file only once.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"path"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

//go:embed *.sql
var files embed.FS

// Migration describes one embedded migration file and whether it is applied.
type Migration struct {
	Version   int64
	Name      string     // file name, e.g. "00001_tenancy_create_workspaces_principals.sql"
	AppliedAt *time.Time // nil while the migration is pending
}

// Up applies every pending migration in version order and returns the ones it
// applied; an empty result means the schema was already current.
//
// Each migration runs in its own transaction. When one fails, the migrations
// before it stay applied, nothing of the failing one is applied, and the error
// is errs.Unavailable with the failing version and the SQLSTATE in Detail.
func Up(ctx context.Context, pool *pgxpool.Pool) ([]Migration, error) {
	const op = "migrations.Up"
	p, db, err := newProvider(pool)
	if err != nil {
		return nil, errs.E(errs.Unavailable, op, nil, err)
	}
	defer db.Close()

	results, err := p.Up(ctx)
	if err != nil {
		return nil, upError(op, err)
	}
	applied := make([]Migration, 0, len(results))
	for _, r := range results {
		applied = append(applied, Migration{Version: r.Source.Version, Name: path.Base(r.Source.Path)})
	}
	return applied, nil
}

// Status lists every embedded migration in version order with the time it was
// applied, or nil when it is pending.
func Status(ctx context.Context, pool *pgxpool.Pool) ([]Migration, error) {
	const op = "migrations.Status"
	p, db, err := newProvider(pool)
	if err != nil {
		return nil, errs.E(errs.Unavailable, op, nil, err)
	}
	defer db.Close()

	statuses, err := p.Status(ctx)
	if err != nil {
		return nil, errs.E(errs.Unavailable, op, sqlStateDetail(err, nil), err)
	}
	out := make([]Migration, 0, len(statuses))
	for _, s := range statuses {
		m := Migration{Version: s.Source.Version, Name: path.Base(s.Source.Path)}
		if s.State == goose.StateApplied {
			at := s.AppliedAt.UTC()
			m.AppliedAt = &at
		}
		out = append(out, m)
	}
	return out, nil
}

// A migrator waits for another one holding the advisory lock by probing once
// per second for at most one minute.
const (
	lockProbeSeconds = 1
	lockProbeLimit   = 60
)

// newProvider builds a goose provider over the embedded files. The returned
// *sql.DB borrows connections from pool and must be closed by the caller;
// closing it does not close pool.
func newProvider(pool *pgxpool.Pool) (*goose.Provider, *sql.DB, error) {
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(lockProbeSeconds, lockProbeLimit))
	if err != nil {
		return nil, nil, fmt.Errorf("create migration lock: %w", err)
	}
	db := stdlib.OpenDBFromPool(pool)
	p, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithSessionLocker(locker))
	if err != nil {
		_ = db.Close() // closing a pool-backed *sql.DB cannot fail in a way we could act on
		return nil, nil, fmt.Errorf("create migration provider: %w", err)
	}
	return p, db, nil
}

// upError classifies a failed Up. A goose.PartialError names the migration
// that failed. Only the version and SQLSTATE are reported: a PostgreSQL message
// can quote values (GO-ERR-06).
func upError(op string, err error) error {
	detail := map[string]string{}
	var partial *goose.PartialError
	if errors.As(err, &partial) && partial.Failed != nil && partial.Failed.Source != nil {
		detail["migration"] = strconv.FormatInt(partial.Failed.Source.Version, 10)
	}
	return errs.E(errs.Unavailable, op, sqlStateDetail(err, detail), err)
}

// sqlStateDetail adds the SQLSTATE of the first PostgreSQL error in err's chain
// to detail, allocating detail when needed. It returns nil when there is
// nothing to report.
func sqlStateDetail(err error, detail map[string]string) map[string]string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if detail == nil {
			detail = map[string]string{}
		}
		detail["sqlstate"] = pgErr.Code
	}
	if len(detail) == 0 {
		return nil
	}
	return detail
}
