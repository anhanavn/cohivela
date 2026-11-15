package tenancy

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Constraint names from migration 00001 that a write can reach once the
// service has validated its input (SQL-ERR-01, SQL-ERR-04). The check
// constraints mirror service validation and fall through to the fallback.
const (
	conWorkspacesSlug  = "workspaces_slug"
	conPrincipalHandle = "principals_handle"
)

// mapWriteError maps a violation by constraint name, then falls back to
// postgres.Classify.
func mapWriteError(op string, err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case conWorkspacesSlug:
			return errs.E(errs.Conflict, op, map[string]string{"field": "slug", "rule": "taken"}, err)
		case conPrincipalHandle:
			return errs.E(errs.Conflict, op, map[string]string{"field": "handle", "rule": "taken"}, err)
		}
	}
	return postgres.Classify(op, err)
}

// insertWorkspace uses the ID the service just generated; it is one of the two
// statements without a workspace filter (SQL-QRY-02).
func insertWorkspace(ctx context.Context, tx postgres.DBTX, w Workspace) error {
	_, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name, created_at) VALUES ($1, $2, $3, $4)`,
		w.ID, w.Slug, w.Name, w.CreatedAt)
	return err
}

func insertPrincipal(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, p Principal) error {
	_, err := tx.Exec(ctx, `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, workspaceID, p.ID, p.Kind, p.Handle, p.DisplayName, p.CreatedAt)
	return err
}

const principalColumns = `workspace_id, id, kind, handle, display_name, disabled_at, created_at`

func scanPrincipal(row pgx.Row) (Principal, error) {
	var p Principal
	err := row.Scan(&p.WorkspaceID, &p.ID, &p.Kind, &p.Handle, &p.DisplayName, &p.DisabledAt, &p.CreatedAt)
	return p, err
}

func listPrincipals(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID) ([]Principal, error) {
	rows, err := tx.Query(ctx, `SELECT `+principalColumns+` FROM principals
		WHERE workspace_id = $1 ORDER BY handle, id`, workspaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Principal, error) { return scanPrincipal(r) })
}

func principalByHandle(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, handle string) (Principal, error) {
	return scanPrincipal(tx.QueryRow(ctx, `SELECT `+principalColumns+` FROM principals
		WHERE workspace_id = $1 AND handle = $2`, workspaceID, handle))
}

// principalByID reads a principal of the workspace by ID, e.g. the one a
// replayed AddPrincipal created.
func principalByID(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID) (Principal, error) {
	return scanPrincipal(tx.QueryRow(ctx, `SELECT `+principalColumns+` FROM principals
		WHERE workspace_id = $1 AND id = $2`, workspaceID, id))
}

// workspaceIDBySlug is the one statement that runs without a workspace: it
// resolves a slug before the workspace is known (SQL-QRY-02, 09 §9.5).
func workspaceIDBySlug(ctx context.Context, tx postgres.DBTX, slug string) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE slug = $1`, slug).Scan(&id)
	return id, err
}

// activeActorByHandle is actor resolution inside the workspace. Disabled
// principals are not selected, so they cannot act.
func activeActorByHandle(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, handle string) (Actor, error) {
	var a Actor
	err := tx.QueryRow(ctx, `SELECT workspace_id, id, kind FROM principals
		WHERE workspace_id = $1 AND handle = $2 AND disabled_at IS NULL`, workspaceID, handle).
		Scan(&a.WorkspaceID, &a.PrincipalID, &a.Kind)
	return a, err
}
