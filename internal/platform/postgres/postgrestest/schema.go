package postgrestest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/postgres"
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
	// The first argument is the workspace ID the statement runs in, for
	// row-level security (09 §9.5); RunViolations fails the test otherwise.
	Setup func(ctx context.Context, t testing.TB) (sql string, args []any)
	// Prelude runs first in the same transaction, e.g. SET CONSTRAINTS … IMMEDIATE
	// so a deferred key fails at the statement instead of at the rolled-back commit.
	Prelude string
}

// Allowed is one statement that must succeed: a boundary value a constraint accepts.
type Allowed struct {
	Name  string
	Setup func(ctx context.Context, t testing.TB) (sql string, args []any) // first argument: the workspace ID
}

// SQLSTATEs used by schema and role tests.
const (
	CodeUniqueViolation       = "23505"
	CodeForeignKeyViolation   = "23503"
	CodeCheckViolation        = "23514"
	CodeInsufficientPrivilege = "42501"
)

// WorkspaceOf returns the workspace ID a schema-test statement passes as its
// first argument, as a uuid.UUID or its string form.
func WorkspaceOf(t testing.TB, args []any) uuid.UUID {
	t.Helper()
	if len(args) > 0 {
		switch v := args[0].(type) {
		case uuid.UUID:
			return v
		case string:
			if id, err := uuid.Parse(v); err == nil {
				return id
			}
		}
	}
	t.Fatalf("statement arguments %v: the first must be the workspace ID", args)
	return uuid.Nil
}

// InRollbackTx runs fn in a transaction scoped to workspace ws that is always
// rolled back, so schema tests leave no rows behind in the shared test
// database (TEST-DB-06).
func InRollbackTx(t testing.TB, pool *pgxpool.Pool, ws uuid.UUID, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // the rollback is the point; its error changes nothing
	if err := postgres.SetWorkspace(ctx, tx, ws); err != nil {
		t.Fatalf("set workspace: %v", err)
	}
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
			InRollbackTx(t, pool, WorkspaceOf(t, args), func(ctx context.Context, tx pgx.Tx) {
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
			InRollbackTx(t, pool, WorkspaceOf(t, args), func(ctx context.Context, tx pgx.Tx) {
				tag, err := tx.Exec(ctx, sql, args...)
				if err != nil {
					t.Fatalf("exec = %v, want success", err)
				}
				// Row-level security can make an INSERT … SELECT find nothing; that is not success.
				if tag.RowsAffected() == 0 {
					t.Fatalf("exec affected no row, want at least one")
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

// Scoped runs single statements of a test inside workspace ws, each in its
// own transaction with the row-level security setting (09 §9.5). Tests use it
// for assertion SELECTs and the few writes the services do not offer.
type Scoped struct {
	pool *pgxpool.Pool
	ws   uuid.UUID
}

// In returns a Scoped for workspace ws, a uuid.UUID or its string form; it
// panics on anything else, which is a bug in the test.
func In(pool *pgxpool.Pool, ws any) Scoped {
	switch v := ws.(type) {
	case uuid.UUID:
		return Scoped{pool: pool, ws: v}
	case string:
		return Scoped{pool: pool, ws: uuid.MustParse(v)}
	}
	panic(fmt.Sprintf("postgrestest.In: workspace %v is not a UUID", ws))
}

// QueryRow returns a row whose Scan runs the query in a read-only transaction.
func (s Scoped) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return scopedRow{s: s, ctx: ctx, sql: sql, args: args}
}

type scopedRow struct {
	s    Scoped
	ctx  context.Context
	sql  string
	args []any
}

func (r scopedRow) Scan(dest ...any) error {
	return postgres.InReadTx(r.ctx, r.s.pool, r.s.ws, func(tx pgx.Tx) error {
		return tx.QueryRow(r.ctx, r.sql, r.args...).Scan(dest...)
	})
}

// Exec runs one statement in the workspace and commits it.
func (s Scoped) Exec(ctx context.Context, sql string, args ...any) error {
	return postgres.InTx(ctx, s.pool, s.ws, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
}

// Begin starts a transaction the test holds itself, already scoped to the workspace.
func (s Scoped) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := postgres.SetWorkspace(ctx, tx, s.ws); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}
