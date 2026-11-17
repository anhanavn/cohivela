package migrations

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// appliedQuery lists the versions goose counts as applied: for each version,
// its latest row says whether it is applied (goose writes a row per change).
// Version 0 is goose's own initial row.
const appliedQuery = `
SELECT version_id FROM (
  SELECT DISTINCT ON (version_id) version_id, is_applied
  FROM goose_db_version
  WHERE version_id > 0
  ORDER BY version_id, id DESC
) latest
WHERE is_applied
ORDER BY version_id`

// CheckCurrent returns nil when the database has applied exactly the embedded
// migrations. Otherwise it returns errs.Unavailable with rule schema_behind
// (a migration of this binary is pending, also when the version table is
// missing or unreadable) or schema_ahead (the database has a migration this
// binary does not know), and the versions in Detail; any other failure to
// read carries only the SQLSTATE. It needs
// only SELECT on goose_db_version, so the application role can run it
// (architecture/09-server-mode.md §9.2).
func CheckCurrent(ctx context.Context, pool *pgxpool.Pool) error {
	const op = "migrations.CheckCurrent"
	want, err := embeddedVersions()
	if err != nil {
		return errs.E(errs.Unavailable, op, nil, err)
	}
	have, err := appliedVersions(ctx, pool)
	if err != nil {
		return readError(op, err, want)
	}
	return compareVersions(op, have, want)
}

// readError classifies a failed read of the version table. A missing table
// (42P01: no migration ever ran) or no grant on it (42501: the database stops
// before 00013) means the schema is behind.
func readError(op string, err error, want []int64) error {
	detail := sqlStateDetail(err, nil)
	if c := detail["sqlstate"]; c == "42P01" || c == "42501" {
		detail["rule"], detail["have"], detail["want"] = "schema_behind", "0", last(want)
	}
	return errs.E(errs.Unavailable, op, detail, err)
}

// querier is what appliedVersions needs: a pool, or one connection in tests.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func appliedVersions(ctx context.Context, q querier) ([]int64, error) {
	rows, err := q.Query(ctx, appliedQuery)
	if err != nil {
		return nil, fmt.Errorf("read applied versions: %w", err)
	}
	have, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("read applied versions: %w", err)
	}
	return have, nil
}

// compareVersions is the pure part of CheckCurrent: have are the applied
// versions in order, want the embedded ones.
func compareVersions(op string, have, want []int64) error {
	if slices.Equal(have, want) {
		return nil
	}
	detail := map[string]string{"rule": "schema_behind", "want": last(want), "have": last(have)}
	for _, v := range have {
		if !slices.Contains(want, v) {
			detail["rule"] = "schema_ahead"
			break
		}
	}
	return errs.E(errs.Unavailable, op, detail, nil)
}

// embeddedVersions returns the versions of the embedded files in order.
func embeddedVersions() ([]int64, error) {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("list embedded migrations: %w", err)
	}
	out := make([]int64, 0, len(names))
	for _, name := range names {
		number, _, _ := strings.Cut(name, "_")
		v, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("migration %q has no version: %w", name, err)
		}
		out = append(out, v)
	}
	slices.Sort(out)
	return out, nil
}

// last renders the highest version, or "0" for none.
func last(vs []int64) string {
	if len(vs) == 0 {
		return "0"
	}
	return strconv.FormatInt(vs[len(vs)-1], 10)
}
