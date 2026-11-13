package postgrestest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Violation is one statement that must fail with a PostgreSQL error naming a
// constraint (TEST-NEG-05). Setup creates the rows the statement needs through
// the services, which commit, and returns the statement and its arguments. It
// runs before the statement's transaction opens, so a parallel test never
// holds a pooled connection while waiting for another one.
type Violation struct {
	Name       string // case name; what makes the statement invalid
	Constraint string // expected PgError.ConstraintName
	Code       string // expected SQLSTATE, e.g. "23514"
	Setup      func(ctx context.Context, t testing.TB) (sql string, args []any)
	// Prelude runs first in the same transaction, e.g. SET CONSTRAINTS … IMMEDIATE
	// so a deferred key fails at the statement instead of at the rolled-back commit.
	Prelude string
}

// Allowed is one statement that must succeed: a boundary value a constraint accepts.
type Allowed struct {
	Name  string
	Setup func(ctx context.Context, t testing.TB) (sql string, args []any)
}

// SQLSTATEs used by schema and role tests.
const (
	CodeUniqueViolation       = "23505"
	CodeForeignKeyViolation   = "23503"
	CodeCheckViolation        = "23514"
	CodeInsufficientPrivilege = "42501"
)

// InRollbackTx runs fn in a transaction that is always rolled back, so schema
// tests leave no rows behind in the shared test database (TEST-DB-06).
func InRollbackTx(t testing.TB, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // the rollback is the point; its error changes nothing
	fn(ctx, tx)
}

// RunViolations runs each case in its own rolled-back transaction and requires
// the expected SQLSTATE and constraint name.
func RunViolations(t *testing.T, pool *pgxpool.Pool, cases []Violation) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.Constraint+"/"+c.Name, func(t *testing.T) {
			t.Parallel()
			sql, args := c.Setup(context.Background(), t)
			InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
				if c.Prelude != "" {
					if _, err := tx.Exec(ctx, c.Prelude); err != nil {
						t.Fatalf("prelude: %v", err)
					}
				}
				_, err := tx.Exec(ctx, sql, args...)
				RequirePgError(t, err, c.Code, c.Constraint)
			})
		})
	}
}

// RunAllowed runs each case in its own rolled-back transaction and requires success.
func RunAllowed(t *testing.T, pool *pgxpool.Pool, cases []Allowed) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			sql, args := c.Setup(context.Background(), t)
			InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
				if _, err := tx.Exec(ctx, sql, args...); err != nil {
					t.Fatalf("exec = %v, want success", err)
				}
			})
		})
	}
}

// RequireConstraintsCovered fails unless the primary key, unique, foreign key
// and check constraints on tables are exactly the constraints that cases
// violate plus the exempt ones. exempt maps a constraint that no row can
// violate alone (a composite target containing the primary key) to the reason.
// It makes a constraint without a violating case fail the build (TEST-NEG-05)
// for the tables listed; a new table must be added to its module's list.
func RequireConstraintsCovered(t *testing.T, pool *pgxpool.Pool, tables []string, cases []Violation, exempt map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `
		SELECT conname FROM pg_constraint
		WHERE conrelid = ANY (SELECT oid FROM pg_class WHERE relname = ANY ($1) AND relnamespace = 'public'::regnamespace)
		  AND contype IN ('p', 'u', 'f', 'c')
`, tables)
	if err != nil {
		t.Fatalf("list constraints: %v", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("read constraints: %v", err)
	}
	slices.Sort(got) // byte order, like want; the database collation may differ
	want := make([]string, 0, len(cases)+len(exempt))
	for _, c := range cases {
		want = append(want, c.Constraint)
	}
	for name := range exempt {
		want = append(want, name)
	}
	slices.Sort(want)
	want = slices.Compact(want)
	if !slices.Equal(got, want) {
		t.Errorf("constraints on %v = %v, want exactly the tested set %v", tables, got, want)
	}
}

// RequireAppGrants fails unless the privileges of cohivela_app on each table
// are exactly the table-level and column-level privileges given. Column
// privileges are listed as "UPDATE(col)". It proves the grants follow
// architecture/04-data-model.md §4.8 (SQL-GRANT-01, SQL-GRANT-02).
func RequireAppGrants(t *testing.T, pool *pgxpool.Pool, want map[string][]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for table, privileges := range want {
		rows, err := pool.Query(ctx, `
			SELECT a.privilege_type
			FROM pg_class c, aclexplode(c.relacl) a
			WHERE c.relname = $1 AND c.relnamespace = 'public'::regnamespace
			  AND a.grantee = 'cohivela_app'::regrole
			UNION ALL
			SELECT a.privilege_type || '(' || att.attname || ')'
			FROM pg_class c
			JOIN pg_attribute att ON att.attrelid = c.oid AND att.attnum > 0 AND NOT att.attisdropped,
			     aclexplode(att.attacl) a
			WHERE c.relname = $1 AND c.relnamespace = 'public'::regnamespace
			  AND a.grantee = 'cohivela_app'::regrole`, table)
		if err != nil {
			t.Fatalf("list grants on %s: %v", table, err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("read grants on %s: %v", table, err)
		}
		slices.Sort(got)
		w := slices.Clone(privileges)
		slices.Sort(w)
		if !slices.Equal(got, w) {
			t.Errorf("cohivela_app privileges on %s = %v, want %v", table, got, w)
		}
	}
}
