package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

func TestIntegrationTxHelpersRetrySerializationFailuresAndDeadlocks(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	helpers := map[string]func(context.Context, func(pgx.Tx) error) error{
		"InTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InTx(ctx, pool, someWorkspace, fn)
		},
		"InReadTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InReadTx(ctx, pool, someWorkspace, fn)
		},
		"InUnscopedReadTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InUnscopedReadTx(ctx, pool, fn)
		},
		"InSnapshotTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InSnapshotTx(ctx, pool, someWorkspace, fn)
		},
	}
	serialization := &pgconn.PgError{Code: "40001"}
	tests := []struct {
		name         string
		failFirst    int   // attempts that fail before one succeeds
		err          error // returned by a failing attempt
		wantAttempts int
		wantKind     errs.Kind // "" with wantNil means success
		wantNil      bool
	}{
		{"success runs once", 0, nil, 1, "", true},
		{"one serialization failure is retried", 1, serialization, 2, "", true},
		{"a deadlock wrapped in errs.Error is retried", 1, errs.E(errs.Conflict, "store", nil, &pgconn.PgError{Code: "40P01"}), 2, "", true},
		{"three failures exhaust the retries", 3, serialization, 3, errs.Unavailable, false},
		{"other errors are not retried", 3, errs.E(errs.NotFound, "store", nil, nil), 1, errs.NotFound, false},
		{"other PostgreSQL errors are not retried but classified", 3, &pgconn.PgError{Code: "23505"}, 1, errs.Conflict, false},
	}
	for name, helper := range helpers {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				attempts := 0
				err := helper(ctx, func(tx pgx.Tx) error {
					attempts++
					if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
						return err
					}
					if attempts <= tt.failFirst {
						return tt.err
					}
					return nil
				})
				if attempts != tt.wantAttempts {
					t.Errorf("attempts = %d, want %d", attempts, tt.wantAttempts)
				}
				if tt.wantNil != (err == nil) {
					t.Fatalf("error = %v, want nil: %v", err, tt.wantNil)
				}
				if !tt.wantNil && errs.KindOf(err) != tt.wantKind {
					t.Errorf("kind = %q, want %q", errs.KindOf(err), tt.wantKind)
				}
				if tt.wantKind == errs.Unavailable {
					if _, ok := errors.AsType[*pgconn.PgError](err); !ok {
						t.Errorf("error %v lost its PostgreSQL cause", err)
					}
				}
			})
		}
	}
}

func TestTxHelpersReportAnUnreachableDatabaseAsUnavailable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, "postgres://u@"+postgrestest.ClosedAddr(t)+"/x?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	defer pool.Close()
	ran := false
	err = postgres.InTx(ctx, pool, someWorkspace, func(pgx.Tx) error { ran = true; return nil })
	if errs.KindOf(err) != errs.Unavailable || ran {
		t.Errorf("InTx on a closed port = (%v, ran %v), want unavailable without running fn", err, ran)
	}
}

func TestIntegrationInReadTxIsReadOnly(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := postgres.InReadTx(ctx, pool, someWorkspace, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "CREATE TEMPORARY TABLE read_only_probe (id int)")
		return err
	})
	postgrestest.RequirePgError(t, err, "25006", "") // read_only_sql_transaction
}

// TestIntegrationInReadTxSeesOneSnapshot commits a transaction on another
// connection between two reads of one InReadTx: the transaction snapshot must
// not move (REPEATABLE READ), which is what a brief relies on (05 §5.6). At
// READ COMMITTED each statement takes a new snapshot, and the commit moves it.
func TestIntegrationInReadTxSeesOneSnapshot(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	snapshot := func(tx pgx.Tx) (string, error) {
		var s string
		err := tx.QueryRow(ctx, `SELECT pg_current_snapshot()::text`).Scan(&s)
		return s, err
	}
	commitElsewhere := func() error {
		return postgres.InTx(ctx, pool, someWorkspace, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT pg_current_xact_id()`) // assigns an ID, so the commit is visible to snapshots
			return err
		})
	}
	for name, run := range map[string]func(func(pgx.Tx) error) error{
		"InReadTx": func(fn func(pgx.Tx) error) error { return postgres.InReadTx(ctx, pool, someWorkspace, fn) },
		"InTx":     func(fn func(pgx.Tx) error) error { return postgres.InTx(ctx, pool, someWorkspace, fn) }, // control: the probe can tell
	} {
		var before, after string
		err := run(func(tx pgx.Tx) error {
			var err error
			if before, err = snapshot(tx); err != nil {
				return err
			}
			if err := commitElsewhere(); err != nil {
				return err
			}
			after, err = snapshot(tx)
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if same := before == after; same != (name == "InReadTx") {
			t.Errorf("%s: snapshot %s then %s, want unchanged only for InReadTx", name, before, after)
		}
	}
}

// someWorkspace scopes transactions of tests that read no tenant table.
var someWorkspace = uuid.MustParse("01890000-0000-7000-8000-0000000000aa")

// TestTransactionHelpersRefuseTheNilWorkspace checks that no caller can run a
// scoped transaction without a workspace by accident (09 §9.5).
func TestTransactionHelpersRefuseTheNilWorkspace(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(ctx context.Context, fn func(pgx.Tx) error) error{
		"InTx": func(ctx context.Context, fn func(pgx.Tx) error) error { return postgres.InTx(ctx, nil, uuid.Nil, fn) },
		"InReadTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InReadTx(ctx, nil, uuid.Nil, fn)
		},
		"InSnapshotTx": func(ctx context.Context, fn func(pgx.Tx) error) error {
			return postgres.InSnapshotTx(ctx, nil, uuid.Nil, fn)
		},
	} {
		ran := false
		err := run(context.Background(), func(pgx.Tx) error { ran = true; return nil })
		if errs.KindOf(err) != errs.Invalid || ran {
			t.Errorf("%s with uuid.Nil = (%v, ran %v), want invalid without running fn", name, err, ran)
		}
	}
}

func TestClassifyMapsOnlyUnmappedErrors(t *testing.T) {
	t.Parallel()
	mapped := errs.E(errs.RevisionConflict, "store", nil, &pgconn.PgError{Code: "23505"})
	tests := []struct {
		name     string
		err      error
		wantKind errs.Kind
		same     bool // returned unchanged
	}{
		{"nil stays nil", nil, "", true},
		{"a mapped error keeps its kind", mapped, errs.RevisionConflict, true},
		{"unique violation is a conflict", &pgconn.PgError{Code: "23505", ConstraintName: "x_key", Message: "canary"}, errs.Conflict, false},
		{"foreign key violation is invalid", &pgconn.PgError{Code: "23503"}, errs.Invalid, false},
		{"check violation is invalid", &pgconn.PgError{Code: "23514"}, errs.Invalid, false},
		{"serialization failure is left for retry", &pgconn.PgError{Code: "40001"}, "", true},
		{"insufficient privilege, also a row-level security refusal, is forbidden", &pgconn.PgError{Code: "42501"}, errs.Forbidden, false},
		{"other PostgreSQL errors are a bug", &pgconn.PgError{Code: "42P01"}, "", true},
		{"too many connections is unavailable", &pgconn.PgError{Code: "53300"}, errs.Unavailable, false},
		{"administrator shutdown is unavailable", &pgconn.PgError{Code: "57P01"}, errs.Unavailable, false},
		{"connection failure is unavailable", &pgconn.PgError{Code: "08006"}, errs.Unavailable, false},
		{"an error without a code is left as it is", &pgconn.PgError{}, "", true},
		{"a one-character code is left as it is", &pgconn.PgError{Code: "5"}, "", true},
		{"anything else is unavailable", context.DeadlineExceeded, errs.Unavailable, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := postgres.Classify("op", tt.err)
			if errs.KindOf(got) != tt.wantKind {
				t.Errorf("kind = %q, want %q", errs.KindOf(got), tt.wantKind)
			}
			if tt.same && got != tt.err {
				t.Errorf("Classify = %v, want the error unchanged", got)
			}
			if got != nil && tt.err != nil && !errors.Is(got, tt.err) {
				t.Errorf("Classify dropped the cause")
			}
			if e, ok := errors.AsType[*errs.Error](got); ok && !tt.same {
				for _, v := range e.Detail {
					if v == "canary" {
						t.Errorf("detail %v carries PostgreSQL message text", e.Detail)
					}
				}
			}
		})
	}
}
