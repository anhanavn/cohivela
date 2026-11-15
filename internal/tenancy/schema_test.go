package tenancy_test

// Schema tests for the tenancy tables (architecture/04-data-model.md §4.3).
// Setup rows come from the service (TEST-DB-05); the statements under test are
// raw SQL because they test the constraints and grants beneath the service
// (TEST-DB-08, TEST-NEG-05, TEST-NEG-06), each in a rolled-back transaction as
// the application role.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// insertWorkspace creates a workspace through the service (TEST-DB-05) and
// returns its ID; the rows are committed, and each test makes its own.
func insertWorkspace(t testing.TB, env tenancytest.Env) string {
	t.Helper()
	ws, _ := env.Workspace(t)
	return ws.ID.String()
}

// insertPrincipal adds a principal of kind to the workspace through the
// service, acting as its first human, and returns its ID.
func insertPrincipal(t testing.TB, env tenancytest.Env, workspaceID string, kind tenancy.Kind) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// The workspace's first human acts; the list holds only it and principals added later.
	list, err := env.Tenancy.ListPrincipals(ctx, tenancy.Actor{WorkspaceID: uuid.MustParse(workspaceID)})
	if err != nil || len(list) == 0 || list[0].Kind != tenancy.KindHuman {
		t.Fatalf("find the first human: (%d principals, %v)", len(list), err)
	}
	p, err := env.Tenancy.AddPrincipal(ctx, tenancytest.ActorOf(list[0]),
		tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: env.IDs.New().String(), Kind: kind})
	if err != nil {
		t.Fatalf("add principal: %v", err)
	}
	return p.ID.String()
}

// workspaceStmt inserts a workspace with the given slug and name; its ID is
// the statement's workspace, as the insert policy requires (09 §9.5).
func workspaceStmt(env tenancytest.Env, slug, name string) func(context.Context, testing.TB) (string, []any) {
	return func(context.Context, testing.TB) (string, []any) {
		return `INSERT INTO workspaces (id, slug, name, created_at) VALUES ($1, $2, $3, now())`,
			[]any{env.IDs.New(), slug, name}
	}
}

// principalStmt inserts a principal with the given fields into a fresh workspace.
func principalStmt(env tenancytest.Env, kind, handle, displayName string) func(context.Context, testing.TB) (string, []any) {
	return func(ctx context.Context, t testing.TB) (string, []any) {
		ws := insertWorkspace(t, env)
		return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
			VALUES ($1, uuidv7(), $2, $3, $4, now())`, []any{ws, kind, handle, displayName}
	}
}

// tenancyViolations lists one or more violating statements per constraint.
func tenancyViolations(env tenancytest.Env) []pt.Violation {
	long := strings.Repeat("a", 65)
	return []pt.Violation{
		{Name: "duplicate id", Constraint: "workspaces_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				ws := insertWorkspace(t, env)
				return `INSERT INTO workspaces (id, slug, name, created_at) VALUES ($1, uuidv7()::text, 'Other', now())`, []any{ws}
			}},
		{Name: "duplicate slug", Constraint: "workspaces_slug", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				ws := insertWorkspace(t, env)
				return `INSERT INTO workspaces (id, slug, name, created_at)
					SELECT $1, slug, 'Other', now() FROM workspaces WHERE id = $2`, []any{env.IDs.New(), ws}
			}},
		{Name: "slug too short", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(env, "ab", "Name")},
		{Name: "slug too long", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(env, long, "Name")},
		{Name: "slug upper case", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(env, "Team-a", "Name")},
		{Name: "slug underscore", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(env, "team_a", "Name")},
		{Name: "empty name", Constraint: "workspaces_name_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(env, "team-a-empty", "")},
		{Name: "name over 200 characters", Constraint: "workspaces_name_check", Code: pt.CodeCheckViolation,
			Setup: workspaceStmt(env, "team-a-long", strings.Repeat("é", 201))},

		{Name: "duplicate id", Constraint: "principals_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				ws := insertWorkspace(t, env)
				p := insertPrincipal(t, env, ws, "human")
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					VALUES ($1, $2, 'human', uuidv7()::text, 'Other', now())`, []any{ws, p}
			}},
		{Name: "duplicate handle in a workspace", Constraint: "principals_handle", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				ws := insertWorkspace(t, env)
				p := insertPrincipal(t, env, ws, "human")
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					SELECT workspace_id, uuidv7(), 'agent', handle, 'Other', now() FROM principals WHERE workspace_id = $1 AND id = $2`, []any{ws, p}
			}},
		{Name: "unknown kind", Constraint: "principals_kind_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "robot", "r1", "Robot")},
		{Name: "empty handle", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", "", "Name")},
		{Name: "handle over 64 characters", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", long, "Name")},
		{Name: "handle upper case", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", "Lead", "Name")},
		{Name: "handle starts with a dash", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", "-lead", "Name")},
		{Name: "handle with a space", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", "tech lead", "Name")},
		{Name: "empty display name", Constraint: "principals_display_name_check", Code: pt.CodeCheckViolation, Setup: principalStmt(env, "human", "lead", "")},
		{Name: "display name over 200 characters", Constraint: "principals_display_name_check", Code: pt.CodeCheckViolation,
			Setup: principalStmt(env, "human", "lead", strings.Repeat("é", 201))},
		{Name: "unknown workspace", Constraint: "principals_workspace_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(context.Context, testing.TB) (string, []any) {
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					VALUES ($1, uuidv7(), 'human', 'lead', 'Name', now())`, []any{env.IDs.New()}
			}},
	}
}

func TestIntegrationTenancyConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunViolations(t, env.Pool, tenancyViolations(env))
}

func TestIntegrationTenancyConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunAllowed(t, env.Pool, []pt.Allowed{
		{Name: "slug of 3 characters", Setup: workspaceStmt(env, "a-1", "N")},
		{Name: "slug of 64 characters", Setup: workspaceStmt(env, strings.Repeat("b", 64), "N")},
		{Name: "name of 200 multibyte characters", Setup: workspaceStmt(env, "name-200", strings.Repeat("é", 200))},
		{Name: "handle of 1 character", Setup: principalStmt(env, "agent", "a", "Agent")},
		{Name: "handle of 64 characters with dot, dash and underscore", Setup: principalStmt(env, "service", "svc.import-1_"+strings.Repeat("x", 51), "Importer")},
		{Name: "display name of 200 multibyte characters", Setup: principalStmt(env, "human", "lead", strings.Repeat("é", 200))},
		{Name: "same handle in another workspace",
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				first := insertWorkspace(t, env)
				p := insertPrincipal(t, env, first, "human")
				var handle string
				if err := pt.In(env.Pool, uuid.MustParse(first)).QueryRow(ctx, `SELECT handle FROM principals WHERE workspace_id = $1 AND id = $2`, first, p).Scan(&handle); err != nil {
					t.Fatalf("read handle: %v", err)
				}
				other := insertWorkspace(t, env)
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					VALUES ($1, uuidv7(), 'human', $2, 'Other', now())`, []any{other, handle}
			}},
	})
}

// TestIntegrationTenancyConstraintsAreAllTested fails when a constraint on a
// tenancy table has no violating case above.
func TestIntegrationTenancyConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RequireConstraintsCovered(t, env.Pool, []string{"workspaces", "principals"}, tenancyViolations(env), map[string]string{
		"principals_workspace_id_id": "contains the primary key; target of composite foreign keys, proven by their tests",
		"principals_id_kind":         "contains the primary key; target of the humans-only keys, proven by tasks_owner_kind_fk",
	})
}

func TestIntegrationTenancyGrantsFollowTheMutableColumns(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RequireAppGrants(t, pool, map[string][]string{
		"workspaces": {"INSERT", "SELECT"},
		"principals": {"INSERT", "SELECT", "UPDATE(disabled_at)", "UPDATE(display_name)"},
	})
}

func TestIntegrationAppRoleCannotChangeTenancyHistory(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pool := env.Pool
	denied := []struct {
		name string
		sql  string // $1 is a workspace id, $2 a principal id in it
	}{
		{"create a table", `CREATE TABLE app_ddl_probe (id int)`},
		{"create a temporary table", `CREATE TEMPORARY TABLE app_temp_probe (id int)`},
		{"alter a table", `ALTER TABLE principals ADD COLUMN probe int`},
		{"change a principal's kind", `UPDATE principals SET kind = 'agent' WHERE workspace_id = $1 AND id = $2`},
		{"change a principal's handle", `UPDATE principals SET handle = 'renamed' WHERE workspace_id = $1 AND id = $2`},
		{"rename a workspace", `UPDATE workspaces SET name = 'Renamed' WHERE id = $1 AND $2::uuid IS NOT NULL`},
		{"delete a principal", `DELETE FROM principals WHERE workspace_id = $1 AND id = $2`},
		{"delete a workspace", `DELETE FROM workspaces WHERE id = $1 AND $2::uuid IS NOT NULL`},
		{"truncate principals", `TRUNCATE principals`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			ws := insertWorkspace(t, env)
			p := insertPrincipal(t, env, ws, "human")
			pt.InRollbackTx(t, pool, uuid.MustParse(ws), func(ctx context.Context, tx pgx.Tx) {
				args := []any{ws, p}
				if !strings.Contains(d.sql, "$1") {
					args = nil
				}
				_, err := tx.Exec(ctx, d.sql, args...)
				pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
			})
		})
	}

	t.Run("update the mutable principal columns", func(t *testing.T) {
		t.Parallel()
		ws := insertWorkspace(t, env)
		p := insertPrincipal(t, env, ws, "human")
		pt.InRollbackTx(t, pool, uuid.MustParse(ws), func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `UPDATE principals SET display_name = 'New name', disabled_at = now()
				WHERE workspace_id = $1 AND id = $2`, ws, p)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("update = (%v rows, %v), want (1, nil)", tag.RowsAffected(), err)
			}
		})
	})
}
