package tenancy_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// canary marks content; it must never appear in an error (TEST-NEG-08).
const canary = "canary-tenancy-content-5"

// hostileIssuers are issuers every operation that takes one must refuse before it
// writes anything: an "https://" URL with one character that is not printable
// ASCII (09 §9.3). A vertical tab passed the service's former pattern (\S) and
// failed at the insert; the Unicode spaces and line separators pass it too, and
// whether PostgreSQL's \s refuses them depends on the database's locale.
var hostileIssuers = func() []struct{ name, issuer string } {
	var out []struct{ name, issuer string }
	for _, c := range []struct{ name, char string }{
		{"tab", "\t"}, {"newline", "\n"}, {"vertical tab", "\v"}, {"form feed", "\f"}, {"carriage return", "\r"},
		{"space", " "}, {"NEL", "\u0085"}, {"non-breaking space", "\u00a0"}, {"line separator", "\u2028"},
		{"ideographic space", "\u3000"}, {"DEL", "\x7f"}, {"accented letter", "\u00e9"}, {"CJK character", "\u65e5"},
	} {
		out = append(out, struct{ name, issuer string }{c.name, "https://idp.example.com/a" + c.char + "b/" + canary})
	}
	return out
}()

// requireKind fails unless err has the kind and, when field is not "", that field in Detail.
func requireKind(t testing.TB, err error, kind errs.Kind, field string) {
	t.Helper()
	if errs.KindOf(err) != kind {
		t.Fatalf("error = %v, want kind %q", err, kind)
	}
	if field != "" && !strings.Contains(err.Error(), "field="+field) {
		t.Errorf("error = %v, want field=%s", err, field)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error = %v leaks content", err)
	}
}

// workspaceCount counts workspaces with slug: an assertion-only SELECT (TEST-DB-08).
func workspaceCount(t testing.TB, env tenancytest.Env, slug string) int {
	t.Helper()
	var n int
	if err := env.Pool.QueryRow(postgrestest.Context(t), `SELECT count(*) FROM workspaces WHERE slug = $1`, slug).Scan(&n); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	return n
}

// claimCount counts the idempotency claims of the actor's workspace: an
// assertion-only SELECT (TEST-DB-08).
func claimCount(t testing.TB, env tenancytest.Env, actor tenancy.Actor) int {
	t.Helper()
	var n int
	if err := postgrestest.In(env.Pool, actor.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1`, actor.WorkspaceID).Scan(&n); err != nil {
		t.Fatalf("count claims: %v", err)
	}
	return n
}

func TestIntegrationCreateWorkspaceCreatesTheFirstHuman(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ctx := postgrestest.Context(t)
	slug := env.IDs.New().String()

	res, err := env.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: slug, Name: "Payments", FirstHumanHandle: "lead"})
	if err != nil {
		t.Fatalf("CreateWorkspace = %v", err)
	}
	if res.Workspace.Slug != slug || res.Workspace.ID == uuid.Nil || res.FirstHuman.WorkspaceID != res.Workspace.ID {
		t.Errorf("result = %+v, want the new workspace and its human", res)
	}
	if res.FirstHuman.Kind != tenancy.KindHuman || res.FirstHuman.DisplayName != "lead" {
		t.Errorf("first human = %+v, want a human whose display name defaults to the handle", res.FirstHuman)
	}

	actor, err := env.Tenancy.ResolveActor(ctx, slug, "lead")
	if err != nil || actor != tenancytest.ActorOf(res.FirstHuman) || !actor.IsHuman() {
		t.Fatalf("ResolveActor = (%+v, %v), want the first human", actor, err)
	}
	list, err := env.Tenancy.ListPrincipals(ctx, actor)
	if err != nil || len(list) != 1 || list[0].ID != res.FirstHuman.ID || !list[0].CreatedAt.Equal(res.FirstHuman.CreatedAt) {
		t.Errorf("ListPrincipals = (%+v, %v), want exactly the first human as stored", list, err)
	}
}

func TestIntegrationCreateWorkspaceRejectsBadInputAndWritesNothing(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	taken, _ := env.Workspace(t)
	long := strings.Repeat("é", 201)
	tests := []struct {
		name  string
		in    tenancy.CreateWorkspaceInput
		kind  errs.Kind
		field string
	}{
		{"slug too short", tenancy.CreateWorkspaceInput{Slug: "ab", Name: "N", FirstHumanHandle: "lead"}, errs.Invalid, "slug"},
		{"slug with upper case", tenancy.CreateWorkspaceInput{Slug: "Team-" + canary, Name: "N", FirstHumanHandle: "lead"}, errs.Invalid, "slug"},
		{"empty name", tenancy.CreateWorkspaceInput{Name: "", FirstHumanHandle: "lead"}, errs.Invalid, "name"},
		{"name over 200 characters", tenancy.CreateWorkspaceInput{Name: canary + long, FirstHumanHandle: "lead"}, errs.Invalid, "name"},
		{"name with NUL", tenancy.CreateWorkspaceInput{Name: canary + "\x00", FirstHumanHandle: "lead"}, errs.Invalid, "name"},
		{"bad handle", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "-" + canary}, errs.Invalid, "handle"},
		{"display name over 200 characters", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanDisplayName: long}, errs.Invalid, "first_human_display_name"},
		{"taken slug", tenancy.CreateWorkspaceInput{Slug: taken.Slug, Name: "Other", FirstHumanHandle: "other"}, errs.Conflict, "slug"},
		{"taken slug with a first identity", tenancy.CreateWorkspaceInput{Slug: taken.Slug, Name: "Other", FirstHumanHandle: "other",
			FirstHumanIssuer: issuer, FirstHumanSubject: canary}, errs.Conflict, "slug"},
		{"issuer without a subject", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: issuer}, errs.Invalid, "first_human_subject"},
		{"subject without an issuer", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanSubject: canary}, errs.Invalid, "first_human_issuer"},
		{"issuer over plain http", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: "http://" + canary, FirstHumanSubject: "s"}, errs.Invalid, "first_human_issuer"},
		{"issuer over 2048 characters", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: "https://" + canary + strings.Repeat("a", 2048), FirstHumanSubject: "s"}, errs.Invalid, "first_human_issuer"},
		{"subject over 255 characters", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: issuer, FirstHumanSubject: canary + strings.Repeat("é", 256)}, errs.Invalid, "first_human_subject"},
		{"subject with NUL", tenancy.CreateWorkspaceInput{Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: issuer, FirstHumanSubject: canary + "\x00"}, errs.Invalid, "first_human_subject"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.in.Slug == "" {
				tt.in.Slug = env.IDs.New().String()
			}
			before := workspaceCount(t, env, tt.in.Slug)
			_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tt.in)
			requireKind(t, err, tt.kind, tt.field)
			if after := workspaceCount(t, env, tt.in.Slug); after != before {
				t.Errorf("workspaces with the slug = %d, want %d (nothing written)", after, before)
			}
		})
	}
}

// identityRow reads the stored identity of a workspace: an assertion-only SELECT (TEST-DB-08).
func identityRow(t testing.TB, env tenancytest.Env, ws uuid.UUID, issuer, subject string) (principal, createdBy uuid.UUID, createdAt time.Time, found bool) {
	t.Helper()
	err := postgrestest.In(env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT principal_id, created_by, created_at FROM identities
		WHERE workspace_id = $1 AND issuer = $2 AND subject = $3`, ws, issuer, subject).Scan(&principal, &createdBy, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, uuid.Nil, time.Time{}, false
	}
	if err != nil {
		t.Fatalf("read identity: %v", err)
	}
	return principal, createdBy, createdAt, true
}

func identityCount(t testing.TB, env tenancytest.Env, ws uuid.UUID) int {
	t.Helper()
	var n int
	if err := postgrestest.In(env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM identities WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	return n
}

func TestIntegrationCreateWorkspaceLinksTheFirstHumanIdentity(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ctx := postgrestest.Context(t)
	slug := env.IDs.New().String()
	subject := strings.Repeat("é", tenancy.MaxSubjectChars) // the longest allowed, in multi-byte characters

	res, err := env.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: slug, Name: "Payments", FirstHumanHandle: "lead",
		FirstHumanIssuer: issuer, FirstHumanSubject: subject})
	if err != nil {
		t.Fatalf("CreateWorkspace = %v", err)
	}
	id := res.FirstHumanIdentity
	if id == nil || id.WorkspaceID != res.Workspace.ID || id.PrincipalID != res.FirstHuman.ID || id.Issuer != issuer || id.Subject != subject {
		t.Fatalf("FirstHumanIdentity = %+v, want (%s, subject) linked to the first human", id, issuer)
	}
	// Nobody else exists to create it: the first human is its creator.
	if id.CreatedBy != res.FirstHuman.ID || !id.CreatedAt.Equal(res.Workspace.CreatedAt) {
		t.Errorf("identity creator and time = (%s, %v), want the first human and the workspace's creation time", id.CreatedBy, id.CreatedAt)
	}
	principal, createdBy, createdAt, found := identityRow(t, env, res.Workspace.ID, issuer, subject)
	if !found || principal != res.FirstHuman.ID || createdBy != res.FirstHuman.ID || !createdAt.Equal(id.CreatedAt) {
		t.Errorf("stored identity = (%s, %s, %v, %t), want the result as stored", principal, createdBy, createdAt, found)
	}
	if n := identityCount(t, env, res.Workspace.ID); n != 1 {
		t.Errorf("identities in the workspace = %d, want 1", n)
	}

	// The person can log in at once: the identity resolves to the first human, as an active human.
	actor, err := env.Tenancy.AuthenticateIdentity(ctx, slug, issuer, subject)
	if err != nil || actor != tenancytest.ActorOf(res.FirstHuman) || !actor.IsHuman() {
		t.Fatalf("AuthenticateIdentity = (%+v, %v), want the first human", actor, err)
	}
	if _, err := env.Tenancy.AuthenticateIdentity(ctx, slug, issuer, "someone-else"); errs.KindOf(err) != errs.Unauthenticated {
		t.Errorf("AuthenticateIdentity(another subject) = %v, want unauthenticated", err)
	}

	// An identity belongs to its workspace: the same (issuer, subject) can be the first human of another.
	other, err := env.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: env.IDs.New().String(), Name: "Other", FirstHumanHandle: "owner",
		FirstHumanIssuer: issuer, FirstHumanSubject: subject})
	if err != nil {
		t.Fatalf("CreateWorkspace with the same identity in another workspace = %v, want nil", err)
	}
	if a, err := env.Tenancy.AuthenticateIdentity(ctx, other.Workspace.Slug, issuer, subject); err != nil || a != tenancytest.ActorOf(other.FirstHuman) {
		t.Errorf("AuthenticateIdentity in the other workspace = (%+v, %v), want its own first human", a, err)
	}
	if a, err := env.Tenancy.AuthenticateIdentity(ctx, slug, issuer, subject); err != nil || a != tenancytest.ActorOf(res.FirstHuman) {
		t.Errorf("AuthenticateIdentity in the first workspace = (%+v, %v), want still its first human", a, err)
	}
}

func TestIntegrationCreateWorkspaceWithoutAnIdentityLinksNone(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	res, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: env.IDs.New().String(), Name: "N", FirstHumanHandle: "lead"})
	if err != nil || res.FirstHumanIdentity != nil {
		t.Fatalf("CreateWorkspace = (%+v, %v), want no identity in the result", res, err)
	}
	if n := identityCount(t, env, res.Workspace.ID); n != 0 {
		t.Errorf("identities in the workspace = %d, want 0", n)
	}
}

// repeatingIDs wraps the production generator so that its call number call
// returns id instead of a fresh ID, and every other call a fresh one. A rollback
// test uses it with an ID the test itself created in its own workspace, to force
// a key violation after earlier writes of the same transaction (TEST-DB-07).
type repeatingIDs struct {
	ids.Generator
	call int32 // the 1-based call that returns id
	id   uuid.UUID
	n    atomic.Int32
}

func (g *repeatingIDs) New() uuid.UUID {
	if g.n.Add(1) == g.call {
		return g.id
	}
	return g.Generator.New()
}

// The workspace row is written before the first human, so a failure of a later
// insert must take the workspace with it. The failure is forced with a generator
// that gives the first human the ID of a principal this test created in its own
// workspace (TEST-DB-07): principals_pkey is on the ID alone, so the insert of
// the new workspace's first human collides with it after the workspace row is in.
func TestIntegrationCreateWorkspaceRollsBackWhenThePrincipalInsertFails(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	_, existing := env.Workspace(t)
	// CreateWorkspace takes the workspace's ID first and the first human's second.
	replaying := tenancy.NewService(env.Pool, env.Clock, &repeatingIDs{Generator: env.IDs, call: 2, id: existing.PrincipalID})
	slug := env.IDs.New().String()
	in := tenancy.CreateWorkspaceInput{Slug: slug, Name: "N", FirstHumanHandle: "lead", FirstHumanIssuer: issuer, FirstHumanSubject: canary}
	_, err := replaying.CreateWorkspace(postgrestest.Context(t), in)
	requireKind(t, err, errs.Conflict, "")
	if !strings.Contains(err.Error(), "constraint=principals_pkey") {
		t.Fatalf("error = %v, want the insert of the first human to be what failed (principals_pkey)", err)
	}
	if n := workspaceCount(t, env, slug); n != 0 {
		t.Errorf("workspaces with the slug = %d, want 0: the workspace rolls back with the first human", n)
	}
	// The slug and the handle are free again.
	if _, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), in); err != nil {
		t.Errorf("CreateWorkspace with the same slug after the rollback = %v, want nil", err)
	}
}

// A first-human issuer the service accepts must not fail at the insert, where
// the whole creation would roll back: the service refuses every value that is
// not printable ASCII first, so nothing is written (09 §9.3).
func TestIntegrationCreateWorkspaceRefusesAnIssuerThatIsNotPrintableASCII(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	for _, bad := range hostileIssuers {
		t.Run(bad.name, func(t *testing.T) {
			t.Parallel()
			slug := env.IDs.New().String()
			_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: slug, Name: "N", FirstHumanHandle: "lead",
				FirstHumanIssuer: bad.issuer, FirstHumanSubject: "s"})
			requireKind(t, err, errs.Invalid, "first_human_issuer")
			if !strings.Contains(err.Error(), "rule=https_url") {
				t.Errorf("error = %v, want rule=https_url", err)
			}
			if n := workspaceCount(t, env, slug); n != 0 {
				t.Errorf("workspaces with the slug = %d, want 0", n)
			}
		})
	}
}

func TestIntegrationAddPrincipal(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, otherHuman := env.Workspace(t)
	agent := env.Principal(t, human, tenancy.KindAgent)
	service := env.Principal(t, human, tenancy.KindService)
	ctx := postgrestest.Context(t)

	p, err := env.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "claude.code-1", DisplayName: "Claude", Kind: tenancy.KindAgent})
	if err != nil || p.WorkspaceID != human.WorkspaceID || p.Kind != tenancy.KindAgent || p.DisplayName != "Claude" {
		t.Fatalf("AddPrincipal = (%+v, %v), want an agent in the actor's workspace", p, err)
	}
	if _, err := env.Tenancy.AddPrincipal(ctx, otherHuman, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "claude.code-1", Kind: tenancy.KindAgent}); err != nil {
		t.Errorf("same handle in another workspace = %v, want nil", err)
	}

	tests := []struct {
		name  string
		actor tenancy.Actor
		in    tenancy.AddPrincipalInput
		kind  errs.Kind
		field string
	}{
		{"unknown kind", human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "x1", Kind: "robot"}, errs.Invalid, "kind"},
		{"bad handle", human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "Bad " + canary, Kind: tenancy.KindHuman}, errs.Invalid, "handle"},
		{"display name too long", human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "x2", DisplayName: canary + strings.Repeat("a", 200), Kind: tenancy.KindHuman}, errs.Invalid, "display_name"},
		{"taken handle", human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "claude.code-1", Kind: tenancy.KindHuman}, errs.Conflict, "handle"},
		{"agent may not add principals", agent, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "x3", Kind: tenancy.KindHuman}, errs.Forbidden, ""},
		{"service may not add principals", service, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "x4", Kind: tenancy.KindAgent}, errs.Forbidden, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := env.Tenancy.ListPrincipals(postgrestest.Context(t), human)
			if err != nil {
				t.Fatalf("list before: %v", err)
			}
			beforeClaims := claimCount(t, env, human)
			_, err = env.Tenancy.AddPrincipal(postgrestest.Context(t), tt.actor, tt.in)
			requireKind(t, err, tt.kind, tt.field)
			after, err := env.Tenancy.ListPrincipals(postgrestest.Context(t), human)
			if err != nil {
				t.Fatalf("list after: %v", err)
			}
			if len(after) != len(before) {
				t.Errorf("principals = %d, want %d (nothing written)", len(after), len(before))
			}
			if claims := claimCount(t, env, human); claims != beforeClaims {
				t.Errorf("idempotency claims = %d, want %d: the key stays unclaimed", claims, beforeClaims)
			}
		})
	}
}

func TestIntegrationPrincipalsAreScopedToTheActorsWorkspace(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ws, human := env.Workspace(t)
	other, otherHuman := env.Workspace(t)
	ctx := postgrestest.Context(t)
	if _, err := env.Tenancy.AddPrincipal(ctx, otherHuman, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "only-there", Kind: tenancy.KindAgent}); err != nil {
		t.Fatalf("setup: %v", err)
	}
	b, err := env.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "b-agent", Kind: tenancy.KindAgent})
	if err != nil {
		t.Fatalf("add b-agent: %v", err)
	}
	a, err := env.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "a-agent", Kind: tenancy.KindAgent})
	if err != nil {
		t.Fatalf("add a-agent: %v", err)
	}

	list, err := env.Tenancy.ListPrincipals(ctx, human)
	// The first human's handle is a UUID string, which starts with a digit and sorts first.
	if err != nil || len(list) != 3 || list[0].ID != human.PrincipalID || list[1].ID != a.ID || list[2].ID != b.ID {
		t.Errorf("ListPrincipals = (%+v, %v), want the first human, a-agent, b-agent, all in %s", list, err, ws.Slug)
	}
	for _, p := range list {
		if p.CreatedAt.Location() != time.UTC {
			t.Errorf("CreatedAt = %v, want UTC", p.CreatedAt)
		}
	}
	_, err = env.Tenancy.PrincipalByHandle(ctx, human, "only-there")
	requireKind(t, err, errs.NotFound, "handle")
	_, err = env.Tenancy.PrincipalByHandle(ctx, human, "Bad "+canary)
	requireKind(t, err, errs.Invalid, "handle")
	if p, err := env.Tenancy.PrincipalByHandle(ctx, otherHuman, "only-there"); err != nil || p.WorkspaceID != other.ID {
		t.Errorf("PrincipalByHandle in its own workspace = (%+v, %v)", p, err)
	}
	_, err = env.Tenancy.ResolveActor(ctx, ws.Slug, "only-there")
	requireKind(t, err, errs.NotFound, "")
}

func TestIntegrationResolveActorRefusesUnknownAndDisabledPrincipals(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ws, human := env.Workspace(t)
	ctx := postgrestest.Context(t)
	p, err := env.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "retired", Kind: tenancy.KindAgent})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if _, err := env.Tenancy.DisablePrincipal(ctx, human, tenancy.DisablePrincipalInput{PrincipalID: p.ID, Reason: "Retired",
		IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("disable: %v", err)
	}

	tests := []struct {
		name, slug, handle string
		kind               errs.Kind
	}{
		{"disabled principal", ws.Slug, "retired", errs.NotFound},
		{"unknown handle", ws.Slug, "nobody", errs.NotFound},
		{"unknown workspace", env.IDs.New().String(), "retired", errs.NotFound},
		{"malformed slug", "No", "retired", errs.Invalid},
		{"malformed handle", ws.Slug, "", errs.Invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, err := env.Tenancy.ResolveActor(postgrestest.Context(t), tt.slug, tt.handle)
			requireKind(t, err, tt.kind, "")
			if a != (tenancy.Actor{}) {
				t.Errorf("actor = %+v, want none", a)
			}
			if tt.kind == errs.NotFound && !strings.Contains(err.Error(), "rule=no_active_principal") {
				t.Errorf("error = %v, want the same detail for every not-found cause", err)
			}
		})
	}
	if found, err := env.Tenancy.PrincipalByHandle(ctx, human, "retired"); err != nil || found.DisabledAt == nil {
		t.Errorf("PrincipalByHandle(disabled) = (%+v, %v), want it with DisabledAt set", found, err)
	}
}

func TestRequireKind(t *testing.T) {
	t.Parallel()
	agent := tenancy.Actor{Kind: tenancy.KindAgent}
	if err := tenancy.RequireKind("op", agent, tenancy.KindHuman, tenancy.KindAgent); err != nil {
		t.Errorf("RequireKind(agent; human, agent) = %v, want nil", err)
	}
	if err := tenancy.RequireKind("op", agent, tenancy.KindHuman); errs.KindOf(err) != errs.Forbidden {
		t.Errorf("RequireKind(agent; human) = %v, want forbidden", err)
	}
}

// oneWinner fails unless exactly one of the errors is nil and the other has kind.
func oneWinner(t testing.TB, errA, errB error, kind errs.Kind, detail string) {
	t.Helper()
	if (errA == nil) == (errB == nil) {
		t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
	}
	if errA == nil {
		errA = errB
	}
	requireKind(t, errA, kind, "")
	if !strings.Contains(errA.Error(), detail) {
		t.Errorf("loser = %v, want %s", errA, detail)
	}
}

func TestIntegrationConcurrentGuardsHaveOneWinner(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)

	t.Run("workspace slug", func(t *testing.T) {
		t.Parallel()
		slug := env.IDs.New().String()
		create := func(handle string) func() error {
			return func() error {
				_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: slug, Name: "N", FirstHumanHandle: handle})
				return err
			}
		}
		errA, errB := postgrestest.Race(create("first"), create("second"))
		oneWinner(t, errA, errB, errs.Conflict, "field=slug")
		if n := workspaceCount(t, env, slug); n != 1 {
			t.Errorf("workspaces with the slug = %d, want 1", n)
		}
	})

	// The identity is written in the same transaction as the workspace, so the
	// loser leaves none behind, and the winner's login works.
	t.Run("workspace slug with a first identity", func(t *testing.T) {
		t.Parallel()
		slug := env.IDs.New().String()
		subjects := []string{"first-" + uuid.NewString(), "second-" + uuid.NewString()}
		create := func(handle, subject string) func() error {
			return func() error {
				_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: slug, Name: "N", FirstHumanHandle: handle,
					FirstHumanIssuer: issuer, FirstHumanSubject: subject})
				return err
			}
		}
		errA, errB := postgrestest.Race(create("first", subjects[0]), create("second", subjects[1]))
		oneWinner(t, errA, errB, errs.Conflict, "field=slug")
		if n := workspaceCount(t, env, slug); n != 1 {
			t.Errorf("workspaces with the slug = %d, want 1", n)
		}
		logins := 0
		for _, subject := range subjects {
			if _, err := env.Tenancy.AuthenticateIdentity(postgrestest.Context(t), slug, issuer, subject); err == nil {
				logins++
			}
		}
		if logins != 1 {
			t.Errorf("subjects that log in to the workspace = %d, want exactly the winner's", logins)
		}
	})

	t.Run("principal handle", func(t *testing.T) {
		t.Parallel()
		_, human := env.Workspace(t)
		add := func(kind tenancy.Kind) func() error {
			return func() error {
				_, err := env.Tenancy.AddPrincipal(postgrestest.Context(t), human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "reviewer", Kind: kind})
				return err
			}
		}
		errA, errB := postgrestest.Race(add(tenancy.KindAgent), add(tenancy.KindHuman))
		oneWinner(t, errA, errB, errs.Conflict, "field=handle")
		if list, err := env.Tenancy.ListPrincipals(postgrestest.Context(t), human); err != nil || len(list) != 2 {
			t.Errorf("principals = (%d, %v), want 2 (first human and one reviewer)", len(list), err)
		}
	})
}

// TEST-CONC-03 for tenancy.add_principal.
func TestIntegrationAddPrincipalIsIdempotent(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	in := tenancy.AddPrincipalInput{Handle: "ci-bot", Kind: tenancy.KindService, IdempotencyKey: tenancytest.NewKey()}
	var mu sync.Mutex
	var got []tenancy.Principal
	add := func() error {
		p, err := env.Tenancy.AddPrincipal(postgrestest.Context(t), human, in)
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(add, add); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0].ID != got[1].ID || !got[0].CreatedAt.Equal(got[1].CreatedAt) {
		t.Errorf("principals = %+v and %+v, want the same one", got[0], got[1])
	}

	changed := in
	changed.Kind = tenancy.KindAgent
	_, err := env.Tenancy.AddPrincipal(postgrestest.Context(t), human, changed)
	requireKind(t, err, errs.IdempotencyConflict, "")

	second := env.Principal(t, human, tenancy.KindHuman) // same key, another principal: a separate effect
	other := in
	other.Handle = "ci-bot-2"
	if p, err := env.Tenancy.AddPrincipal(postgrestest.Context(t), second, other); err != nil || p.ID == got[0].ID {
		t.Errorf("same key by another principal = (%+v, %v), want a new principal", p, err)
	}
	list, err := env.Tenancy.ListPrincipals(postgrestest.Context(t), human)
	if err != nil || len(list) != 4 {
		t.Errorf("principals = (%d, %v), want 4: first human, ci-bot, second human, ci-bot-2", len(list), err)
	}
}
