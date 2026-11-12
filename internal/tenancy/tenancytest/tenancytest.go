// Package tenancytest creates workspaces and principals for database tests
// through tenancy's service, never with raw SQL (TEST-DB-05, TEST-DB-08).
package tenancytest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/clock/clocktest"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Env is what a database test needs: the application-role pool, the clock and
// generator to inject into services, and a tenancy service built from them.
type Env struct {
	Pool    *pgxpool.Pool
	Clock   clock.Clock
	IDs     ids.Generator
	Tenancy *tenancy.Service
}

// NewEnv connects as the application role (postgrestest.URL), uses a stepping
// clock (TEST-GEN-08) and the production UUIDv7 generator, because the shared test database is never
// truncated (TEST-DB-07). It skips or fails like postgrestest.URL.
func NewEnv(t testing.TB) Env {
	t.Helper()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	env := Env{Pool: pool, Clock: clocktest.NewStepping(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Millisecond), IDs: ids.UUIDv7{}}
	env.Tenancy = tenancy.NewService(pool, env.Clock, env.IDs)
	return env
}

// Workspace creates a fresh workspace whose slug and first human's handle are
// full fresh UUID strings, and returns it with that human as the actor.
func (e Env) Workspace(t testing.TB) (tenancy.Workspace, tenancy.Actor) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := e.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{
		Slug: e.IDs.New().String(), Name: "Test workspace", FirstHumanHandle: e.IDs.New().String(),
	})
	if err != nil {
		t.Fatalf("create test workspace: %v", err)
	}
	return res.Workspace, ActorOf(res.FirstHuman)
}

// Principal adds a principal of kind to the workspace of human, with a fresh
// handle, and returns it as an actor.
func (e Env) Principal(t testing.TB, human tenancy.Actor, kind tenancy.Kind) tenancy.Actor {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := e.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{IdempotencyKey: NewKey(), Handle: e.IDs.New().String(), Kind: kind})
	if err != nil {
		t.Fatalf("add test principal: %v", err)
	}
	return ActorOf(p)
}

// ActorOf returns the actor for principal p.
func ActorOf(p tenancy.Principal) tenancy.Actor {
	return tenancy.Actor{WorkspaceID: p.WorkspaceID, PrincipalID: p.ID, Kind: p.Kind}
}

// NewKey returns a fresh idempotency key for one test call.
func NewKey() string { return uuid.NewString() }
