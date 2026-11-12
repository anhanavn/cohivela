package postgres

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// DBTX is what store and read functions run their SQL on: the caller's
// transaction (pgx.Tx). A function that receives a DBTX never begins, commits
// or rolls back; the caller that opened the transaction owns it (GO-LAYOUT-10).
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// maxAttempts bounds the runs of fn: the first try and two retries
// (architecture/08-system-design.md §8.7).
const maxAttempts = 3

// retryBase is the first backoff; each retry doubles it and adds up to the
// same amount of jitter, so concurrent losers do not collide again.
const retryBase = 20 * time.Millisecond

var (
	readCommitted  = pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite}
	readSnapshot   = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	writeSnapshot  = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadWrite}
	retryableCodes = map[string]bool{"40001": true, "40P01": true} // serialization failure, deadlock
)

// InTx runs fn in a READ COMMITTED read-write transaction: every write.
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	return inTx(ctx, pool, readCommitted, "postgres.InTx", fn)
}

// InReadTx runs fn in a REPEATABLE READ, READ ONLY transaction, so a read that
// spans several queries or modules sees one snapshot (brief, show, list).
func InReadTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	return inTx(ctx, pool, readSnapshot, "postgres.InReadTx", fn)
}

// InSnapshotTx runs fn in a REPEATABLE READ read-write transaction (the
// revalidation scan, one record per transaction).
func InSnapshotTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	return inTx(ctx, pool, writeSnapshot, "postgres.InSnapshotTx", fn)
}

// inTx commits when fn returns nil and rolls back otherwise. When the error
// chain holds a serialization failure or deadlock, also inside an errs.Error,
// fn runs again from a fresh transaction, at most maxAttempts times in total;
// then errs.Unavailable is returned with the cause kept. fn must therefore be
// safe to re-run (SQL-TX-03, SQL-TX-04).
func inTx(ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions, op string, fn func(tx pgx.Tx) error) error {
	for attempt := 1; ; attempt++ {
		err := pgx.BeginTxFunc(ctx, pool, opts, fn)
		code, retry := retryable(err)
		if !retry {
			// Errors from fn keep their kind; a failed BEGIN or COMMIT (database
			// down, deadline while waiting for a connection) gets one here.
			return Classify(op, err)
		}
		if attempt == maxAttempts {
			return errs.E(errs.Unavailable, op, map[string]string{"sqlstate": code, "rule": "retries_exhausted"}, err)
		}
		backoff := retryBase << (attempt - 1)
		backoff += rand.N(backoff) // jitter; not security-relevant
		select {
		case <-ctx.Done():
			return errs.E(errs.Unavailable, op, map[string]string{"rule": "canceled"}, ctx.Err())
		case <-time.After(backoff):
		}
	}
}

func retryable(err error) (code string, ok bool) {
	if pgErr, isPg := errors.AsType[*pgconn.PgError](err); isPg && retryableCodes[pgErr.Code] {
		return pgErr.Code, true
	}
	return "", false
}

// Classify is the fallback mapping for database errors that a store did not
// map by constraint name (architecture/04-data-model.md §4.9): 23505 →
// conflict, 23503 and 23514 → invalid, connection failures and cancellation →
// unavailable. Errors that already carry a kind, and serialization failures
// and deadlocks (left for the transaction helpers to retry), are returned
// unchanged, as is any other PostgreSQL error, which is a bug.
//
// Detail holds only the SQLSTATE and the constraint name, never PostgreSQL
// message text, which can quote values (GO-ERR-06).
func Classify(op string, err error) error {
	if err == nil || errs.KindOf(err) != "" {
		return err
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		detail := map[string]string{"sqlstate": pgErr.Code}
		if pgErr.ConstraintName != "" {
			detail["constraint"] = pgErr.ConstraintName
		}
		switch pgErr.Code {
		case "23505":
			return errs.E(errs.Conflict, op, detail, err)
		case "23503", "23514":
			return errs.E(errs.Invalid, op, detail, err)
		default:
			return err
		}
	}
	return errs.E(errs.Unavailable, op, nil, err)
}
