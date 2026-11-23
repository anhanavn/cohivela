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
	foreignAgent                 tenancy.Actor
}

func newCreds(t testing.TB) creds {
	t.Helper()
	env := tenancytest.NewEnv(t)
	ws, human := env.Workspace(t)
	_, foreign := env.Workspace(t)
	return creds{env: env, ws: ws, human: human, other: env.Principal(t, human, tenancy.KindHuman),
		agent: env.Principal(t, human, tenancy.KindAgent), service: env.Principal(t, human, tenancy.KindService),
		foreign: foreign, foreignAgent: env.Principal(t, foreign, tenancy.KindAgent)}
}

func (c creds) issueInput(holder tenancy.Actor) tenancy.IssueTokenInput {
	return tenancy.IssueTokenInput{PrincipalID: holder.PrincipalID, Label: "CI " + canary, IdempotencyKey: tenancytest.NewKey()}
}

func (c creds) issue(t testing.TB, holder tenancy.Actor) tenancy.IssuedToken {
	t.Helper()
	tk, err := c.env.Tenancy.IssueToken(postgrestest.Context(t), c.human, c.issueInput(holder))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	return tk
}

func (c creds) linkInput(human tenancy.Actor) tenancy.LinkIdentityInput {
	return tenancy.LinkIdentityInput{PrincipalID: human.PrincipalID, Issuer: issuer, Subject: canary + "-" + uuid.NewString(), IdempotencyKey: tenancytest.NewKey()}
}

func (c creds) disableInput(target tenancy.Actor) tenancy.DisablePrincipalInput {
	return tenancy.DisablePrincipalInput{PrincipalID: target.PrincipalID, Reason: "Leaving " + canary, IdempotencyKey: tenancytest.NewKey()}
}

// rows sums up the credential tables and claims of a workspace (assertion-only SELECT).
func (c creds) rows(t testing.TB, ws uuid.UUID) string {
	t.Helper()
	var ids, tokens, revs, dis, disabled, claims int
	err := postgrestest.In(c.env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM identities WHERE workspace_id = $1), (SELECT count(*) FROM tokens WHERE workspace_id = $1),
		(SELECT count(*) FROM token_revocations WHERE workspace_id = $1), (SELECT count(*) FROM principal_disablements WHERE workspace_id = $1),
		(SELECT count(*) FROM principals WHERE workspace_id = $1 AND disabled_at IS NOT NULL),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).Scan(&ids, &tokens, &revs, &dis, &disabled, &claims)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	return fmt.Sprintf("identities=%d tokens=%d revocations=%d disablements=%d disabled=%d claims=%d", ids, tokens, revs, dis, disabled, claims)
}

// refused requires kind and detail, no content in the error (TEST-NEG-08), and
// nothing written in either workspace (TEST-NEG-04).
func (c creds) refused(t *testing.T, call func() error, kind errs.Kind, detail string) {
	t.Helper()
	mine, theirs := c.rows(t, c.ws.ID), c.rows(t, c.foreign.WorkspaceID)
	err := call()
	if errs.KindOf(err) != kind || (detail != "" && !strings.Contains(err.Error(), detail)) {
		t.Fatalf("error = %v, want %s %s", err, kind, detail)
	}
	if e, ok := err.(*errs.Error); ok {
		for _, v := range e.Detail {
			if strings.Contains(v, canary) {
				t.Errorf("detail %q leaks content", v)
			}
		}
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error %v leaks content", err)
	}
	if m, o := c.rows(t, c.ws.ID), c.rows(t, c.foreign.WorkspaceID); m != mine || o != theirs {
		t.Errorf("rows = %s / %s, want %s / %s", m, o, mine, theirs)
	}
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
	if a, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret); err != nil || a != c.agent {
		t.Fatalf("authenticate = (%+v, %v), want the agent", a, err)
	}
	// Same ID, another secret, still well formed: changing a character could
	// produce a non-canonical encoding, which is "malformed" instead.
	id, secret, _ := tenancy.ParseToken(tk.Secret)
	secret[0] ^= 1
	wrong := tenancy.FormatToken(id, secret)
	otherWS, _ := c.env.Workspace(t)
	reasons := map[string]string{"no token": "malformed", "malformed token": "malformed", "wrong secret": "wrong_secret",
		"unknown slug": "unknown_workspace", "another workspace": "unknown_token", "unknown token id": "unknown_token"}
	for name, call := range map[string]func() error{
		"no token":        func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, ""); return err },
		"malformed token": func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, "chv_nope"); return err },
		"wrong secret":    func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, wrong); return err },
		"unknown slug": func() error {
			_, err := c.env.Tenancy.AuthenticateToken(ctx, "no-such-"+uuid.NewString(), tk.Secret)
			return err
		},
		"another workspace": func() error { _, err := c.env.Tenancy.AuthenticateToken(ctx, otherWS.Slug, tk.Secret); return err },
		"unknown token id": func() error {
			_, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tenancy.FormatToken(uuid.Must(uuid.NewV7()), [32]byte{1}))
			return err
		},
	} {
		err := call()
		if errs.KindOf(err) != errs.Unauthenticated || err.Error() != "tenancy.AuthenticateToken: unauthenticated" {
			t.Errorf("%s: error = %v, want a bare unauthenticated", name, err)
		}
		if got := tenancy.FailureReason(err); got != reasons[name] {
			t.Errorf("%s: reason = %q, want %q", name, got, reasons[name])
		}
	}

	other := c.issue(t, c.service)
	r1, err := c.env.Tenancy.RevokeToken(ctx, c.human, tk.ID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if r2, err := c.env.Tenancy.RevokeToken(ctx, c.other, tk.ID); err != nil || r2 != r1 {
		t.Errorf("second revoke = (%+v, %v), want the first revocation %+v", r2, err, r1)
	}
	if _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret); errs.KindOf(err) != errs.Unauthenticated || tenancy.FailureReason(err) != "revoked" {
		t.Errorf("revoked token: %v (reason %q), want unauthenticated, revoked", err, tenancy.FailureReason(err))
	}
	if a, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, other.Secret); err != nil || a != c.service {
		t.Errorf("other token = (%+v, %v), want the service", a, err)
	}
	later := tenancy.NewService(c.env.Pool, clocktest.NewStepping(other.ExpiresAt, time.Millisecond), c.env.IDs)
	if _, err := later.AuthenticateToken(ctx, c.ws.Slug, other.Secret); errs.KindOf(err) != errs.Unauthenticated || tenancy.FailureReason(err) != "expired" {
		t.Errorf("expired token: %v (reason %q), want unauthenticated, expired", err, tenancy.FailureReason(err))
	}
	if got := tenancy.FailureReason(errs.E(errs.Invalid, "op", nil, nil)); got != "" {
		t.Errorf("FailureReason(invalid) = %q, want empty", got)
	}
	listed, err := c.env.Tenancy.ListTokens(ctx, c.human)
	if err != nil || len(listed) != 2 || listed[0].ID != other.ID || listed[1].Revocation == nil || listed[1].Revocation.RevokedBy != c.human.PrincipalID {
		t.Errorf("list = (%+v, %v), want both tokens, newest first, the first revoked by the human", listed, err)
	}
}

// TestIntegrationCredentialOperationsRefuseAndWriteNothing covers the cells
// §3.7 denies to agents and services (TEST-NEG-02), cross-workspace targets
// (TEST-NEG-01) and every other error kind (TEST-NEG-03).
func TestIntegrationCredentialOperationsRefuseAndWriteNothing(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	ops := map[string]func(actor tenancy.Actor) error{
		"issue": func(a tenancy.Actor) error {
			_, err := c.env.Tenancy.IssueToken(ctx, a, c.issueInput(c.agent))
			return err
		},
		"link": func(a tenancy.Actor) error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, a, c.linkInput(c.other))
			return err
		},
		"revoke": func(a tenancy.Actor) error { _, err := c.env.Tenancy.RevokeToken(ctx, a, tk.ID); return err },
		"list":   func(a tenancy.Actor) error { _, err := c.env.Tenancy.ListTokens(ctx, a); return err },
		"disable": func(a tenancy.Actor) error {
			_, err := c.env.Tenancy.DisablePrincipal(ctx, a, c.disableInput(c.other))
			return err
		},
	}
	for name, op := range ops {
		for _, actor := range []tenancy.Actor{c.agent, c.service} {
			t.Run(string(actor.Kind)+" may not "+name, func(t *testing.T) { c.refused(t, func() error { return op(actor) }, errs.Forbidden, "") })
		}
	}
	with := func(in tenancy.IssueTokenInput, change func(*tenancy.IssueTokenInput)) tenancy.IssueTokenInput {
		change(&in)
		return in
	}
	tests := []struct {
		name   string
		call   func() error
		kind   errs.Kind
		detail string
	}{
		{"token for a human", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, c.issueInput(c.other))
			return err
		}, errs.Invalid, "rule=agent_or_service_principal"},
		{"token for a principal of another workspace", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, c.issueInput(c.foreignAgent))
			return err
		}, errs.NotFound, "rule=no_such_principal"},
		{"token for a non-whole number of seconds", func() error {
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, with(c.issueInput(c.agent), func(in *tenancy.IssueTokenInput) { in.ExpiresIn = 48*time.Hour + time.Millisecond }))
			return err
		}, errs.Invalid, "rule=whole_seconds"},
		{"identity for an agent", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, c.linkInput(c.agent))
			return err
		}, errs.Invalid, "rule=human_principal"},
		{"identity for a human of another workspace", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, c.linkInput(c.foreign))
			return err
		}, errs.NotFound, "rule=no_such_principal"},
		{"identity for an unknown principal", func() error {
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, c.linkInput(tenancy.Actor{PrincipalID: uuid.Must(uuid.NewV7())}))
			return err
		}, errs.NotFound, ""},
		{"disable a principal of another workspace", func() error {
			_, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, c.disableInput(c.foreignAgent))
			return err
		}, errs.NotFound, "rule=no_such_principal"},
		{"disable an unknown principal", func() error {
			_, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, c.disableInput(tenancy.Actor{PrincipalID: uuid.Must(uuid.NewV7())}))
			return err
		}, errs.NotFound, ""},
		{"revoke a token of another workspace", func() error { _, err := c.env.Tenancy.RevokeToken(ctx, c.foreign, tk.ID); return err }, errs.NotFound, ""},
		{"revoke the nil token", func() error { _, err := c.env.Tenancy.RevokeToken(ctx, c.human, uuid.Nil); return err }, errs.Invalid, "field=token_id"},
	}
	for _, bad := range hostileIssuers {
		tests = append(tests, struct {
			name   string
			call   func() error
			kind   errs.Kind
			detail string
		}{"identity with " + bad.name + " in the issuer", func() error {
			in := c.linkInput(c.other)
			in.Issuer = bad.issuer
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in)
			return err
		}, errs.Invalid, "field=issuer rule=https_url"})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { c.refused(t, tt.call, tt.kind, tt.detail) })
	}
}

// TestIntegrationCredentialLimitsAtTheBoundary checks the limits of 09 §9.3
// through the services, at the limit and one past it, with multi-byte text
// (TEST-UNIT-07).
func TestIntegrationCredentialLimitsAtTheBoundary(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	chars := func(n int) string { return strings.Repeat("é", n) }
	bytes := func(n int) string { return strings.Repeat("é", n/2) + strings.Repeat("a", n%2) }
	pick := func(at bool, n int) int {
		if at {
			return n
		}
		return n + 1
	}
	day := 24 * time.Hour
	tests := []struct {
		name   string
		run    func(at bool) error
		detail string
	}{
		{"label", func(at bool) error {
			in := c.issueInput(c.agent)
			in.Label = chars(pick(at, tenancy.MaxTokenLabelChars))
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, in)
			return err
		}, "field=label"},
		{"shortest lifetime", func(at bool) error {
			in := c.issueInput(c.agent)
			in.ExpiresIn = day
			if !at {
				in.ExpiresIn = day - time.Second
			}
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, in)
			return err
		}, "rule=min_1_day"},
		{"longest lifetime", func(at bool) error {
			in := c.issueInput(c.agent)
			in.ExpiresIn = 365 * day
			if !at {
				in.ExpiresIn += time.Second
			}
			_, err := c.env.Tenancy.IssueToken(ctx, c.human, in)
			return err
		}, "rule=max_365_days"},
		{"issuer", func(at bool) error {
			h := c.env.Principal(t, c.human, tenancy.KindHuman)
			in := c.linkInput(h)
			in.Issuer = "https://" + strings.Repeat("i", pick(at, tenancy.MaxIssuerChars)-len("https://"))
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in)
			return err
		}, "field=issuer"},
		{"subject", func(at bool) error {
			h := c.env.Principal(t, c.human, tenancy.KindHuman)
			in := c.linkInput(h)
			in.Subject = chars(pick(at, tenancy.MaxSubjectChars))
			_, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in)
			return err
		}, "field=subject"},
		{"reason", func(at bool) error {
			in := c.disableInput(c.env.Principal(t, c.human, tenancy.KindAgent))
			in.Reason = bytes(pick(at, tenancy.MaxReasonBytes))
			_, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, in)
			return err
		}, "field=reason"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(true); err != nil {
				t.Errorf("at the limit: %v, want nil", err)
			}
			if err := tt.run(false); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("past the limit: %v, want invalid %s", err, tt.detail)
			}
		})
	}
	for _, bad := range []string{"a\x00b", "\xff"} {
		in := c.issueInput(c.agent)
		in.Label = bad
		if _, err := c.env.Tenancy.IssueToken(ctx, c.human, in); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), "rule=utf8_without_nul") {
			t.Errorf("label %q: %v, want invalid utf8_without_nul", bad, err)
		}
	}
}

// TestIntegrationCredentialOperationsAreIdempotent covers every keyed
// operation (TEST-CONC-03): a replay, a different request with the key, and
// the key's scope (a second human).
func TestIntegrationCredentialOperationsAreIdempotent(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)

	issue := c.issueInput(c.agent)
	var mu sync.Mutex
	var got []tenancy.IssuedToken
	call := func() error {
		tk, err := c.env.Tenancy.IssueToken(ctx, c.human, issue)
		mu.Lock()
		got = append(got, tk)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("issue errors = (%v, %v)", errA, errB)
	}
	if got[0].ID != got[1].ID || got[0].SecretShown == got[1].SecretShown || (got[0].Secret == "") == (got[1].Secret == "") {
		t.Errorf("issue results = %+v / %+v, want one token, its secret shown exactly once", got[0], got[1])
	}

	link := c.linkInput(c.other)
	first, err := c.env.Tenancy.LinkIdentity(ctx, c.human, link)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if replay, err := c.env.Tenancy.LinkIdentity(ctx, c.human, link); err != nil || replay != first {
		t.Errorf("link replay = (%+v, %v), want %+v", replay, err, first)
	}

	target := c.env.Principal(t, c.human, tenancy.KindAgent)
	disable := c.disableInput(target)
	p, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, disable)
	if err != nil || p.DisabledAt == nil {
		t.Fatalf("disable = (%+v, %v)", p, err)
	}
	if replay, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, disable); err != nil || replay.ID != p.ID {
		t.Errorf("disable replay = (%+v, %v)", replay, err)
	}

	// The same key with a different request: idempotency_conflict, nothing written.
	changedIssue := issue
	changedIssue.Label = "Other " + canary
	c.refused(t, func() error { _, err := c.env.Tenancy.IssueToken(ctx, c.human, changedIssue); return err }, errs.IdempotencyConflict, "")
	changedLink := link
	changedLink.Subject = "other-" + uuid.NewString()
	c.refused(t, func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, changedLink); return err }, errs.IdempotencyConflict, "")
	changedDisable := disable
	changedDisable.Reason = "Other " + canary
	c.refused(t, func() error { _, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, changedDisable); return err }, errs.IdempotencyConflict, "")

	// The key is scoped to the principal: a second human reusing it gets their own effects.
	second := issue
	if tk, err := c.env.Tenancy.IssueToken(ctx, c.other, second); err != nil || tk.ID == got[0].ID || !tk.SecretShown || tk.CreatedBy != c.other.PrincipalID {
		t.Errorf("same key, second human, issue = (%+v, %v), want a new token", tk, err)
	}
	link2 := c.linkInput(c.env.Principal(t, c.human, tenancy.KindHuman))
	link2.IdempotencyKey = link.IdempotencyKey
	if id, err := c.env.Tenancy.LinkIdentity(ctx, c.other, link2); err != nil || id.CreatedBy != c.other.PrincipalID {
		t.Errorf("same key, second human, link = (%+v, %v), want a new identity", id, err)
	}
	disable2 := c.disableInput(c.env.Principal(t, c.human, tenancy.KindService))
	disable2.IdempotencyKey = disable.IdempotencyKey
	if p2, err := c.env.Tenancy.DisablePrincipal(ctx, c.other, disable2); err != nil || p2.ID == p.ID {
		t.Errorf("same key, second human, disable = (%+v, %v), want another principal disabled", p2, err)
	}
}

// TestIntegrationConcurrentCredentialWritesHaveOneEffect races the guards of
// revoke (ON CONFLICT DO NOTHING) and link (the identity key) (TEST-CONC-01).
func TestIntegrationConcurrentCredentialWritesHaveOneEffect(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	var r [2]tenancy.Revocation
	errA, errB := postgrestest.Race(
		func() error { var err error; r[0], err = c.env.Tenancy.RevokeToken(ctx, c.human, tk.ID); return err },
		func() error { var err error; r[1], err = c.env.Tenancy.RevokeToken(ctx, c.other, tk.ID); return err })
	if errA != nil || errB != nil || r[0] != r[1] {
		t.Errorf("revokes = (%+v, %v) / (%+v, %v), want both to return the one revocation", r[0], errA, r[1], errB)
	}
	a, b := c.linkInput(c.other), c.linkInput(c.other)
	b.Subject = a.Subject
	errA, errB = postgrestest.Race(
		func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, a); return err },
		func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, b); return err })
	if (errA == nil) == (errB == nil) {
		t.Fatalf("links = (%v, %v), want exactly one winner", errA, errB)
	}
	if errA == nil {
		errA = errB
	}
	if errs.KindOf(errA) != errs.Conflict || !strings.Contains(errA.Error(), "rule=identity_linked") {
		t.Errorf("losing link: %v, want conflict identity_linked", errA)
	}
	if got := c.rows(t, c.ws.ID); !strings.HasPrefix(got, "identities=1 tokens=1 revocations=1 ") {
		t.Errorf("rows = %s, want one identity, one token, one revocation", got)
	}
}

func TestIntegrationLinkedIdentitiesAuthenticateActiveHumansOnly(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	in := c.linkInput(c.other)
	if _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, in); err != nil {
		t.Fatalf("link: %v", err)
	}
	if a, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, issuer, in.Subject); err != nil || a != c.other {
		t.Errorf("authenticate = (%+v, %v), want the linked human", a, err)
	}
	again := in
	again.IdempotencyKey = tenancytest.NewKey()
	c.refused(t, func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, again); return err }, errs.Conflict, "rule=identity_linked")
	second := c.linkInput(c.other)
	c.refused(t, func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, second); return err }, errs.Conflict, "rule=principal_has_identity_of_issuer")
	otherWS, _ := c.env.Workspace(t)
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
			_, err := c.env.Tenancy.AuthenticateIdentity(ctx, otherWS.Slug, issuer, in.Subject)
			return err
		},
		"unknown slug": func() error {
			_, err := c.env.Tenancy.AuthenticateIdentity(ctx, "no-such-"+uuid.NewString(), issuer, in.Subject)
			return err
		},
	} {
		if err := call(); errs.KindOf(err) != errs.Unauthenticated {
			t.Errorf("%s: %v, want unauthenticated", name, err)
		}
	}
	// An issuer that is not printable ASCII cannot be linked, so it is refused as
	// malformed before the database is asked, which is not the same answer as an
	// issuer that is unknown.
	for _, bad := range hostileIssuers {
		if _, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, bad.issuer, in.Subject); errs.KindOf(err) != errs.Unauthenticated || tenancy.FailureReason(err) != "malformed" {
			t.Errorf("issuer with %s: %v (reason %q), want unauthenticated, malformed", bad.name, err, tenancy.FailureReason(err))
		}
	}
	// A disabled human's identity no longer authenticates, and none can be linked to them.
	if _, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, c.disableInput(c.other)); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := c.env.Tenancy.AuthenticateIdentity(ctx, c.ws.Slug, issuer, in.Subject); errs.KindOf(err) != errs.Unauthenticated || tenancy.FailureReason(err) != "no_active_identity" {
		t.Errorf("identity of a disabled human: %v (reason %q), want unauthenticated, no_active_identity", err, tenancy.FailureReason(err))
	}
	late := c.linkInput(c.other)
	late.Issuer = "https://other.example.com"
	c.refused(t, func() error { _, err := c.env.Tenancy.LinkIdentity(ctx, c.human, late); return err }, errs.Invalid, "rule=principal_disabled")
}

func TestIntegrationDisablePrincipalStopsItEverywhere(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	tk := c.issue(t, c.agent)
	if _, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, c.disableInput(c.agent)); err != nil {
		t.Fatalf("disable: %v", err)
	}
	c.refused(t, func() error {
		_, err := c.env.Tenancy.DisablePrincipal(ctx, c.human, c.disableInput(c.agent))
		return err
	}, errs.Conflict, "rule=already_disabled")
	if _, err := c.env.Tenancy.AuthenticateToken(ctx, c.ws.Slug, tk.Secret); errs.KindOf(err) != errs.Unauthenticated || tenancy.FailureReason(err) != "principal_disabled" {
		t.Errorf("token of a disabled agent: %v (reason %q), want unauthenticated, principal_disabled", err, tenancy.FailureReason(err))
	}
	ps, err := c.env.Tenancy.ListPrincipals(ctx, c.human)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == c.agent.PrincipalID {
			if _, err := c.env.Tenancy.ResolveActor(ctx, c.ws.Slug, p.Handle); errs.KindOf(err) != errs.NotFound {
				t.Errorf("local resolution of a disabled agent: %v, want not_found", err)
			}
		}
	}
	c.refused(t, func() error { _, err := c.env.Tenancy.IssueToken(ctx, c.human, c.issueInput(c.agent)); return err }, errs.Invalid, "rule=principal_disabled")
}

// TestIntegrationTheLastActiveHumanStays races two humans disabling each
// other (TEST-CONC-01): one wins; the loser, disabled while it waited, may no
// longer act; and the last human cannot disable themselves.
func TestIntegrationTheLastActiveHumanStays(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	disable := func(actor, target tenancy.Actor) func() error {
		return func() error {
			_, err := c.env.Tenancy.DisablePrincipal(postgrestest.Context(t), actor, c.disableInput(target))
			return err
		}
	}
	errA, errB := postgrestest.Race(disable(c.human, c.other), disable(c.other, c.human))
	if (errA == nil) == (errB == nil) {
		t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
	}
	last := c.human
	if errA != nil {
		last, errB = c.other, errA
	}
	if errs.KindOf(errB) != errs.Forbidden || !strings.Contains(errB.Error(), "rule=actor_disabled") {
		t.Errorf("loser: %v, want forbidden actor_disabled", errB)
	}
	if err := disable(last, last)(); errs.KindOf(err) != errs.Conflict || !strings.Contains(err.Error(), "rule=last_active_human") {
		t.Errorf("disable the last human: %v, want conflict last_active_human", err)
	}
}

// TestIntegrationDisableWaitsForAConcurrentDisable forces the interleaving the
// active-human lock exists for (TEST-CONC-04): a test-held transaction
// disables one of two humans with only the row lock of its UPDATE, which the
// key-share locks of foreign-key checks do not wait for; the other human's
// disable must wait on its FOR NO KEY UPDATE and then refuse to act. Without
// the lock both disables commit and leave no human.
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
		_, err := c.env.Tenancy.DisablePrincipal(ctx, c.other, c.disableInput(c.human))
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
	if err := <-done; errs.KindOf(err) != errs.Forbidden || !strings.Contains(err.Error(), "rule=actor_disabled") {
		t.Errorf("waiting disable: %v, want forbidden actor_disabled", err)
	}
}

func TestIntegrationSelfReadsOnlyTheActorsOwnPrincipal(t *testing.T) {
	t.Parallel()
	c := newCreds(t)
	ctx := postgrestest.Context(t)
	p, err := c.env.Tenancy.Self(ctx, c.agent)
	if err != nil || p.ID != c.agent.PrincipalID || p.WorkspaceID != c.ws.ID || p.Kind != tenancy.KindAgent {
		t.Fatalf("Self(agent) = (%+v, %v), want the agent", p, err)
	}
	// A principal of another workspace is not visible under this workspace.
	_, otherHuman := c.env.Workspace(t)
	stranger := tenancy.Actor{WorkspaceID: c.ws.ID, PrincipalID: otherHuman.PrincipalID, Kind: tenancy.KindHuman}
	if _, err := c.env.Tenancy.Self(ctx, stranger); errs.KindOf(err) != errs.NotFound {
		t.Errorf("Self(principal of another workspace) = %v, want not_found", err)
	}
}
