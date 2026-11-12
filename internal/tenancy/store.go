package tenancy

import (
	"context"
	"errors"
	"fmt"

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
	// pgx returns timestamptz in time.Local; the domain uses UTC (§7.6).
	p.CreatedAt = p.CreatedAt.UTC()
	if p.DisabledAt != nil {
		at := p.DisabledAt.UTC()
		p.DisabledAt = &at
	}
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

// principalByID reads the principal a replayed AddPrincipal created; ref is
// the ID stored as the claim's result.
func principalByID(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, ref string) (Principal, error) {
	id, err := uuid.Parse(ref)
	if err != nil {
		return Principal{}, fmt.Errorf("idempotency result is not a principal ID: %w", err)
	}
	return scanPrincipal(tx.QueryRow(ctx, `SELECT `+principalColumns+` FROM principals
		WHERE workspace_id = $1 AND id = $2`, workspaceID, id))
}

// actorBySlugAndHandle is actor resolution, the other statement that starts
// from a slug instead of a workspace ID (SQL-QRY-02). Disabled principals are
// not selected, so they cannot act.
func actorBySlugAndHandle(ctx context.Context, tx postgres.DBTX, slug, handle string) (Actor, error) {
	var a Actor
	err := tx.QueryRow(ctx, `SELECT p.workspace_id, p.id, p.kind
		FROM workspaces w
		JOIN principals p ON p.workspace_id = w.id
		WHERE w.slug = $1 AND p.handle = $2 AND p.disabled_at IS NULL`, slug, handle).
		Scan(&a.WorkspaceID, &a.PrincipalID, &a.Kind)
	return a, err
}
