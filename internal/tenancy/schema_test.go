package tenancy_test

// Schema tests for the tenancy tables (architecture/04-data-model.md §4.3).
// They use raw SQL because they test the constraints and grants beneath the
// service (TEST-DB-08, TEST-NEG-05, TEST-NEG-06); every statement runs in a
// rolled-back transaction as the application role.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// insertWorkspace inserts a workspace with a fresh UUIDv7 id and slug.
func insertWorkspace(ctx context.Context, t testing.TB, tx pgx.Tx) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO workspaces (id, slug, name, created_at)
		VALUES (uuidv7(), uuidv7()::text, 'Test workspace', now()) RETURNING id::text`).Scan(&id)
	if err != nil {
		t.Fatalf("insert workspace: %v", err)
	}
	return id
}

// insertPrincipal inserts a principal of the given kind with a fresh handle.
func insertPrincipal(ctx context.Context, t testing.TB, tx pgx.Tx, workspaceID, kind string) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
		VALUES ($1, uuidv7(), $2, uuidv7()::text, 'Test principal', now()) RETURNING id::text`,
		workspaceID, kind).Scan(&id)
	if err != nil {
		t.Fatalf("insert principal: %v", err)
	}
	return id
}

// workspaceStmt inserts a workspace with the given slug and name.
func workspaceStmt(slug, name string) func(context.Context, testing.TB, pgx.Tx) (string, []any) {
	return func(context.Context, testing.TB, pgx.Tx) (string, []any) {
		return `INSERT INTO workspaces (id, slug, name, created_at) VALUES (uuidv7(), $1, $2, now())`,
			[]any{slug, name}
	}
}

// principalStmt inserts a principal with the given fields into a fresh workspace.
func principalStmt(kind, handle, displayName string) func(context.Context, testing.TB, pgx.Tx) (string, []any) {
	return func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
		ws := insertWorkspace(ctx, t, tx)
		return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
			VALUES ($1, uuidv7(), $2, $3, $4, now())`, []any{ws, kind, handle, displayName}
	}
}

func TestIntegrationTenancyConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	long := strings.Repeat("a", 65)

	pt.RunViolations(t, pool, []pt.Violation{
		{Name: "duplicate id", Constraint: "workspaces_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				ws := insertWorkspace(ctx, t, tx)
				return `INSERT INTO workspaces (id, slug, name, created_at) VALUES ($1, uuidv7()::text, 'Other', now())`, []any{ws}
			}},
		{Name: "duplicate slug", Constraint: "workspaces_slug", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				ws := insertWorkspace(ctx, t, tx)
				return `INSERT INTO workspaces (id, slug, name, created_at)
					SELECT uuidv7(), slug, 'Other', now() FROM workspaces WHERE id = $1`, []any{ws}
			}},
		{Name: "slug too short", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt("ab", "Name")},
		{Name: "slug too long", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt(long, "Name")},
		{Name: "slug upper case", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt("Team-a", "Name")},
		{Name: "slug underscore", Constraint: "workspaces_slug_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt("team_a", "Name")},
		{Name: "empty name", Constraint: "workspaces_name_check", Code: pt.CodeCheckViolation, Setup: workspaceStmt("team-a-empty", "")},
		{Name: "name over 200 characters", Constraint: "workspaces_name_check", Code: pt.CodeCheckViolation,
			Setup: workspaceStmt("team-a-long", strings.Repeat("é", 201))},

		{Name: "duplicate id", Constraint: "principals_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				ws := insertWorkspace(ctx, t, tx)
				p := insertPrincipal(ctx, t, tx, ws, "human")
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					VALUES ($1, $2, 'human', uuidv7()::text, 'Other', now())`, []any{ws, p}
			}},
		{Name: "duplicate handle in a workspace", Constraint: "principals_handle", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				ws := insertWorkspace(ctx, t, tx)
				p := insertPrincipal(ctx, t, tx, ws, "human")
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					SELECT workspace_id, uuidv7(), 'agent', handle, 'Other', now() FROM principals WHERE id = $1`, []any{p}
			}},
		{Name: "unknown kind", Constraint: "principals_kind_check", Code: pt.CodeCheckViolation, Setup: principalStmt("robot", "r1", "Robot")},
		{Name: "empty handle", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", "", "Name")},
		{Name: "handle over 64 characters", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", long, "Name")},
		{Name: "handle upper case", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", "Lead", "Name")},
		{Name: "handle starts with a dash", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", "-lead", "Name")},
		{Name: "handle with a space", Constraint: "principals_handle_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", "tech lead", "Name")},
		{Name: "empty display name", Constraint: "principals_display_name_check", Code: pt.CodeCheckViolation, Setup: principalStmt("human", "lead", "")},
		{Name: "display name over 200 characters", Constraint: "principals_display_name_check", Code: pt.CodeCheckViolation,
			Setup: principalStmt("human", "lead", strings.Repeat("é", 201))},
		{Name: "unknown workspace", Constraint: "principals_workspace_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(context.Context, testing.TB, pgx.Tx) (string, []any) {
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					VALUES (uuidv7(), uuidv7(), 'human', 'lead', 'Name', now())`, nil
			}},
	})
}

func TestIntegrationTenancyConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RunAllowed(t, pool, []pt.Allowed{
		{Name: "slug of 3 characters", Setup: workspaceStmt("a-1", "N")},
		{Name: "slug of 64 characters", Setup: workspaceStmt(strings.Repeat("b", 64), "N")},
		{Name: "name of 200 multibyte characters", Setup: workspaceStmt("name-200", strings.Repeat("é", 200))},
		{Name: "handle of 1 character", Setup: principalStmt("agent", "a", "Agent")},
		{Name: "handle of 64 characters with dot, dash and underscore", Setup: principalStmt("service", "svc.import-1_"+strings.Repeat("x", 51), "Importer")},
		{Name: "display name of 200 multibyte characters", Setup: principalStmt("human", "lead", strings.Repeat("é", 200))},
		{Name: "same handle in another workspace",
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				p := insertPrincipal(ctx, t, tx, insertWorkspace(ctx, t, tx), "human")
				other := insertWorkspace(ctx, t, tx)
				return `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
					SELECT $2, uuidv7(), 'human', handle, 'Other', now() FROM principals WHERE id = $1`, []any{p, other}
			}},
	})
}

// TestIntegrationTenancyConstraintsAreAllTested fails when a constraint is added
// without a violating test above. principals_workspace_id_id and
// principals_id_kind contain the primary key, so no row can violate them
// alone; they exist as composite foreign key targets, and the foreign key
// tests of other modules prove them.
func TestIntegrationTenancyConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RequireConstraintsCovered(t, pool, []string{"workspaces", "principals"}, []string{
		"workspaces_pkey", "workspaces_slug", "workspaces_slug_check", "workspaces_name_check",
		"principals_pkey", "principals_workspace_id_id", "principals_handle", "principals_id_kind",
		"principals_kind_check", "principals_handle_check", "principals_display_name_check", "principals_workspace_fk",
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
	pool := pt.Pool(t, pt.URL(t))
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
			pt.InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
				ws := insertWorkspace(ctx, t, tx)
				p := insertPrincipal(ctx, t, tx, ws, "human")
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
		pt.InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
			ws := insertWorkspace(ctx, t, tx)
			p := insertPrincipal(ctx, t, tx, ws, "human")
			tag, err := tx.Exec(ctx, `UPDATE principals SET display_name = 'New name', disabled_at = now()
				WHERE workspace_id = $1 AND id = $2`, ws, p)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("update = (%v rows, %v), want (1, nil)", tag.RowsAffected(), err)
			}
		})
	})
}
