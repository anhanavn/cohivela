package tenancy

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Constraint names from migration 00012 that a write can reach once the
// service has validated its input (SQL-ERR-01).
const (
	conIdentitiesPK      = "identities_pkey"
	conIdentitiesIssuer  = "identities_principal_issuer"
	conIdentitiesHuman   = "identities_principal_kind_fk"
	conTokensHolder      = "tokens_holder_kind_fk"
	conCreatorIdentities = "identities_creator_kind_fk"
	conCreatorTokens     = "tokens_creator_kind_fk"
	conRevokerKind       = "token_revocations_revoker_kind_fk"
	conDisablerKind      = "principal_disablements_disabler_kind_fk"
	conDisablementsPK    = "principal_disablements_pkey"
	ruleHumanActor       = "human_principal_in_workspace"
)

func mapCredentialError(op string, err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return postgres.Classify(op, err)
	}
	switch pgErr.ConstraintName {
	case conIdentitiesPK:
		return errs.E(errs.Conflict, op, map[string]string{"rule": "identity_linked"}, err)
	case conIdentitiesIssuer:
		return errs.E(errs.Conflict, op, map[string]string{"rule": "principal_has_identity_of_issuer"}, err)
	case conIdentitiesHuman:
		return errs.E(errs.Invalid, op, map[string]string{"field": "handle", "rule": "human_principal"}, err)
	case conTokensHolder:
		return errs.E(errs.Invalid, op, map[string]string{"field": "handle", "rule": "agent_or_service_principal"}, err)
	case conCreatorIdentities, conCreatorTokens, conRevokerKind, conDisablerKind:
		return errs.E(errs.Invalid, op, map[string]string{"field": "actor", "rule": ruleHumanActor}, err)
	case conDisablementsPK:
		return errs.E(errs.Conflict, op, map[string]string{"rule": "already_disabled"}, err)
	}
	return postgres.Classify(op, err)
}

func insertIdentity(ctx context.Context, tx postgres.DBTX, i Identity) error {
	_, err := tx.Exec(ctx, `INSERT INTO identities (workspace_id, principal_id, issuer, subject, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, i.WorkspaceID, i.PrincipalID, i.Issuer, i.Subject, i.CreatedBy, i.CreatedAt)
	return err
}

func identityOf(ctx context.Context, tx postgres.DBTX, ws uuid.UUID, issuer, subject string) (Identity, error) {
	i := Identity{WorkspaceID: ws, Issuer: issuer, Subject: subject}
	err := tx.QueryRow(ctx, `SELECT principal_id, created_by, created_at FROM identities
		WHERE workspace_id = $1 AND issuer = $2 AND subject = $3`, ws, issuer, subject).Scan(&i.PrincipalID, &i.CreatedBy, &i.CreatedAt)
	return i, err
}

func insertToken(ctx context.Context, tx postgres.DBTX, t Token, hash [32]byte) error {
	_, err := tx.Exec(ctx, `INSERT INTO tokens (workspace_id, id, principal_id, holder_kind, label, secret_hash, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		t.WorkspaceID, t.ID, t.PrincipalID, t.HolderKind, t.Label, hash[:], t.CreatedBy, t.CreatedAt, t.ExpiresAt)
	return err
}

const tokenColumns = `t.workspace_id, t.id, t.principal_id, t.holder_kind, t.label, t.created_by, t.created_at, t.expires_at,
	r.revoked_by, r.revoked_at`

func scanToken(row pgx.Row) (Token, error) {
	var t Token
	var by *uuid.UUID
	var at *time.Time
	if err := row.Scan(&t.WorkspaceID, &t.ID, &t.PrincipalID, &t.HolderKind, &t.Label, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt, &by, &at); err != nil {
		return Token{}, err
	}
	if by != nil && at != nil {
		t.Revocation = &Revocation{TokenID: t.ID, RevokedBy: *by, RevokedAt: *at}
	}
	return t, nil
}

func tokenByID(ctx context.Context, tx postgres.DBTX, ws, id uuid.UUID) (Token, error) {
	return scanToken(tx.QueryRow(ctx, `SELECT `+tokenColumns+` FROM tokens t
		LEFT JOIN token_revocations r ON r.workspace_id = t.workspace_id AND r.token_id = t.id
		WHERE t.workspace_id = $1 AND t.id = $2`, ws, id))
}

func listTokens(ctx context.Context, tx postgres.DBTX, ws uuid.UUID) ([]Token, error) {
	rows, err := tx.Query(ctx, `SELECT `+tokenColumns+` FROM tokens t
		LEFT JOIN token_revocations r ON r.workspace_id = t.workspace_id AND r.token_id = t.id
		WHERE t.workspace_id = $1 ORDER BY t.created_at DESC, t.id DESC`, ws)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Token, error) { return scanToken(r) })
}

// insertRevocation is set-once: a second revocation of a token changes nothing.
func insertRevocation(ctx context.Context, tx postgres.DBTX, ws uuid.UUID, r Revocation) error {
	_, err := tx.Exec(ctx, `INSERT INTO token_revocations (workspace_id, token_id, revoked_by, revoked_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT (workspace_id, token_id) DO NOTHING`, ws, r.TokenID, r.RevokedBy, r.RevokedAt)
	return err
}

func revocationOf(ctx context.Context, tx postgres.DBTX, ws, tokenID uuid.UUID) (Revocation, error) {
	r := Revocation{TokenID: tokenID}
	err := tx.QueryRow(ctx, `SELECT revoked_by, revoked_at FROM token_revocations WHERE workspace_id = $1 AND token_id = $2`,
		ws, tokenID).Scan(&r.RevokedBy, &r.RevokedAt)
	return r, err
}

// lockActiveHumans locks the workspace's active humans FOR UPDATE in ID order
// and returns their IDs (the "last active human" rule of DisablePrincipal).
func lockActiveHumans(ctx context.Context, tx postgres.DBTX, ws uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM principals
		WHERE workspace_id = $1 AND kind = 'human' AND disabled_at IS NULL ORDER BY id FOR UPDATE`, ws)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// disablePrincipal appends the disablement and sets the cached disabled_at,
// conditionally, in the caller's transaction.
func disablePrincipal(ctx context.Context, tx postgres.DBTX, ws, id uuid.UUID, reason string, by uuid.UUID, at time.Time) error {
	if _, err := tx.Exec(ctx, `INSERT INTO principal_disablements (workspace_id, principal_id, reason, disabled_by, disabled_at)
		VALUES ($1, $2, $3, $4, $5)`, ws, id, reason, by, at); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE principals SET disabled_at = $3 WHERE workspace_id = $1 AND id = $2 AND disabled_at IS NULL`, ws, id, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errs.E(errs.Conflict, "tenancy.disablePrincipal", map[string]string{"rule": "already_disabled"}, nil)
	}
	return nil
}

type tokenRow struct {
	principalID uuid.UUID
	kind        Kind
	hash        [32]byte
	expiresAt   time.Time
	revoked     bool
	disabled    bool
}

func tokenCredential(ctx context.Context, tx postgres.DBTX, ws, id uuid.UUID) (tokenRow, error) {
	var c tokenRow
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT t.principal_id, t.holder_kind, t.secret_hash, t.expires_at,
			EXISTS (SELECT 1 FROM token_revocations r WHERE r.workspace_id = t.workspace_id AND r.token_id = t.id),
			p.disabled_at IS NOT NULL
		FROM tokens t JOIN principals p ON p.workspace_id = t.workspace_id AND p.id = t.principal_id
		WHERE t.workspace_id = $1 AND t.id = $2`, ws, id).Scan(&c.principalID, &c.kind, &hash, &c.expiresAt, &c.revoked, &c.disabled)
	if err != nil {
		return tokenRow{}, err
	}
	c.hash = [32]byte(hash) // 32 bytes by tokens_secret_hash_check
	return c, nil
}

func activeActorByIdentity(ctx context.Context, tx postgres.DBTX, ws uuid.UUID, issuer, subject string) (Actor, error) {
	var a Actor
	err := tx.QueryRow(ctx, `SELECT p.workspace_id, p.id, p.kind FROM identities i
		JOIN principals p ON p.workspace_id = i.workspace_id AND p.id = i.principal_id
		WHERE i.workspace_id = $1 AND i.issuer = $2 AND i.subject = $3 AND p.disabled_at IS NULL`, ws, issuer, subject).
		Scan(&a.WorkspaceID, &a.PrincipalID, &a.Kind)
	return a, err
}
