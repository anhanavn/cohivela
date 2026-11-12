package tenancy_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// canary marks content; it must never appear in an error (TEST-NEG-08).
const canary = "canary-tenancy-content-5"

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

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
	if err := env.Pool.QueryRow(testCtx(t), `SELECT count(*) FROM workspaces WHERE slug = $1`, slug).Scan(&n); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	return n
}

// claimCount counts the idempotency claims of the actor's workspace: an
// assertion-only SELECT (TEST-DB-08).
func claimCount(t testing.TB, env tenancytest.Env, actor tenancy.Actor) int {
	t.Helper()
	var n int
	if err := env.Pool.QueryRow(testCtx(t), `SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1`, actor.WorkspaceID).Scan(&n); err != nil {
		t.Fatalf("count claims: %v", err)
	}
	return n
}

func TestIntegrationCreateWorkspaceCreatesTheFirstHuman(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ctx := testCtx(t)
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.in.Slug == "" {
				tt.in.Slug = env.IDs.New().String()
			}
			before := workspaceCount(t, env, tt.in.Slug)
			_, err := env.Tenancy.CreateWorkspace(testCtx(t), tt.in)
			requireKind(t, err, tt.kind, tt.field)
			if after := workspaceCount(t, env, tt.in.Slug); after != before {
				t.Errorf("workspaces with the slug = %d, want %d (nothing written)", after, before)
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
	ctx := testCtx(t)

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
			before, err := env.Tenancy.ListPrincipals(testCtx(t), human)
			if err != nil {
				t.Fatalf("list before: %v", err)
			}
			beforeClaims := claimCount(t, env, human)
			_, err = env.Tenancy.AddPrincipal(testCtx(t), tt.actor, tt.in)
			requireKind(t, err, tt.kind, tt.field)
			after, err := env.Tenancy.ListPrincipals(testCtx(t), human)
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
	ctx := testCtx(t)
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
	ctx := testCtx(t)
	p, err := env.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "retired", Kind: tenancy.KindAgent})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	// No tenancy operation disables a principal yet; TEST-DB-08 allows this UPDATE.
	if _, err := env.Pool.Exec(ctx, `UPDATE principals SET disabled_at = $3 WHERE workspace_id = $1 AND id = $2`,
		ws.ID, p.ID, env.Clock.Now()); err != nil {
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
			a, err := env.Tenancy.ResolveActor(testCtx(t), tt.slug, tt.handle)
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

// race runs a and b on separate connections from a common start barrier (TEST-CONC-04).
func race(a, b func() error) (errA, errB error) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(2)
	go func() { defer wg.Done(); <-start; errA = a() }()
	go func() { defer wg.Done(); <-start; errB = b() }()
	close(start)
	wg.Wait()
	return errA, errB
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
				_, err := env.Tenancy.CreateWorkspace(testCtx(t), tenancy.CreateWorkspaceInput{Slug: slug, Name: "N", FirstHumanHandle: handle})
				return err
			}
		}
		errA, errB := race(create("first"), create("second"))
		oneWinner(t, errA, errB, errs.Conflict, "field=slug")
		if n := workspaceCount(t, env, slug); n != 1 {
			t.Errorf("workspaces with the slug = %d, want 1", n)
		}
	})

	t.Run("principal handle", func(t *testing.T) {
		t.Parallel()
		_, human := env.Workspace(t)
		add := func(kind tenancy.Kind) func() error {
			return func() error {
				_, err := env.Tenancy.AddPrincipal(testCtx(t), human, tenancy.AddPrincipalInput{IdempotencyKey: tenancytest.NewKey(), Handle: "reviewer", Kind: kind})
				return err
			}
		}
		errA, errB := race(add(tenancy.KindAgent), add(tenancy.KindHuman))
		oneWinner(t, errA, errB, errs.Conflict, "field=handle")
		if list, err := env.Tenancy.ListPrincipals(testCtx(t), human); err != nil || len(list) != 2 {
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
		p, err := env.Tenancy.AddPrincipal(testCtx(t), human, in)
		mu.Lock()
		got = append(got, p)
		mu.Unlock()
		return err
	}
	if errA, errB := race(add, add); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0].ID != got[1].ID || !got[0].CreatedAt.Equal(got[1].CreatedAt) {
		t.Errorf("principals = %+v and %+v, want the same one", got[0], got[1])
	}

	changed := in
	changed.Kind = tenancy.KindAgent
	_, err := env.Tenancy.AddPrincipal(testCtx(t), human, changed)
	requireKind(t, err, errs.IdempotencyConflict, "")

	second := env.Principal(t, human, tenancy.KindHuman) // same key, another principal: a separate effect
	other := in
	other.Handle = "ci-bot-2"
	if p, err := env.Tenancy.AddPrincipal(testCtx(t), second, other); err != nil || p.ID == got[0].ID {
		t.Errorf("same key by another principal = (%+v, %v), want a new principal", p, err)
	}
	list, err := env.Tenancy.ListPrincipals(testCtx(t), human)
	if err != nil || len(list) != 4 {
		t.Errorf("principals = (%d, %v), want 4: first human, ci-bot, second human, ci-bot-2", len(list), err)
	}
}
