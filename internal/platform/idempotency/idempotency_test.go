package idempotency_test

// The idempotency behavior (one effect, replay, conflict, scope) is tested
// through each operation's service (TEST-CONC-03). This file tests the key
// format and the idempotency_keys table beneath them (TEST-NEG-05, TEST-NEG-06).
// Workspaces and principals come from tenancy's test helper (TEST-DB-05).

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

func TestCheckKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		key   string
		valid bool
	}{
		{"one character", "a", true},
		{"128 printable characters with a space", strings.Repeat("k", 127) + " ", true},
		{"empty", "", false},
		{"129 characters", strings.Repeat("k", 129), false},
		{"tab", "a\tb", false},
		{"non-ASCII", "khóa", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := idempotency.CheckKey("op", tt.key)
			if tt.valid != (err == nil) {
				t.Fatalf("CheckKey = %v, want valid %v", err, tt.valid)
			}
			if err != nil && (errs.KindOf(err) != errs.Invalid || strings.Contains(err.Error(), tt.key) && tt.key != "") {
				t.Errorf("error = %v, want invalid without the key", err)
			}
		})
	}
}

// claimStmt inserts a claim for a fresh principal with one value replaced.
func claimStmt(env tenancytest.Env, column string, value any) func(context.Context, testing.TB) (string, []any) {
	return func(_ context.Context, t testing.TB) (string, []any) {
		_, human := env.Workspace(t)
		row := map[string]any{"operation": "task.create", "key": "k-1", "request_hash": make([]byte, 32), "result_ref": "ref"}
		row[column] = value
		return `INSERT INTO idempotency_keys (workspace_id, principal_id, operation, key, request_hash, result_ref, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, now())`,
			[]any{human.WorkspaceID, human.PrincipalID, row["operation"], row["key"], row["request_hash"], row["result_ref"]}
	}
}

func idempotencyViolations(env tenancytest.Env) []pt.Violation {
	return []pt.Violation{
		{Name: "same scope twice", Constraint: "idempotency_keys_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(_ context.Context, t testing.TB) (string, []any) {
				_, human := env.Workspace(t)
				return `INSERT INTO idempotency_keys (workspace_id, principal_id, operation, key, request_hash, created_at)
					VALUES ($1, $2, 'task.create', 'k', $3, now()), ($1, $2, 'task.create', 'k', $3, now())`,
					[]any{human.WorkspaceID, human.PrincipalID, make([]byte, 32)}
			}},
		{Name: "upper-case operation", Constraint: "idempotency_keys_operation_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "operation", "Task.create")},
		{Name: "empty key", Constraint: "idempotency_keys_key_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "key", "")},
		{Name: "key over 128 characters", Constraint: "idempotency_keys_key_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "key", strings.Repeat("k", 129))},
		{Name: "non-ASCII key", Constraint: "idempotency_keys_key_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "key", "khóa")},
		{Name: "31-byte hash", Constraint: "idempotency_keys_request_hash_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "request_hash", make([]byte, 31))},
		{Name: "empty result", Constraint: "idempotency_keys_result_ref_check", Code: pt.CodeCheckViolation, Setup: claimStmt(env, "result_ref", "")},
		{Name: "principal in another workspace", Constraint: "idempotency_keys_principal_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(_ context.Context, t testing.TB) (string, []any) {
				_, human := env.Workspace(t)
				_, other := env.Workspace(t)
				return `INSERT INTO idempotency_keys (workspace_id, principal_id, operation, key, request_hash, created_at)
					VALUES ($1, $2, 'task.create', 'k', $3, now())`, []any{human.WorkspaceID, other.PrincipalID, make([]byte, 32)}
			}},
	}
}

func TestIntegrationIdempotencyKeyConstraints(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunViolations(t, env.Pool, idempotencyViolations(env))
	pt.RunAllowed(t, env.Pool, []pt.Allowed{
		{Name: "key of 128 printable characters", Setup: claimStmt(env, "key", strings.Repeat("~", 127)+" ")},
		{Name: "claim without a result yet", Setup: claimStmt(env, "result_ref", nil)},
	})
	pt.RequireConstraintsCovered(t, env.Pool, []string{"idempotency_keys"}, idempotencyViolations(env), nil)
}

func TestIntegrationIdempotencyKeyGrants(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RequireAppGrants(t, env.Pool, map[string][]string{"idempotency_keys": {"INSERT", "SELECT", "UPDATE(result_ref)"}})

	_, human := env.Workspace(t)
	for _, sql := range []string{
		`UPDATE idempotency_keys SET request_hash = request_hash WHERE workspace_id = $1 AND principal_id = $2`,
		`UPDATE idempotency_keys SET key = 'other' WHERE workspace_id = $1 AND principal_id = $2`,
		`DELETE FROM idempotency_keys WHERE workspace_id = $1 AND principal_id = $2`,
	} {
		pt.InRollbackTx(t, env.Pool, human.WorkspaceID, func(ctx context.Context, tx pgx.Tx) {
			_, err := tx.Exec(ctx, sql, human.WorkspaceID, human.PrincipalID)
			pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
		})
	}
}
