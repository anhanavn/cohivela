// Package tenancy owns workspaces and principals and the kind-based authority
// checks every module relies on (architecture/03-domain-model.md §3.1).
package tenancy

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Kind is the kind of a principal. It is the first and coarsest authority
// check: only humans decide and validate.
type Kind string

// The principal kinds.
const (
	KindHuman   Kind = "human"
	KindAgent   Kind = "agent"
	KindService Kind = "service"
)

// Valid reports whether k is one of the defined kinds.
func (k Kind) Valid() bool {
	switch k {
	case KindHuman, KindAgent, KindService:
		return true
	}
	return false
}

// Workspace is the tenant: every other record belongs to exactly one.
type Workspace struct {
	ID        uuid.UUID
	Slug      string
	Name      string
	CreatedAt time.Time
}

// Principal is someone or something that acts in one workspace.
type Principal struct {
	WorkspaceID uuid.UUID
	ID          uuid.UUID
	Kind        Kind
	Handle      string
	DisplayName string
	DisabledAt  *time.Time // nil while the principal may act
	CreatedAt   time.Time
}

// Actor is the principal performing the current operation. Adapters obtain it
// from Service.ResolveActor and pass it explicitly to every service call; a
// service never reads identity from anywhere else (GO-API-02).
type Actor struct {
	WorkspaceID uuid.UUID
	PrincipalID uuid.UUID
	Kind        Kind
}

// IsHuman reports whether the actor is a human principal.
func (a Actor) IsHuman() bool { return a.Kind == KindHuman }

// RequireKind returns errs.Forbidden unless the actor's kind is one of kinds.
// It is the first authority check of every mutation (architecture/03-domain-model.md §3.7).
func RequireKind(op string, actor Actor, kinds ...Kind) error {
	if slices.Contains(kinds, actor.Kind) {
		return nil
	}
	return errs.E(errs.Forbidden, op, map[string]string{"actor_kind": string(actor.Kind), "rule": "kind_not_allowed"}, nil)
}
