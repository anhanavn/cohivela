// Package idempotency makes a create safe to retry
// (architecture/07-cross-cutting.md §7.4). A request carries a caller-chosen
// key; the first request with a key performs its effect, and a retry with the
// same key and the same request returns the original result instead of
// performing it again.
package idempotency

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// keyFormat is 1 to 128 printable ASCII characters (§7.9); migration 00003
// mirrors it.
var keyFormat = regexp.MustCompile(`^[ -~]{1,128}$`)

// CheckKey returns errs.Invalid unless key has the idempotency key format. The
// key is never echoed in the error.
func CheckKey(op, key string) error {
	if !keyFormat.MatchString(key) {
		return errs.E(errs.Invalid, op, map[string]string{"field": "idempotency_key", "rule": "printable_ascii_1_128"}, nil)
	}
	return nil
}

// Scope identifies one claim. The same key from two principals, or for two
// operations, is two claims.
type Scope struct {
	WorkspaceID uuid.UUID
	PrincipalID uuid.UUID
	Operation   string // e.g. "task.create"
	Key         string
}

// Do runs effect once per scope, inside the caller's transaction tx (READ
// COMMITTED, so a concurrent claim is waited for and then seen):
//
//  1. It claims the scope with INSERT … ON CONFLICT DO NOTHING.
//  2. If the claim is new, it runs effect and stores the reference effect
//     returns; an error from effect is returned, and the caller's rollback
//     removes the claim with the effect.
//  3. If the scope was claimed before, it returns that claim's reference with
//     replayed = true when requestHash matches, and errs.IdempotencyConflict
//     otherwise.
//
// now comes from the caller's injected clock.
func Do(ctx context.Context, tx postgres.DBTX, s Scope, requestHash [32]byte, now time.Time,
	effect func() (resultRef string, err error)) (resultRef string, replayed bool, err error) {
	const op = "idempotency.Do"
	tag, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (workspace_id, principal_id, operation, key, request_hash, created_at)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT ON CONSTRAINT idempotency_keys_pkey DO NOTHING`,
		s.WorkspaceID, s.PrincipalID, s.Operation, s.Key, requestHash[:], now)
	if err != nil {
		return "", false, postgres.Classify(op, err)
	}
	if tag.RowsAffected() == 1 {
		ref, err := effect()
		if err != nil {
			return "", false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE idempotency_keys SET result_ref = $5
			WHERE workspace_id = $1 AND principal_id = $2 AND operation = $3 AND key = $4`,
			s.WorkspaceID, s.PrincipalID, s.Operation, s.Key, ref); err != nil {
			return "", false, postgres.Classify(op, err)
		}
		return ref, false, nil
	}

	var storedHash []byte
	var ref *string
	err = tx.QueryRow(ctx, `SELECT request_hash, result_ref FROM idempotency_keys
		WHERE workspace_id = $1 AND principal_id = $2 AND operation = $3 AND key = $4`,
		s.WorkspaceID, s.PrincipalID, s.Operation, s.Key).Scan(&storedHash, &ref)
	if err != nil {
		return "", false, postgres.Classify(op, err)
	}
	if !bytes.Equal(storedHash, requestHash[:]) {
		return "", false, errs.E(errs.IdempotencyConflict, op,
			map[string]string{"operation": s.Operation, "rule": "key_reused_with_different_request"}, nil)
	}
	if ref == nil {
		// A committed claim always has its reference (set in the same
		// transaction), so this is a bug, not a caller error.
		return "", false, errors.New("idempotency: committed claim without result_ref")
	}
	return *ref, true, nil
}

// DoID is Do for the common case of an effect that creates one row: the
// stored reference is the row's ID, and a replay returns that ID for the
// caller to read back.
func DoID(ctx context.Context, tx postgres.DBTX, s Scope, requestHash [32]byte, now time.Time,
	effect func() (uuid.UUID, error)) (id uuid.UUID, replayed bool, err error) {
	ref, replayed, err := Do(ctx, tx, s, requestHash, now, func() (string, error) {
		id, err := effect()
		return id.String(), err
	})
	if err != nil {
		return uuid.Nil, false, err
	}
	if id, err = uuid.Parse(ref); err != nil {
		// Unreachable unless the stored row was corrupted.
		return uuid.Nil, false, errs.E(errs.Unavailable, "idempotency.DoID",
			map[string]string{"operation": s.Operation, "rule": "corrupt_result"}, fmt.Errorf("parse stored result: %w", err))
	}
	return id, replayed, nil
}
