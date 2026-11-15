package migrations

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The policy expression of every tenant table (architecture/09-server-mode.md §9.5),
// as PostgreSQL prints it back.
const workspaceExpr = "(workspace_id = (NULLIF(current_setting('cohivela.workspace_id'::text, true), ''::text))::uuid)"

// TestIntegrationEveryTenantTableHasRowLevelSecurity reads the catalog: every
// table with a workspace_id column enables row-level security and has exactly
// one policy, for the application role, with the workspace expression in USING
// and WITH CHECK; workspaces has its read and insert policies. A new table
// without them fails here.
func TestIntegrationEveryTenantTableHasRowLevelSecurity(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT c.relname, c.relrowsecurity
		FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'workspace_id' AND NOT a.attisdropped
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' ORDER BY c.relname`)
	if err != nil {
		t.Fatalf("list tenant tables: %v", err)
	}
	type table struct {
		name string
		rls  bool
	}
	tables, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (table, error) {
		var tb table
		err := r.Scan(&tb.name, &tb.rls)
		return tb, err
	})
	if err != nil || len(tables) < 18 {
		t.Fatalf("tenant tables = %d (%v), want every table with workspace_id (18 today)", len(tables), err)
	}
	for _, tb := range tables {
		if !tb.rls {
			t.Errorf("%s: row-level security not enabled", tb.name)
		}
		// Every policy row, not the first: permissive policies are OR-ed, so a second one would widen access.
		prows, err := pool.Query(ctx, `SELECT policyname, permissive, cmd, roles::text[], coalesce(qual, ''), coalesce(with_check, '')
			FROM pg_policies WHERE schemaname = 'public' AND tablename = $1 ORDER BY policyname`, tb.name)
		if err != nil {
			t.Fatalf("%s: list policies: %v", tb.name, err)
		}
		type policy struct {
			name, permissive, cmd, using, check string
			roles                               []string
		}
		policies, err := pgx.CollectRows(prows, func(r pgx.CollectableRow) (policy, error) {
			var p policy
			err := r.Scan(&p.name, &p.permissive, &p.cmd, &p.roles, &p.using, &p.check)
			return p, err
		})
		if err != nil || len(policies) != 1 {
			t.Errorf("%s: policies = %+v (%v), want exactly one", tb.name, policies, err)
			continue
		}
		p := policies[0]
		if p.name != tb.name+"_workspace" || p.permissive != "PERMISSIVE" || p.cmd != "ALL" || !slices.Equal(p.roles, []string{"cohivela_app"}) ||
			p.using != workspaceExpr || p.check != workspaceExpr {
			t.Errorf("%s: policy %+v, want %s_workspace, permissive, ALL, for cohivela_app, on the workspace", tb.name, p, tb.name)
		}
	}

	var rls bool
	if err := pool.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE oid = 'public.workspaces'::regclass`).Scan(&rls); err != nil || !rls {
		t.Errorf("workspaces: row-level security = (%v, %v), want enabled", rls, err)
	}
	prows, err := pool.Query(ctx, `SELECT policyname || ' ' || cmd || ' ' || coalesce(qual, '-') || ' ' || coalesce(with_check, '-')
		FROM pg_policies WHERE schemaname = 'public' AND tablename = 'workspaces' ORDER BY policyname`)
	if err != nil {
		t.Fatalf("workspaces policies: %v", err)
	}
	got, err := pgx.CollectRows(prows, pgx.RowTo[string])
	want := []string{
		"workspaces_insert INSERT - (id = (NULLIF(current_setting('cohivela.workspace_id'::text, true), ''::text))::uuid)",
		"workspaces_read SELECT true -",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("workspaces policies = %q (%v), want %q", got, err, want)
	}
}
