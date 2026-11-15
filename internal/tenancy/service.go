package tenancy

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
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
type CreateWorkspaceInput struct {
	Slug                  string
	Name                  string
	FirstHumanHandle      string
	FirstHumanDisplayName string
}

// CreateWorkspaceResult is the new workspace and its first human.
type CreateWorkspaceResult struct {
	Workspace  Workspace
	FirstHuman Principal
}

// CreateWorkspace is the bootstrap operation and takes no actor; there is no
// idempotency key, the unique slug is the guard (architecture/07-cross-cutting.md §7.4).
//
// Errors: errs.Invalid for a malformed slug, name, handle or display name,
// errs.Conflict for a taken slug, errs.Unavailable when the database cannot be
// reached.
func (s *Service) CreateWorkspace(ctx context.Context, in CreateWorkspaceInput) (CreateWorkspaceResult, error) {
	const op = "tenancy.CreateWorkspace"
	if in.FirstHumanDisplayName == "" {
		in.FirstHumanDisplayName = in.FirstHumanHandle
	}
	if err := firstErr(
		checkSlug(op, in.Slug),
		checkName(op, "name", in.Name),
		checkHandle(op, in.FirstHumanHandle),
		checkName(op, "first_human_display_name", in.FirstHumanDisplayName),
	); err != nil {
		return CreateWorkspaceResult{}, err
	}

	now := s.clock.Now()
	w := Workspace{ID: s.ids.New(), Slug: in.Slug, Name: in.Name, CreatedAt: now}
	h := Principal{WorkspaceID: w.ID, ID: s.ids.New(), Kind: KindHuman, Handle: in.FirstHumanHandle,
		DisplayName: in.FirstHumanDisplayName, CreatedAt: now}
	err := postgres.InTx(ctx, s.pool, w.ID, func(tx pgx.Tx) error {
		if err := insertWorkspace(ctx, tx, w); err != nil {
			return mapWriteError(op, err)
		}
		return mapWriteError(op, insertPrincipal(ctx, tx, w.ID, h))
	})
	if err != nil {
		return CreateWorkspaceResult{}, err
	}
	return CreateWorkspaceResult{Workspace: w, FirstHuman: h}, nil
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
