package tenancy

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/text"
)

// Service creates workspaces and principals and resolves actors.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
	ids   ids.Generator
}

// NewService returns a Service over pool, taking times from clk and IDs from gen.
func NewService(pool *pgxpool.Pool, clk clock.Clock, gen ids.Generator) *Service {
	return &Service{pool: pool, clock: clk, ids: gen}
}

// CreateWorkspaceInput creates a workspace and its first human principal, who
// then acts for all later setup. An empty display name defaults to the handle.
//
// FirstHumanIssuer and FirstHumanSubject, both or neither, also link the first
// human to that OIDC identity in the same transaction, so the person can log in
// through `serve` at once (09 §9.3). The adapter checks the issuer against the
// configured one; this service only checks the values like LinkIdentity does.
type CreateWorkspaceInput struct {
	Slug                  string
	Name                  string
	FirstHumanHandle      string
	FirstHumanDisplayName string
	FirstHumanIssuer      string
	FirstHumanSubject     string
}

// CreateWorkspaceResult is the new workspace and its first human, with the
// identity linked to that human, or nil when none was requested.
type CreateWorkspaceResult struct {
	Workspace          Workspace
	FirstHuman         Principal
	FirstHumanIdentity *Identity
}

// CreateWorkspace is the bootstrap operation and takes no actor; there is no
// idempotency key, the unique slug is the guard (architecture/07-cross-cutting.md §7.4).
// The first human is the creator of the first identity: no other principal
// exists yet, and identities.created_by must be a human of the workspace.
//
// Errors: errs.Invalid for a malformed slug, name, handle, display name, issuer
// or subject, and for an issuer given without a subject or the reverse,
// errs.Conflict for a taken slug, errs.Unavailable when the database cannot be
// reached.
func (s *Service) CreateWorkspace(ctx context.Context, in CreateWorkspaceInput) (CreateWorkspaceResult, error) {
	const op = "tenancy.CreateWorkspace"
	if in.FirstHumanDisplayName == "" {
		in.FirstHumanDisplayName = in.FirstHumanHandle
	}
	linked := in.FirstHumanIssuer != "" || in.FirstHumanSubject != ""
	checks := []error{
		checkSlug(op, in.Slug),
		checkName(op, "name", in.Name),
		checkHandle(op, in.FirstHumanHandle),
		checkName(op, "first_human_display_name", in.FirstHumanDisplayName),
	}
	if linked { // an empty one of the two fails as required
		checks = append(checks, checkIssuer(op, "first_human_issuer", in.FirstHumanIssuer),
			checkSubject(op, "first_human_subject", in.FirstHumanSubject))
	}
	if err := firstErr(checks...); err != nil {
		return CreateWorkspaceResult{}, err
	}

	now := s.clock.Now()
	w := Workspace{ID: s.ids.New(), Slug: in.Slug, Name: in.Name, CreatedAt: now}
	h := Principal{WorkspaceID: w.ID, ID: s.ids.New(), Kind: KindHuman, Handle: in.FirstHumanHandle,
		DisplayName: in.FirstHumanDisplayName, CreatedAt: now}
	res := CreateWorkspaceResult{Workspace: w, FirstHuman: h}
	if linked {
		res.FirstHumanIdentity = &Identity{WorkspaceID: w.ID, PrincipalID: h.ID, Issuer: in.FirstHumanIssuer,
			Subject: in.FirstHumanSubject, CreatedBy: h.ID, CreatedAt: now}
	}
	err := postgres.InTx(ctx, s.pool, w.ID, func(tx pgx.Tx) error {
		if err := insertWorkspace(ctx, tx, w); err != nil {
			return mapWriteError(op, err)
		}
		if err := insertPrincipal(ctx, tx, w.ID, h); err != nil {
			return mapWriteError(op, err)
		}
		if res.FirstHumanIdentity == nil {
			return nil
		}
		return mapCredentialError(op, insertIdentity(ctx, tx, *res.FirstHumanIdentity))
	})
	if err != nil {
		return CreateWorkspaceResult{}, err
	}
	return res, nil
}

// AddPrincipalInput adds a principal to the actor's workspace. An empty display
// name defaults to the handle.
type AddPrincipalInput struct {
	Handle         string
	DisplayName    string
	Kind           Kind
	IdempotencyKey string
}

// addPrincipalRequest is what a retry must repeat exactly: every input that
// affects the outcome, with the display name default already applied.
type addPrincipalRequest struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	Kind        Kind   `json:"kind"`
}

// Idempotent operations of this module and their request-hash tags (§7.4).
const (
	opAddPrincipal  = "tenancy.add_principal"
	tagAddPrincipal = "cohivela.request.tenancy.add_principal.v1"
)

// AddPrincipal adds a principal to the actor's workspace; only humans may
// (§3.7). A retry with the same key and request returns the same principal.
//
// Errors: Invalid, Forbidden (agent or service actor), Conflict (handle
// taken), IdempotencyConflict, Unavailable.
func (s *Service) AddPrincipal(ctx context.Context, actor Actor, in AddPrincipalInput) (Principal, error) {
	const op = "tenancy.AddPrincipal"
	if in.DisplayName == "" {
		in.DisplayName = in.Handle
	}
	if !in.Kind.Valid() {
		return Principal{}, errs.InvalidField(op, "kind", "unknown_kind")
	}
	if err := firstErr(checkHandle(op, in.Handle), checkName(op, "display_name", in.DisplayName),
		idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return Principal{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Principal{}, err
	}

	now := s.clock.Now()
	p := Principal{WorkspaceID: actor.WorkspaceID, ID: s.ids.New(), Kind: in.Kind, Handle: in.Handle,
		DisplayName: in.DisplayName, CreatedAt: now}
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opAddPrincipal, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagAddPrincipal, addPrincipalRequest{Handle: in.Handle, DisplayName: in.DisplayName, Kind: in.Kind})
	var out Principal
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		id, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			return p.ID, mapWriteError(op, insertPrincipal(ctx, tx, actor.WorkspaceID, p))
		})
		if err != nil {
			return err
		}
		if !replayed {
			out = p
			return nil
		}
		out, err = principalByID(ctx, tx, actor.WorkspaceID, id)
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Principal{}, err
	}
	return out, nil
}

// ListPrincipals lists the principals of the actor's workspace by handle,
// including disabled ones. errs.Unavailable when the database cannot be reached.
func (s *Service) ListPrincipals(ctx context.Context, actor Actor) ([]Principal, error) {
	const op = "tenancy.ListPrincipals"
	var out []Principal
	err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		var err error
		out, err = listPrincipals(ctx, tx, actor.WorkspaceID)
		return postgres.Classify(op, err)
	})
	return out, err
}

// ResolveActor finds the principal that acts: the one with handle in the
// workspace with workspaceSlug, if it is not disabled. An unknown workspace,
// an unknown handle and a disabled principal all return errs.NotFound with the
// same detail, so resolution does not reveal which part failed. A malformed
// slug or handle is errs.Invalid; errs.Unavailable when the database cannot be
// reached.
func (s *Service) ResolveActor(ctx context.Context, workspaceSlug, handle string) (Actor, error) {
	const op = "tenancy.ResolveActor"
	if err := firstErr(checkSlug(op, workspaceSlug), checkHandle(op, handle)); err != nil {
		return Actor{}, err
	}
	// The same error for an unknown workspace, an unknown handle and a disabled principal.
	notFound := func(err error) error {
		return errs.E(errs.NotFound, op, map[string]string{"rule": "no_active_principal"}, err)
	}
	// The slug is resolved first, without a workspace; everything after runs inside it (09 §9.5).
	var ws uuid.UUID
	err := postgres.InUnscopedReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		ws, err = workspaceIDBySlug(ctx, tx, workspaceSlug)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound(err)
		}
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Actor{}, err
	}
	var a Actor
	err = postgres.InReadTx(ctx, s.pool, ws, func(tx pgx.Tx) error {
		var err error
		a, err = activeActorByHandle(ctx, tx, ws, handle)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound(err)
		}
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Actor{}, err
	}
	return a, nil
}

// PrincipalByHandle finds a principal of the actor's workspace by handle,
// including a disabled one; adapters use it to resolve --owner and --assignee.
// Errors: errs.Invalid for a malformed handle, errs.NotFound for a handle not
// in the workspace, errs.Unavailable when the database cannot be reached.
func (s *Service) PrincipalByHandle(ctx context.Context, actor Actor, handle string) (Principal, error) {
	const op = "tenancy.PrincipalByHandle"
	if err := checkHandle(op, handle); err != nil {
		return Principal{}, err
	}
	var p Principal
	err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		var err error
		p, err = principalByHandle(ctx, tx, actor.WorkspaceID, handle)
		if errors.Is(err, pgx.ErrNoRows) {
			return errs.E(errs.NotFound, op, map[string]string{"field": "handle", "rule": "no_such_principal"}, err)
		}
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Principal{}, err
	}
	return p, nil
}

// Self returns the actor's own principal; GET /me reads it (09 §9.4).
//
// Errors: errs.NotFound when the principal is not in the actor's workspace.
func (s *Service) Self(ctx context.Context, actor Actor) (Principal, error) {
	const op = "tenancy.Self"
	var p Principal
	err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		var err error
		p, err = principalByID(ctx, tx, actor.WorkspaceID, actor.PrincipalID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_principal"}, err)
		}
		return postgres.Classify(op, err)
	})
	if err != nil {
		return Principal{}, err
	}
	return p, nil
}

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

// issuerFormat is the shape of an identity's issuer: "https://", then printable
// ASCII (0x21 to 0x7E) and nothing else, so no space or control character of
// any kind. Migration 00012's CHECK, `^https://[^\s]+$`, accepts every such
// value under any locale of the database; a wider set here would let a value
// pass this check and fail at the insert (09 §9.3). Internationalized hosts
// and paths are written in their ASCII form.
var issuerFormat = regexp.MustCompile(`^https://[!-~]+$`)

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
	PrincipalID    uuid.UUID // the human; adapters resolve handles with PrincipalByHandle
	Issuer         string
	Subject        string
	IdempotencyKey string
}

// IssueTokenInput issues a token to an agent or service principal. A zero
// ExpiresIn means DefaultTokenLife.
type IssueTokenInput struct {
	PrincipalID    uuid.UUID // the agent or service holder
	Label          string
	ExpiresIn      time.Duration
	IdempotencyKey string
}

// DisablePrincipalInput disables a principal of the actor's workspace.
type DisablePrincipalInput struct {
	PrincipalID    uuid.UUID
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
	PrincipalID uuid.UUID `json:"principal_id"`
	Issuer      string    `json:"issuer"`
	Subject     string    `json:"subject"`
}

type issueTokenRequest struct {
	PrincipalID      uuid.UUID `json:"principal_id"`
	Label            string    `json:"label"`
	ExpiresInSeconds int64     `json:"expires_in_seconds"` // the default already resolved
}

type disablePrincipalRequest struct {
	PrincipalID uuid.UUID `json:"principal_id"`
	Reason      string    `json:"reason"`
}

// LinkIdentity links (issuer, subject) to a human principal. Only humans link
// (§3.7, a step-up operation in server mode).
//
// Errors: Invalid (input; the target is not a human, or is disabled),
// Forbidden (actor not human), NotFound (no such principal in the workspace), Conflict (the identity is linked, or the
// principal already has an identity of this issuer), IdempotencyConflict,
// Unavailable.
func (s *Service) LinkIdentity(ctx context.Context, actor Actor, in LinkIdentityInput) (Identity, error) {
	const op = "tenancy.LinkIdentity"
	if err := firstErr(checkPrincipalID(op, in.PrincipalID), checkIssuer(op, "issuer", in.Issuer), checkSubject(op, "subject", in.Subject),
		idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return Identity{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Identity{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opLinkIdentity, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagLinkIdentity, linkIdentityRequest{PrincipalID: in.PrincipalID, Issuer: in.Issuer, Subject: in.Subject})
	var out Identity
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		_, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			target, err := s.target(ctx, tx, op, actor.WorkspaceID, in.PrincipalID)
			if err != nil {
				return uuid.Nil, err
			}
			switch {
			case target.Kind != KindHuman:
				return uuid.Nil, errs.InvalidField(op, "principal_id", "human_principal")
			case target.DisabledAt != nil:
				return uuid.Nil, errs.InvalidField(op, "principal_id", "principal_disabled")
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
// (actor not human), NotFound (no such principal in the workspace), IdempotencyConflict,
// Unavailable.
func (s *Service) IssueToken(ctx context.Context, actor Actor, in IssueTokenInput) (IssuedToken, error) {
	const op = "tenancy.IssueToken"
	if in.ExpiresIn == 0 {
		in.ExpiresIn = DefaultTokenLife
	}
	if err := firstErr(checkPrincipalID(op, in.PrincipalID), checkLabel(op, in.Label), checkLifetime(op, in.ExpiresIn),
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
	hash := hashing.Sum(tagIssueToken, issueTokenRequest{PrincipalID: in.PrincipalID, Label: in.Label, ExpiresInSeconds: int64(in.ExpiresIn / time.Second)})
	var out IssuedToken
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		id, replayed, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			target, err := s.target(ctx, tx, op, actor.WorkspaceID, in.PrincipalID)
			if err != nil {
				return uuid.Nil, err
			}
			switch {
			case target.Kind == KindHuman:
				return uuid.Nil, errs.InvalidField(op, "principal_id", "agent_or_service_principal")
			case target.DisabledAt != nil:
				return uuid.Nil, errs.InvalidField(op, "principal_id", "principal_disabled")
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
// Errors: Invalid (nil token ID), Forbidden, NotFound (no such token in the
// workspace), Unavailable.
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
// Errors: Invalid (input), Forbidden (actor not human, or disabled while
// waiting), NotFound (no such principal in the workspace), Conflict (already disabled; the last active human),
// IdempotencyConflict, Unavailable.
func (s *Service) DisablePrincipal(ctx context.Context, actor Actor, in DisablePrincipalInput) (Principal, error) {
	const op = "tenancy.DisablePrincipal"
	if err := firstErr(checkPrincipalID(op, in.PrincipalID), checkReason(op, in.Reason), idempotency.CheckKey(op, in.IdempotencyKey)); err != nil {
		return Principal{}, err
	}
	if err := RequireKind(op, actor, KindHuman); err != nil {
		return Principal{}, err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opDisablePrincip, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagDisablePrincip, disablePrincipalRequest{PrincipalID: in.PrincipalID, Reason: in.Reason})
	var out Principal
	err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		id, _, err := idempotency.DoID(ctx, tx, scope, hash, now, func() (uuid.UUID, error) {
			// Lock the active humans first, in ID order (SQL-LOCK-05): two humans
			// disabling each other at once serialize here, so one always remains.
			active, err := lockActiveHumans(ctx, tx, actor.WorkspaceID)
			if err != nil {
				return uuid.Nil, postgres.Classify(op, err)
			}
			// An actor disabled while this request waited for the lock may not act.
			if !slices.Contains(active, actor.PrincipalID) {
				return uuid.Nil, errs.E(errs.Forbidden, op, map[string]string{"rule": "actor_disabled"}, nil)
			}
			target, err := s.target(ctx, tx, op, actor.WorkspaceID, in.PrincipalID)
			if err != nil {
				return uuid.Nil, err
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
	return errs.E(errs.Unauthenticated, op, nil, authFailureError{reason})
}

// authFailureError is the cause of an Unauthenticated error: the internal reason,
// a fixed word such as "expired", never a credential or a value.
type authFailureError struct{ reason string }

func (f authFailureError) Error() string { return "authentication failed: " + f.reason }

// FailureReason returns the internal reason of a failed authentication, for
// the server's log only (09 §9.7), or "" when err is not one. Callers never
// show it to the client: every failure looks the same from outside.
func FailureReason(err error) string {
	if f, ok := errors.AsType[authFailureError](err); ok {
		return f.reason
	}
	return ""
}

// AuthenticateToken turns a chv_ token into the actor of its principal in the
// workspace named by slug. Every failure to authenticate is Unauthenticated,
// including an unknown slug: the caller learns nothing about which part was
// wrong. Only a failure of the database is another kind: it keeps what
// postgres.Classify gives it, which the adapter answers as unavailable or
// internal (09 §9.4).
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
	// An unknown slug runs the same scoped lookup against a workspace that
	// matches no row, so timing does not tell which slugs exist (09 §9.4).
	known := ws != uuid.Nil
	if !known {
		ws = noWorkspace
	}
	now := s.clock.Now()
	var a Actor
	err = postgres.InReadTx(ctx, s.pool, ws, func(tx pgx.Tx) error {
		c, err := tokenCredential(ctx, tx, ws, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows) && !known:
			return errUnauthenticated(op, "unknown_workspace")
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
// ID token first, outside any transaction. Every failure to authenticate is
// Unauthenticated; as for AuthenticateToken, only a failure of the database
// keeps another kind.
func (s *Service) AuthenticateIdentity(ctx context.Context, slug, issuer, subject string) (Actor, error) {
	const op = "tenancy.AuthenticateIdentity"
	if checkSlug(op, slug) != nil || checkIssuer(op, "issuer", issuer) != nil || checkSubject(op, "subject", subject) != nil {
		return Actor{}, errUnauthenticated(op, "malformed")
	}
	ws, err := s.workspaceBySlug(ctx, slug)
	if err != nil {
		return Actor{}, err
	}
	if ws == uuid.Nil {
		ws = noWorkspace // the same scoped lookup, which finds nothing (09 §9.4)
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

// noWorkspace scopes the lookup of an unknown slug; no row has this workspace.
var noWorkspace = uuid.Max

// target reads the principal an operation acts on, in the actor's workspace,
// and locks it FOR SHARE (see principalForShare).
func (s *Service) target(ctx context.Context, tx pgx.Tx, op string, ws, id uuid.UUID) (Principal, error) {
	p, err := principalForShare(ctx, tx, ws, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_principal"}, err)
	}
	if err != nil {
		return Principal{}, postgres.Classify(op, err)
	}
	return p, nil
}

func checkPrincipalID(op string, id uuid.UUID) error {
	if id == uuid.Nil {
		return errs.InvalidField(op, "principal_id", "required")
	}
	return nil
}

// checkIssuer and checkSubject are the one set of rules for an OIDC identity,
// shared by LinkIdentity, AuthenticateIdentity and CreateWorkspace; field names
// the input field an error reports.
func checkIssuer(op, field, issuer string) error {
	if rule := text.Chars(issuer, MaxIssuerChars); rule != "" {
		return errs.InvalidField(op, field, rule)
	}
	if !issuerFormat.MatchString(issuer) {
		return errs.InvalidField(op, field, "https_url")
	}
	return nil
}

func checkSubject(op, field, subject string) error {
	if rule := text.Chars(subject, MaxSubjectChars); rule != "" {
		return errs.InvalidField(op, field, rule)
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
	case d%time.Second != 0:
		return errs.InvalidField(op, "expires_in", "whole_seconds")
	case d < MinTokenLifetime:
		return errs.InvalidField(op, "expires_in", "min_1_day")
	case d > MaxTokenLifetime:
		return errs.InvalidField(op, "expires_in", "max_365_days")
	}
	return nil
}
