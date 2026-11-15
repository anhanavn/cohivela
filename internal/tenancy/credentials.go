package tenancy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/text"
)

// Limits of server-mode credentials (09 §9.3); migration 00012 mirrors them.
const (
	MaxIssuerChars     = 2048
	MaxSubjectChars    = 255
	MaxTokenLabelChars = 200
	MaxReasonBytes     = 8192
	MinTokenLifetime   = 24 * time.Hour
	MaxTokenLifetime   = 365 * 24 * time.Hour
	DefaultTokenLife   = 90 * 24 * time.Hour
)

var issuerFormat = regexp.MustCompile(`^https://\S+$`)

// Identity links an OIDC (issuer, subject) to one human principal.
type Identity struct {
	WorkspaceID uuid.UUID
	PrincipalID uuid.UUID
	Issuer      string
	Subject     string
	CreatedBy   uuid.UUID
	CreatedAt   time.Time
}

// Token is an issued token without its secret.
type Token struct {
	WorkspaceID uuid.UUID
	ID          uuid.UUID
	PrincipalID uuid.UUID
	HolderKind  Kind
	Label       string
	CreatedBy   uuid.UUID
	CreatedAt   time.Time
	ExpiresAt   time.Time
	Revocation  *Revocation // nil while not revoked
}

// IssuedToken is the result of IssueToken. Secret is the token to hand to the
// agent; it is set only on the first issue and never stored. A replay returns
// the token without it and SecretShown false.
type IssuedToken struct {
	Token
	Secret      string
	SecretShown bool
}

// Revocation records who revoked a token and when.
type Revocation struct {
	TokenID   uuid.UUID
	RevokedBy uuid.UUID
	RevokedAt time.Time
}

// LinkIdentityInput links an OIDC identity to a human of the actor's workspace.
type LinkIdentityInput struct {
	Handle         string
	Issuer         string
	Subject        string
	IdempotencyKey string
}

// IssueTokenInput issues a token to an agent or service principal. A zero
// ExpiresIn means DefaultTokenLife.
type IssueTokenInput struct {
	Handle         string
	Label          string
	ExpiresIn      time.Duration
	IdempotencyKey string
}

// DisablePrincipalInput disables a principal of the actor's workspace.
type DisablePrincipalInput struct {
	Handle         string
	Reason         string
	IdempotencyKey string
}

// Idempotent operations of the credentials and their request-hash tags (§7.4).
const (
	opLinkIdentity    = "tenancy.link_identity"
	tagLinkIdentity   = "cohivela.request.tenancy.link_identity.v1"
	opIssueToken      = "tenancy.issue_token"
	tagIssueToken     = "cohivela.request.tenancy.issue_token.v1"
	opDisablePrincip  = "tenancy.disable_principal"
	tagDisablePrincip = "cohivela.request.tenancy.disable_principal.v1"
)

type linkIdentityRequest struct {
	Handle  string `json:"handle"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type issueTokenRequest struct {
	Handle           string `json:"handle"`
	Label            string `json:"label"`
	ExpiresInSeconds int64  `json:"expires_in_seconds"` // the default already resolved
}

type disablePrincipalRequest struct {
	Handle string `json:"handle"`
	Reason string `json:"reason"`
}

// LinkIdentity links (issuer, subject) to a human principal. Only humans link
// (§3.7, a step-up operation in server mode).
//
// Errors: Invalid (input; the target is not a human), Forbidden (actor not
// human), NotFound (no such handle), Conflict (the identity is linked, or the
// principal already has an identity of this issuer), IdempotencyConflict,
// Unavailable.
func (s *Service) LinkIdentity(ctx context.Context, actor Actor, in LinkIdentityInput) (Identity, error) {
	const op = "tenancy.LinkIdentity"
	if err := firstErr(checkHandle(op, in.Handle), checkIssuer(op, in.Issuer), checkSubject(op, in.Subject),
		idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return Identity{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Identity{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opLinkIdentity, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagLinkIdentity, linkIdentityRequest{Handle: in.Handle, Issuer: in.Issuer, Subject: in.Subject})
	var out Identity
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		_, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			target, err := principalByHandle(ctx, tx, actor.WorkspaceID, in.Handle)
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_principal"}, err)
			}
			if err != nil {
				return uuid.Nil, postgres.Classify(op, err)
			}
			if target.Kind != KindHuman {
				return uuid.Nil, errs.InvalidField(op, "handle", "human_principal")
			}
			out = Identity{WorkspaceID: actor.WorkspaceID, PrincipalID: target.ID, Issuer: in.Issuer, Subject: in.Subject,
				CreatedBy: actor.PrincipalID, CreatedAt: now}
			return target.ID, mapCredentialError(op, insertIdentity(ctx, tx, out))
		})
		if err != nil || !replayed {
			return err
		}
		out, err = identityOf(ctx, tx, actor.WorkspaceID, in.Issuer, in.Subject)
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Identity{}, err
	}
	return out, nil
}

// IssueToken issues a token to an agent or service principal of the actor's
// workspace. Only humans issue (§3.7, a step-up operation in server mode).
//
// Errors: Invalid (input; the target is a human or disabled), Forbidden
// (actor not human), NotFound (no such handle), IdempotencyConflict,
// Unavailable.
func (s *Service) IssueToken(ctx context.Context, actor Actor, in IssueTokenInput) (IssuedToken, error) {
	const op = "tenancy.IssueToken"
	if in.ExpiresIn == 0 {
		in.ExpiresIn = DefaultTokenLife
	}
	if err := firstErr(checkHandle(op, in.Handle), checkLabel(op, in.Label), checkLifetime(op, in.ExpiresIn),
		idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return IssuedToken{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return IssuedToken{}, err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return IssuedToken{}, errs.E(errs.Unavailable, op, map[string]string{"rule": "no_randomness"}, err)
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opIssueToken, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagIssueToken, issueTokenRequest{Handle: in.Handle, Label: in.Label, ExpiresInSeconds: int64(in.ExpiresIn / time.Second)})
	var out IssuedToken
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		id, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			target, err := principalByHandle(ctx, tx, actor.WorkspaceID, in.Handle)
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_principal"}, err)
			}
			if err != nil {
				return uuid.Nil, postgres.Classify(op, err)
			}
			switch {
			case target.Kind == KindHuman:
				return uuid.Nil, errs.InvalidField(op, "handle", "agent_or_service_principal")
			case target.DisabledAt != nil:
				return uuid.Nil, errs.InvalidField(op, "handle", "principal_disabled")
			}
			t := Token{WorkspaceID: actor.WorkspaceID, ID: s.ids.New(), PrincipalID: target.ID, HolderKind: target.Kind, Label: in.Label,
				CreatedBy: actor.PrincipalID, CreatedAt: now, ExpiresAt: now.Add(in.ExpiresIn)}
			out = IssuedToken{Token: t, Secret: FormatToken(t.ID, secret), SecretShown: true}
			return t.ID, mapCredentialError(op, insertToken(ctx, tx, t, TokenHash(secret)))
		})
		if err != nil || !replayed {
			return err
		}
		t, err := tokenByID(ctx, tx, actor.WorkspaceID, id)
		out = IssuedToken{Token: t} // the secret is not stored, so a replay cannot show it
		return postgres.Classify(op, err)
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return out, nil
}

// ListTokens lists the workspace's tokens, newest first, never their
// secrets. Only humans list (§3.7).
//
// Errors: Forbidden, Unavailable.
func (s *Service) ListTokens(ctx context.Context, actor Actor) ([]Token, error) {
	const op = "tenancy.ListTokens"
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return nil, err
	}
	var out []Token
	err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		var err error
		out, err = listTokens(ctx, tx, actor.WorkspaceID)
		return postgres.Classify(op, err)
	})
	return out, err
}

// RevokeToken revokes a token of the actor's workspace. It is naturally
// idempotent: revoking a revoked token returns the existing revocation. Only
// humans revoke (§3.7, a step-up operation in server mode).
//
// Errors: Forbidden, NotFound (no such token in the workspace), Unavailable.
func (s *Service) RevokeToken(ctx context.Context, actor Actor, tokenID uuid.UUID) (Revocation, error) {
	const op = "tenancy.RevokeToken"
	if tokenID == uuid.Nil {
		return Revocation{}, errs.InvalidField(op, "token_id", "required")
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Revocation{}, err
	}
	now := s.clock.Now()
	var out Revocation
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		if _, err := tokenByID(ctx, tx, actor.WorkspaceID, tokenID); errors.Is(err, pgx.ErrNoRows) {
			return errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_token"}, err)
		} else if err != nil {
			return postgres.Classify(op, err)
		}
		if err := insertRevocation(ctx, tx, actor.WorkspaceID, Revocation{TokenID: tokenID, RevokedBy: actor.PrincipalID, RevokedAt: now}); err != nil {
			return mapCredentialError(op, err)
		}
		var err error
		out, err = revocationOf(ctx, tx, actor.WorkspaceID, tokenID)
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Revocation{}, err
	}
	return out, nil
}

// DisablePrincipal disables a principal of the actor's workspace, once, with
// a reason; a disabled principal cannot act or authenticate. The last active
// human of a workspace cannot be disabled. Only humans disable (§3.7, a
// step-up operation in server mode).
//
// Errors: Invalid (input), Forbidden (actor not human), NotFound (no such
// handle), Conflict (already disabled; the last active human),
// IdempotencyConflict, Unavailable.
func (s *Service) DisablePrincipal(ctx context.Context, actor Actor, in DisablePrincipalInput) (Principal, error) {
	const op = "tenancy.DisablePrincipal"
	if err := firstErr(checkHandle(op, in.Handle), checkReason(op, in.Reason), idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return Principal{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Principal{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opDisablePrincip, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagDisablePrincip, disablePrincipalRequest{Handle: in.Handle, Reason: in.Reason})
	var out Principal
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		id, _, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			// Lock the active humans first, in ID order (SQL-LOCK-05): two humans
			// disabling each other at once serialize here, so one always remains.
			active, err := lockActiveHumans(ctx, tx, actor.WorkspaceID)
			if err != nil {
				return uuid.Nil, postgres.Classify(op, err)
			}
			target, err := principalByHandle(ctx, tx, actor.WorkspaceID, in.Handle)
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_principal"}, err)
			}
			if err != nil {
				return uuid.Nil, postgres.Classify(op, err)
			}
			switch {
			case target.DisabledAt != nil:
				return uuid.Nil, errs.E(errs.Conflict, op, map[string]string{"rule": "already_disabled"}, nil)
			case target.Kind == KindHuman && len(active) == 1 && active[0] == target.ID:
				return uuid.Nil, errs.E(errs.Conflict, op, map[string]string{"rule": "last_active_human"}, nil)
			}
			if err := disablePrincipal(ctx, tx, actor.WorkspaceID, target.ID, in.Reason, actor.PrincipalID, now); err != nil {
				return uuid.Nil, mapCredentialError(op, err)
			}
			return target.ID, nil
		})
		if err != nil {
			return err
		}
		out, err = principalByID(ctx, tx, actor.WorkspaceID, id) // the disabled principal, also on a replay
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Principal{}, err
	}
	return out, nil
}

// errUnauthenticated is the one answer for every failed authentication; the
// cause, kept for logs, says which case it was (ADR-0016).
func errUnauthenticated(op, reason string) error {
	return errs.E(errs.Unauthenticated, op, nil, fmt.Errorf("authentication failed: %s", reason))
}

// AuthenticateToken turns a chv_ token into the actor of its principal in the
// workspace named by slug. Every failure is Unauthenticated, including an
// unknown slug: the caller learns nothing about which part was wrong.
func (s *Service) AuthenticateToken(ctx context.Context, slug, raw string) (Actor, error) {
	const op = "tenancy.AuthenticateToken"
	id, secret, ok := ParseToken(raw)
	presented := TokenHash(secret) // before any lookup, so every path costs the same work
	if !ok || checkSlug(op, slug) != nil {
		return Actor{}, errUnauthenticated(op, "malformed")
	}
	ws, err := s.workspaceBySlug(ctx, slug)
	if err != nil {
		return Actor{}, err
	}
	if ws == uuid.Nil {
		return Actor{}, errUnauthenticated(op, "unknown_workspace")
	}
	now := s.clock.Now()
	var a Actor
	err = postgres.InReadTx(ctx, s.pool, ws, func(tx pgx.Tx) error {
		c, err := tokenCredential(ctx, tx, ws, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errUnauthenticated(op, "unknown_token")
		case err != nil:
			return postgres.Classify(op, err)
		case !sameHash(c.hash, presented):
			return errUnauthenticated(op, "wrong_secret")
		case c.revoked:
			return errUnauthenticated(op, "revoked")
		case !now.Before(c.expiresAt):
			return errUnauthenticated(op, "expired")
		case c.disabled:
			return errUnauthenticated(op, "principal_disabled")
		}
		a = Actor{WorkspaceID: ws, PrincipalID: c.principalID, Kind: c.kind}
		return nil
	})
	if err != nil {
		return Actor{}, err
	}
	return a, nil
}

// AuthenticateIdentity turns a verified OIDC (issuer, subject) into the actor
// of the linked human in the workspace named by slug. The caller verifies the
// ID token first, outside any transaction. Every failure is Unauthenticated.
func (s *Service) AuthenticateIdentity(ctx context.Context, slug, issuer, subject string) (Actor, error) {
	const op = "tenancy.AuthenticateIdentity"
	if checkSlug(op, slug) != nil || checkIssuer(op, issuer) != nil || checkSubject(op, subject) != nil {
		return Actor{}, errUnauthenticated(op, "malformed")
	}
	ws, err := s.workspaceBySlug(ctx, slug)
	if err != nil {
		return Actor{}, err
	}
	if ws == uuid.Nil {
		return Actor{}, errUnauthenticated(op, "unknown_workspace")
	}
	var a Actor
	err = postgres.InReadTx(ctx, s.pool, ws, func(tx pgx.Tx) error {
		var err error
		a, err = activeActorByIdentity(ctx, tx, ws, issuer, subject)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUnauthenticated(op, "no_active_identity")
		}
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Actor{}, err
	}
	return a, nil
}

// workspaceBySlug resolves a slug in the one unscoped read; uuid.Nil means
// no such workspace.
func (s *Service) workspaceBySlug(ctx context.Context, slug string) (uuid.UUID, error) {
	var ws uuid.UUID
	err := postgres.InUnscopedReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		ws, err = workspaceIDBySlug(ctx, tx, slug)
		if errors.Is(err, pgx.ErrNoRows) {
			ws = uuid.Nil
			return nil
		}
		return postgres.Classify("tenancy.workspaceBySlug", err)
	})
	return ws, err
}

func checkIssuer(op, issuer string) error {
	if rule := text.Chars(issuer, MaxIssuerChars); rule != "" {
		return errs.InvalidField(op, "issuer", rule)
	}
	if !issuerFormat.MatchString(issuer) {
		return errs.InvalidField(op, "issuer", "https_url")
	}
	return nil
}

func checkSubject(op, subject string) error {
	if rule := text.Chars(subject, MaxSubjectChars); rule != "" {
		return errs.InvalidField(op, "subject", rule)
	}
	return nil
}

func checkLabel(op, label string) error {
	if rule := text.Chars(label, MaxTokenLabelChars); rule != "" {
		return errs.InvalidField(op, "label", rule)
	}
	return nil
}

func checkReason(op, reason string) error {
	if rule := text.Bytes(reason, MaxReasonBytes); rule != "" {
		return errs.InvalidField(op, "reason", rule)
	}
	return nil
}

func checkLifetime(op string, d time.Duration) error {
	switch {
	case d < MinTokenLifetime:
		return errs.InvalidField(op, "expires_in", "min_1_day")
	case d > MaxTokenLifetime:
		return errs.InvalidField(op, "expires_in", "max_365_days")
	}
	return nil
}
