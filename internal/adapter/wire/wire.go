// Package wire holds the JSON documents adapters print: one struct per
// document with explicit snake_case tags and a "schema" field, built from
// domain values, so refactoring a domain type never changes the public shape
// (GO-CLI-04, architecture/06-interfaces.md §6.5). Hashes are lowercase hex.
package wire

import (
	"encoding/hex"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Hex encodes a 32-byte hash as lowercase hex.
func Hex(h [32]byte) string { return hex.EncodeToString(h[:]) }

// Error is cohivela.error.v1.
type Error struct {
	Schema string    `json:"schema"`
	Error  ErrorBody `json:"error"`
}

// ErrorBody is the error inside Error.
type ErrorBody struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details"`
}

// NewError renders an error kind, message and details.
func NewError(code, message string, details map[string]string) Error {
	if details == nil {
		details = map[string]string{}
	}
	return Error{Schema: "cohivela.error.v1", Error: ErrorBody{Code: code, Message: message, Details: details}}
}

// FromErr renders an errs.Error: Op and Detail only, never the cause (GO-ERR-06).
func FromErr(e *errs.Error) Error { return NewError(string(e.Kind), e.Message(), e.Detail) }

// Principal is a principal inside a document.
type Principal struct {
	ID          uuid.UUID  `json:"id"`
	Kind        string     `json:"kind"`
	Handle      string     `json:"handle"`
	DisplayName string     `json:"display_name"`
	DisabledAt  *time.Time `json:"disabled_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

func principal(p tenancy.Principal) Principal {
	return Principal{ID: p.ID, Kind: string(p.Kind), Handle: p.Handle, DisplayName: p.DisplayName, DisabledAt: p.DisabledAt, CreatedAt: p.CreatedAt}
}

// Me is cohivela.me.v1: the authenticated actor, the answer of GET /me.
type Me struct {
	Schema      string    `json:"schema"`
	WorkspaceID uuid.UUID `json:"workspace_id"`
	Workspace   string    `json:"workspace"` // the slug the request named
	Principal   Principal `json:"principal"`
}

// NewMe renders principal p as the actor of workspace slug.
func NewMe(slug string, p tenancy.Principal) Me {
	return Me{Schema: "cohivela.me.v1", WorkspaceID: p.WorkspaceID, Workspace: slug, Principal: principal(p)}
}

// WorkspaceCreated is cohivela.workspace.v1. FirstHumanIdentity is present only
// when workspace create linked an OIDC identity to the first human.
type WorkspaceCreated struct {
	Schema             string              `json:"schema"`
	ID                 uuid.UUID           `json:"id"`
	Slug               string              `json:"slug"`
	Name               string              `json:"name"`
	CreatedAt          time.Time           `json:"created_at"`
	FirstHuman         Principal           `json:"first_human"`
	FirstHumanIdentity *FirstHumanIdentity `json:"first_human_identity,omitempty"`
}

// FirstHumanIdentity is the OIDC identity of the first human of a new workspace.
type FirstHumanIdentity struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// NewWorkspaceCreated renders the result of workspace create.
func NewWorkspaceCreated(r tenancy.CreateWorkspaceResult) WorkspaceCreated {
	w := r.Workspace
	doc := WorkspaceCreated{Schema: "cohivela.workspace.v1", ID: w.ID, Slug: w.Slug, Name: w.Name, CreatedAt: w.CreatedAt, FirstHuman: principal(r.FirstHuman)}
	if i := r.FirstHumanIdentity; i != nil {
		doc.FirstHumanIdentity = &FirstHumanIdentity{Issuer: i.Issuer, Subject: i.Subject}
	}
	return doc
}

// PrincipalDoc is cohivela.principal.v1.
type PrincipalDoc struct {
	Schema         string `json:"schema"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Principal
}

// NewPrincipal renders one principal; key is the idempotency key used.
func NewPrincipal(p tenancy.Principal, key string) PrincipalDoc {
	return PrincipalDoc{Schema: "cohivela.principal.v1", IdempotencyKey: key, Principal: principal(p)}
}

// Principals is cohivela.principals.v1.
type Principals struct {
	Schema     string      `json:"schema"`
	Principals []Principal `json:"principals"`
}

// NewPrincipals renders a principal list.
func NewPrincipals(ps []tenancy.Principal) Principals {
	out := Principals{Schema: "cohivela.principals.v1", Principals: []Principal{}}
	for _, p := range ps {
		out.Principals = append(out.Principals, principal(p))
	}
	return out
}

// Task is cohivela.task.v1.
type Task struct {
	Schema         string     `json:"schema"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	ID             uuid.UUID  `json:"id"`
	Title          string     `json:"title"`
	Objective      string     `json:"objective"`
	Kind           string     `json:"kind"`
	State          string     `json:"state"`
	OwnerID        uuid.UUID  `json:"owner_id"`
	AssigneeID     *uuid.UUID `json:"assignee_id"`
	Revision       int64      `json:"revision"`
	CreatedBy      uuid.UUID  `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// NewTask renders a task; key is the idempotency key used, if any.
func NewTask(t task.Task, key string) Task {
	return Task{Schema: "cohivela.task.v1", IdempotencyKey: key, ID: t.ID, Title: t.Title, Objective: t.Objective, Kind: string(t.Kind),
		State: string(t.State), OwnerID: t.OwnerID, AssigneeID: t.AssigneeID, Revision: t.Revision, CreatedBy: t.CreatedBy,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
}

// Done is cohivela.done.v1, for commands whose result is only that they happened.
type Done struct {
	Schema         string `json:"schema"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// NewDone renders a result without data.
func NewDone(key string) Done { return Done{Schema: "cohivela.done.v1", IdempotencyKey: key} }

// Identity is cohivela.identity.v1.
type Identity struct {
	Schema         string    `json:"schema"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	PrincipalID    uuid.UUID `json:"principal_id"`
	Issuer         string    `json:"issuer"`
	Subject        string    `json:"subject"`
	CreatedBy      uuid.UUID `json:"created_by"`
	CreatedAt      time.Time `json:"created_at"`
}

// NewIdentity renders a linked identity.
func NewIdentity(i tenancy.Identity, key string) Identity {
	return Identity{Schema: "cohivela.identity.v1", IdempotencyKey: key, PrincipalID: i.PrincipalID, Issuer: i.Issuer, Subject: i.Subject,
		CreatedBy: i.CreatedBy, CreatedAt: i.CreatedAt}
}

// Revocation is a token's revocation.
type Revocation struct {
	TokenID   uuid.UUID `json:"token_id"`
	RevokedBy uuid.UUID `json:"revoked_by"`
	RevokedAt time.Time `json:"revoked_at"`
}

// TokenInfo is a token without its secret.
type TokenInfo struct {
	ID          uuid.UUID   `json:"id"`
	PrincipalID uuid.UUID   `json:"principal_id"`
	HolderKind  string      `json:"holder_kind"`
	Label       string      `json:"label"`
	CreatedBy   uuid.UUID   `json:"created_by"`
	CreatedAt   time.Time   `json:"created_at"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Revocation  *Revocation `json:"revocation"`
}

func tokenInfo(t tenancy.Token) TokenInfo {
	out := TokenInfo{ID: t.ID, PrincipalID: t.PrincipalID, HolderKind: string(t.HolderKind), Label: t.Label, CreatedBy: t.CreatedBy,
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt}
	if r := t.Revocation; r != nil {
		out.Revocation = &Revocation{TokenID: r.TokenID, RevokedBy: r.RevokedBy, RevokedAt: r.RevokedAt}
	}
	return out
}

// IssuedToken is cohivela.token.v1: the secret is present only the first
// time, with secret_shown true.
type IssuedToken struct {
	Schema         string `json:"schema"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	TokenInfo
	Secret      string `json:"secret,omitempty"`
	SecretShown bool   `json:"secret_shown"`
}

// NewIssuedToken renders an issued token.
func NewIssuedToken(t tenancy.IssuedToken, key string) IssuedToken {
	return IssuedToken{Schema: "cohivela.token.v1", IdempotencyKey: key, TokenInfo: tokenInfo(t.Token), Secret: t.Secret, SecretShown: t.SecretShown}
}

// Tokens is cohivela.tokens.v1.
type Tokens struct {
	Schema string      `json:"schema"`
	Tokens []TokenInfo `json:"tokens"`
}

// NewTokens renders a token list.
func NewTokens(ts []tenancy.Token) Tokens {
	out := Tokens{Schema: "cohivela.tokens.v1", Tokens: []TokenInfo{}}
	for _, t := range ts {
		out.Tokens = append(out.Tokens, tokenInfo(t))
	}
	return out
}

// RevocationDoc is cohivela.token.revocation.v1.
type RevocationDoc struct {
	Schema string `json:"schema"`
	Revocation
}

// NewRevocation renders a revocation.
func NewRevocation(r tenancy.Revocation) RevocationDoc {
	return RevocationDoc{Schema: "cohivela.token.revocation.v1", Revocation: Revocation{TokenID: r.TokenID, RevokedBy: r.RevokedBy, RevokedAt: r.RevokedAt}}
}
