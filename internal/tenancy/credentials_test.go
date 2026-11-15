package tenancy_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/clock/clocktest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

const issuer = "https://idp.example.com"

type creds struct {
	env                          tenancytest.Env
	ws                           tenancy.Workspace
	human, other, agent, service tenancy.Actor
	foreign                      tenancy.Actor // a human of another workspace
}

func newCreds(t testing.TB) creds {
	t.Helper()
	env := tenancytest.NewEnv(t)
	ws, human := env.Workspace(t)
	_, foreign := env.Workspace(t)
	return creds{env: env, ws: ws, human: human, other: env.Principal(t, human, tenancy.KindHuman),
		agent: env.Principal(t, human, tenancy.KindAgent), service: env.Principal(t, human, tenancy.KindService), foreign: foreign}
}

func (c creds) handle(t testing.TB, a tenancy.Actor) string {
	t.Helper()
	ps, err := c.env.Tenancy.ListPrincipals(postgrestest.Context(t), c.human)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, p := range ps {
		if p.ID == a.PrincipalID {
			return p.Handle
		}
	}
	t.Fatalf("no principal %s", a.PrincipalID)
	return ""
}

func (c creds) issue(t testing.TB, holder tenancy.Actor) tenancy.IssuedToken {
	t.Helper()
	tk, err := c.env.Tenancy.IssueToken(postgrestest.Context(t), c.human, tenancy.IssueTokenInput{Handle: c.handle(t, holder),
		Label: "CI " + canary, IdempotencyKey: tenancytest.NewKey()})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return tk
}

// credentialRows sums up the credential tables and claims of the workspace (assertion-only SELECT).
func (c creds) credentialRows(t testing.TB) string {
	t.Helper()
	var ids, tokens, revs, dis, claims int
	err := postgrestest.In(c.env.Pool, c.ws.ID).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM identities WHERE workspace_id = $1), (SELECT count(*) FROM tokens WHERE workspace_id = $1),
		(SELECT count(*) FROM token_revocations WHERE workspace_id = $1), (SELECT count(*) FROM principal_disablements WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, c.ws.ID).Scan(&ids, &tokens, &revs, &dis, &claims)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	return fmt.Sprintf("identities=%d tokens=%d revocations=%d disablements=%d claims=%d", ids, tokens, revs, dis, claims)
}

func TestIntegrationIssuedTokensAuthenticateUntilRevokedOrExpired(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	if !tk.SecretShown || !strings.HasPrefix(tk.Secret, "chv_") || tk.HolderKind != tenancy.KindAgent || tk.PrincipalID != c.agent.PrincipalID ||
		tk.CreatedBy != c.human.PrincipalID || tk.ExpiresAt.Sub(tk.CreatedAt) != tenancy.DefaultTokenLife {
		t.Fatalf("issued = %+v, want a 90-day agent token with its secret shown once", tk)
	}
	a, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret)
	if err != nil || a != c.agent {
		t.Fatalf("authenticate = (%+v, %v), want the agent", a, err)
	}

	// Every failure is the same unauthenticated, with no detail.
	other := c.issue(t, c.service)
	wrong := tk.Secret[:len(tk.Secret)-1] + map[bool]string{true: "a", false: "b"}[tk.Secret[len(tk.Secret)-1] != 'a']
	for name, call := range map[string]func() error{
		"no token":        func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, ""); return err },
		"malformed token": func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, "chv_nope"); return err },
		"wrong secret":    func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, wrong); return err },
		"unknown slug": func() error {
			_, err := c.env.Tenancy.AuthenticateToken(ctx, "no-such-"+uuid.NewString(), tk.Secret)
			return err
		},
		"another workspace": func() error {
			w, _ := c.env.Workspace(t)
			_, err := c.env.Tenancy.AuthenticateToken(ctx, w.Slug, tk.Secret)
			return err
		},
		"unknown token id": func() error {
			_, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tenancy.FormatToken(uuid.Must(uuid.NewV7()), [32]byte{1}))
			return err
		},
	} {
		err := call()
		if errs.KindOf(err) != errs.Unauthenticated || err.Error() != "tenancy.AuthenticateToken: unauthenticated" {
			t.Errorf("%s: error = %v, want a bare unauthenticated", name, err)
		}
	}

	// Revocation is idempotent and stops the token; the other token still works.
	r1, err := c.env.Tenancy.RevokeToken(ctx, c.human, tk.ID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if r2, err := c.env.Tenancy.RevokeToken(ctx, c.other, tk.ID); err != nil || r2 != r1 {
		t.Errorf("second revoke = (%+v, %v), want the first revocation %+v", r2, err, r1)
	}
	if _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret); errs.KindOf(err) != errs.Unauthenticated {
		t.Errorf("revoked token: %v, want unauthenticated", err)
	}
	if a, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, other.Secret); err != nil || a != c.service {
		t.Errorf("other token = (%+v, %v), want the service", a, err)
	}

	// Expiry: a service whose clock is past expires_at refuses the token.
	later := tenancy.NewService(c.env.Pool, clocktest.NewStepping(other.ExpiresAt, time.Millisecond), c.env.IDs)
	if _, err := later.AuthenticateToken(ctx, c.ws.Slug, other.Secret); errs.KindOf(err) != errs.Unauthenticated {
		t.Errorf("expired token: %v, want unauthenticated", err)
	}
	listed, err := c.env.Tenancy.ListTokens(ctx, c.human)
	if err != nil || len(listed) != 2 || listed[0].ID != other.ID || listed[1].Revocation == nil || listed[1].Revocation.RevokedBy != c.human.PrincipalID {
		t.Errorf("list = (%+v, %v), want both tokens, newest first, the first revoked by the human", listed, err)
	}
}

func TestIntegrationIssueTokenIsIdempotentWithoutShowingTheSecretTwice(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	in := tenancy.IssueTokenInput{Handle: c.handle(t, c.agent), Label: "Bot", ExpiresIn: 30 * 24 * time.Hour, IdempotencyKey: tenancytest.NewKey()}
	var mu sync.Mutex
	var got []tenancy.IssuedToken
	call := func() error {
		tk, err := c.env.Tenancy.IssueToken(postgrestest.Context(t), c.human, in)
		mu.Lock()
		got = append(got, tk)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v)", errA, errB)
	}
	shown := 0
	for _, tk := range got {
		if tk.SecretShown {
			shown++
		}
	}
	if got[0].ID != got[1].ID || shown != 1 || (got[0].Secret == "") == (got[1].Secret == "") {
		t.Errorf("results = %+v / %+v, want one token, its secret shown exactly once", got[0], got[1])
	}
	changed := in
	changed.Label = "Other"
	if _, err := c.env.Tenancy.IssueToken(postgrestest.Context(t), c.human, changed); errs.KindOf(err) != errs.IdempotencyConflict {
		t.Errorf("same key, other label: %v, want idempotency_conflict", err)
	}
}

func TestIntegrationCredentialOperationsRefuseAndWriteNothing(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	human, agent := c.handle(t, c.human), c.handle(t, c.agent)
	key := tenancytest.NewKey
	tests := []struct {
		name   string
		call   func() error
		kind   errs.Kind
		detail string
	}{
		{"agent issues a token", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.agent, tenancy.IssueTokenInput{Handle: agent, Label: "x", IdempotencyKey: key()})
			return err
		}, errs.Forbidden, ""},
		{"service links an identity", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.service, tenancy.LinkIdentityInput{Handle: human, Issuer: issuer, Subject: "s", IdempotencyKey: key()})
			return err
		}, errs.Forbidden, ""},
		{"agent revokes", func() error { _, err := c.env.Tenancy.RevokeToken(ctx, c.agent, tk.ID); return err }, errs.Forbidden, ""},
		{"agent lists", func() error { _, err := c.env.Tenancy.ListTokens(ctx, c.agent); return err }, errs.Forbidden, ""},
		{"agent disables", func() error {
			_, err := c.env.Tenancy.DisablePrincipal(ctx, c.agent, tenancy.DisablePrincipalInput{Handle: human, Reason: "x", IdempotencyKey: key()})
			return err
		}, errs.Forbidden, ""},
		{"token for a human", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, tenancy.IssueTokenInput{Handle: human, Label: "x", IdempotencyKey: key()})
			return err
		}, errs.Invalid, "rule=agent_or_service_principal"},
		{"token for an unknown handle", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, tenancy.IssueTokenInput{Handle: "nobody", Label: "x", IdempotencyKey: key()})
			return err
		}, errs.NotFound, ""},
		{"token for a day too short", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, tenancy.IssueTokenInput{Handle: agent, Label: "x", ExpiresIn: time.Hour, IdempotencyKey: key()})
			return err
		}, errs.Invalid, "rule=min_1_day"},
		{"token for more than a year", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, tenancy.IssueTokenInput{Handle: agent, Label: "x", ExpiresIn: 366 * 24 * time.Hour, IdempotencyKey: key()})
			return err
		}, errs.Invalid, "rule=max_365_days"},
		{"identity for an agent", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, tenancy.LinkIdentityInput{Handle: agent, Issuer: issuer, Subject: "s", IdempotencyKey: key()})
			return err
		}, errs.Invalid, "rule=human_principal"},
		{"http issuer", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, tenancy.LinkIdentityInput{Handle: human, Issuer: "http://idp", Subject: "s", IdempotencyKey: key()})
			return err
		}, errs.Invalid, "field=issuer"},
		{"revoke a token of another workspace", func() error { _, err := c.env.Tenancy.RevokeToken(ctx, c.foreign, tk.ID); return err }, errs.NotFound, ""},
		{"disable without a reason", func() error {
			_, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, tenancy.DisablePrincipalInput{Handle: agent, IdempotencyKey: key()})
			return err
		}, errs.Invalid, "field=reason"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := c.credentialRows(t)
			err := tt.call()
			if errs.KindOf(err) != tt.kind || (tt.detail != "" && !strings.Contains(err.Error(), tt.detail)) {
				t.Fatalf("error = %v, want %s %s", err, tt.kind, tt.detail)
			}
			if after := c.credentialRows(t); after != before {
				t.Errorf("rows = %s, want %s", after, before)
			}
		})
	}
}

func TestIntegrationLinkIdentityAuthenticatesTheHuman(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	in := tenancy.LinkIdentityInput{Handle: c.handle(t, c.other), Issuer: issuer, Subject: "sub-" + uuid.NewString(), IdempotencyKey: tenancytest.NewKey()}
	id, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in)
	if err != nil || id.PrincipalID != c.other.PrincipalID || id.CreatedBy != c.human.PrincipalID {
		t.Fatalf("link = (%+v, %v)", id, err)
	}
	if replay, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in); err != nil || replay != id {
		t.Errorf("replay = (%+v, %v), want %+v", replay, err, id)
	}
	if a, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, issuer, in.Subject); err != nil || a != c.other {
		t.Errorf("authenticate = (%+v, %v), want the linked human", a, err)
	}
	again := in
	again.IdempotencyKey = tenancytest.NewKey()
	if _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, again); errs.KindOf(err) != errs.Conflict {
		t.Errorf("link the same identity again: %v, want conflict", err)
	}
	second := in
	second.Subject, second.IdempotencyKey = "other-"+uuid.NewString(), tenancytest.NewKey()
	if _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, second); errs.KindOf(err) != errs.Conflict || !strings.Contains(err.Error(), "principal_has_identity_of_issuer") {
		t.Errorf("a second identity of the issuer: %v, want conflict", err)
	}
	for name, call := range map[string]func() error{
		"unknown subject": func() error {
			_, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, issuer, "nobody")
			return err
		},
		"other issuer": func() error {
			_, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, "https://other.example.com", in.Subject)
			return err
		},
		"other workspace": func() error {
			w, _ := c.env.Workspace(t)
			_, err := c.env.Tenancy.AuthenticateIdentity(ctx, w.Slug, issuer, in.Subject)
			return err
		},
	} {
		if err := call(); errs.KindOf(err) != errs.Unauthenticated {
			t.Errorf("%s: %v, want unauthenticated", name, err)
		}
	}
}

func TestIntegrationDisablePrincipalStopsItEverywhere(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	in := tenancy.DisablePrincipalInput{Handle: c.handle(t, c.agent), Reason: "Rotated " + canary, IdempotencyKey: tenancytest.NewKey()}
	p, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, in)
	if err != nil || p.DisabledAt == nil {
		t.Fatalf("disable = (%+v, %v)", p, err)
	}
	if replay, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, in); err != nil || replay.ID != p.ID {
		t.Errorf("replay = (%+v, %v)", replay, err)
	}
	again := in
	again.IdempotencyKey = tenancytest.NewKey()
	if _, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, again); errs.KindOf(err) != errs.Conflict || !strings.Contains(err.Error(), "already_disabled") {
		t.Errorf("disable twice: %v, want conflict", err)
	}
	if _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret); errs.KindOf(err) != errs.Unauthenticated {
		t.Errorf("token of a disabled agent: %v, want unauthenticated", err)
	}
	if _, err := c.env.Tenancy.ResolveActor(ctx, c.ws.Slug, in.Handle); errs.KindOf(err) != errs.NotFound {
		t.Errorf("local resolution of a disabled agent: %v, want not_found", err)
	}
	if _, err := c.env.Tenancy.IssueToken(ctx, c.human, tenancy.IssueTokenInput{Handle: in.Handle, Label: "x", IdempotencyKey: tenancytest.NewKey()}); errs.KindOf(err) != errs.Invalid {
		t.Errorf("token for a disabled agent: %v, want invalid", err)
	}
}

// TestIntegrationTheLastActiveHumanStays races two humans disabling each
// other (TEST-CONC-01): one wins, and the workspace keeps an active human.
func TestIntegrationTheLastActiveHumanStays(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	disable := func(actor, target tenancy.Actor) func() error {
		return func() error {
			_, err := c.env.Tenancy.DisablePrincipal(postgrestest.Context(t), actor, tenancy.DisablePrincipalInput{Handle: c.handle(t, target),
				Reason: "Leaving", IdempotencyKey: tenancytest.NewKey()})
			return err
		}
	}
	errA, errB := postgrestest.Race(disable(c.human, c.other), disable(c.other, c.human))
	if (errA == nil) == (errB == nil) {
		t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
	}
	if errA == nil {
		errA = errB
	}
	if errs.KindOf(errA) != errs.Conflict || !strings.Contains(errA.Error(), "last_active_human") && !strings.Contains(errA.Error(), "no_active_principal") {
		t.Errorf("loser: %v, want conflict last_active_human", errA)
	}
	ps, err := c.env.Tenancy.ListPrincipals(postgrestest.Context(t), c.agent)
	active := 0
	for _, p := range ps {
		if p.Kind == tenancy.KindHuman && p.DisabledAt == nil {
			active++
		}
	}
	if err != nil || active != 1 {
		t.Errorf("active humans = (%d, %v), want 1", active, err)
	}
	// The remaining human cannot disable themselves.
	last := c.human
	if errB == nil {
		last = c.other
	}
	if err := disable(last, last)(); errs.KindOf(err) != errs.Conflict || !strings.Contains(err.Error(), "last_active_human") {
		t.Errorf("disable the last human: %v, want conflict last_active_human", err)
	}
}

// TestIntegrationDisableWaitsForAConcurrentDisable forces the interleaving the
// active-human lock exists for (TEST-CONC-04): a test-held transaction
// disables one of two humans and stays open; the other human's disable of the
// first must wait on its FOR UPDATE, then see the first as the last active
// human. Without that lock both disables would commit and leave none.
func TestIntegrationDisableWaitsForAConcurrentDisable(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	holder, err := postgrestest.In(c.env.Pool, c.ws.ID).Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }() // no-op after the commit
	var pid int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	// A disable of c.other held open. It takes only the row lock of its UPDATE
	// (FOR NO KEY UPDATE), which the key-share locks of foreign-key checks do not
	// wait for: only DisablePrincipal's own FOR UPDATE on the active humans does.
	now := c.env.Clock.Now()
	if _, err := holder.Exec(ctx, `INSERT INTO principal_disablements (workspace_id, principal_id, reason, disabled_by, disabled_at) VALUES ($1, $2, 'Leaving', $3, $4)`,
		c.ws.ID, c.other.PrincipalID, c.human.PrincipalID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `UPDATE principals SET disabled_at = $3 WHERE workspace_id = $1 AND id = $2`, c.ws.ID, c.other.PrincipalID, now); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.env.Tenancy.DisablePrincipal(ctx, c.other, tenancy.DisablePrincipalInput{Handle: c.handle(t, c.human), Reason: "Leaving", IdempotencyKey: tenancytest.NewKey()})
		done <- err
	}()
	for blocked := 0; blocked == 0; {
		select {
		case err := <-done:
			t.Fatalf("disable finished (%v) while the other disable held the active humans, want it to wait", err)
		default:
		}
		if err := c.env.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	// The waiting call was made by c.other, who is now disabled; either way no human may be left without a peer.
	if err := <-done; errs.KindOf(err) != errs.Conflict || !strings.Contains(err.Error(), "last_active_human") {
		t.Errorf("waiting disable: %v, want conflict last_active_human", err)
	}
}
