package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// fixture is a workspace with a human, an agent and the agent's token, made
// through the services with the system clock, like the server uses.
type fixture struct {
	svc   *app.Services
	ws    tenancy.Workspace
	human tenancy.Actor
	agent tenancy.Principal
	token tenancy.IssuedToken
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := postgrestest.Context(t)
	svc, err := app.New(ctx, config.Config{DatabaseURL: postgrestest.URL(t)})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	res, err := svc.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{
		Slug: "ws-" + uuid.NewString(), Name: "HTTP test", FirstHumanHandle: "ada",
	})
	if err != nil {
		t.Fatal(err)
	}
	human := tenancy.Actor{WorkspaceID: res.Workspace.ID, PrincipalID: res.FirstHuman.ID, Kind: tenancy.KindHuman}
	agent, err := svc.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{Handle: "bot", Kind: tenancy.KindAgent, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	token, err := svc.Tenancy.IssueToken(ctx, human, tenancy.IssueTokenInput{PrincipalID: agent.ID, Label: "ci", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{svc: svc, ws: res.Workspace, human: human, agent: agent, token: token}
}

// server runs the real handler over HTTP with a frozen clock, so the rate
// limits count exactly.
func (f fixture) server(t *testing.T) (*httptest.Server, *syncBuffer) {
	t.Helper()
	return f.serverWith(t, newManualClock(), Options{})
}

// idServer is server with a fake issuer as the OIDC issuer, on a clock the
// test shares with the tokens it mints.
func (f fixture) idServer(t *testing.T, iss *httpapitest.Issuer, clk *manualClock) (*httptest.Server, *syncBuffer) {
	t.Helper()
	return f.serverWith(t, clk, Options{
		OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, OIDCTransport: iss.Transport(), StepUpMaxAge: DefaultStepUpMaxAge,
	})
}

func (f fixture) serverWith(t *testing.T, clk *manualClock, o Options) (*httptest.Server, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	o.Services, o.Ready, o.Logger, o.Clock, o.IDs = f.svc, f.svc.Ready, slog.New(slog.NewJSONHandler(logs, nil)), clk, ids.UUIDv7{}
	srv := httptest.NewServer(NewHandler(o))
	t.Cleanup(srv.Close)
	return srv, logs
}

// link links (issuer, subject) to the human principal id of the workspace.
func (f fixture) link(t *testing.T, principal uuid.UUID, issuer, subject string) {
	t.Helper()
	if _, err := f.svc.Tenancy.LinkIdentity(postgrestest.Context(t), f.human, tenancy.LinkIdentityInput{
		PrincipalID: principal, Issuer: issuer, Subject: subject, IdempotencyKey: uuid.NewString(),
	}); err != nil {
		t.Fatalf("link identity: %v", err)
	}
}

func get(t *testing.T, srv *httptest.Server, path, credential string) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func TestIntegrationMeReturnsTheTokensPrincipal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	srv, logs := f.server(t)
	resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/me", f.token.Secret)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /me = %d %s", resp.StatusCode, body)
	}
	var me map[string]any
	if err := json.Unmarshal([]byte(body), &me); err != nil {
		t.Fatal(err)
	}
	p, _ := me["principal"].(map[string]any)
	if me["schema"] != "cohivela.me.v1" || me["workspace"] != f.ws.Slug || me["workspace_id"] != f.ws.ID.String() ||
		p["id"] != f.agent.ID.String() || p["kind"] != "agent" || p["handle"] != "bot" || len(me) != 4 || len(p) != 6 {
		t.Errorf("GET /me = %s, want cohivela.me.v1 for the agent", body)
	}
	line := logs.lines(t)[0]
	if line["route"] != "GET /v1/workspaces/{ws}/me" || line["status"] != float64(200) || line["workspace_id"] != f.ws.ID.String() ||
		line["actor_id"] != f.agent.ID.String() || line["actor_kind"] != "agent" || line["token_id"] != f.token.ID.String() {
		t.Errorf("log line = %v", line)
	}
	if strings.Contains(logs.String(), f.token.Secret) || strings.Contains(logs.String(), f.token.Secret[len(f.token.Secret)-20:]) {
		t.Errorf("log holds the token secret:\n%s", logs)
	}
	// An unknown route answers 404 only after authentication.
	if resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/no-such-route", f.token.Secret); resp.StatusCode != 404 || !strings.Contains(body, `"not_found"`) {
		t.Errorf("unknown route, authenticated = %d %s, want 404", resp.StatusCode, body)
	}
}

func TestIntegrationEveryAuthenticationFailureIsTheSame401(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	other := newFixture(t)
	srv, logs := f.server(t)
	revoked, err := f.svc.Tenancy.IssueToken(postgrestest.Context(t), f.human, tenancy.IssueTokenInput{PrincipalID: f.agent.ID, Label: "old", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Tenancy.RevokeToken(postgrestest.Context(t), f.human, revoked.ID); err != nil {
		t.Fatal(err)
	}
	wrong := wrongSecret(t, f.token.Secret)
	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	cases := []struct {
		name, path, credential, reason string
	}{
		{"malformed token", me, "chv_nope", "malformed"},
		{"wrong secret", me, wrong, "wrong_secret"},
		{"revoked", me, revoked.Secret, "revoked"},
		{"unknown slug", "/v1/workspaces/no-such-" + uuid.NewString() + "/me", f.token.Secret, "unknown_workspace"},
		{"bad slug", "/v1/workspaces/Bad%20Slug/me", f.token.Secret, "malformed"},
		{"token of another workspace", me, other.token.Secret, "unknown_token"},
		{"valid token, other workspace's URL", "/v1/workspaces/" + other.ws.Slug + "/me", f.token.Secret, "unknown_token"},
		{"unknown route", "/v1/workspaces/no-such-" + uuid.NewString() + "/anything", f.token.Secret, "unknown_workspace"},
	}
	var first string
	for _, tc := range cases {
		resp, body := get(t, srv, tc.path, tc.credential)
		if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d %s, want 401 with WWW-Authenticate", tc.name, resp.StatusCode, body)
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s: body %s differs from %s", tc.name, body, first)
		}
	}
	lines := logs.lines(t)
	for i, tc := range cases {
		if lines[i]["failure_reason"] != tc.reason {
			t.Errorf("%s: logged reason %v, want %s", tc.name, lines[i]["failure_reason"], tc.reason)
		}
	}
	if lines[2]["token_id"] != revoked.ID.String() {
		t.Errorf("revoked: logged token_id %v, want %s", lines[2]["token_id"], revoked.ID)
	}
	for _, secret := range []string{f.token.Secret, revoked.Secret, other.token.Secret, wrong} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log holds a presented token:\n%s", logs)
		}
	}
}

// wrongSecret returns a well-formed token with the same ID and another secret.
func wrongSecret(t *testing.T, token string) string {
	t.Helper()
	id, secret, ok := tenancy.ParseToken(token)
	if !ok {
		t.Fatalf("issued token does not parse")
	}
	secret[0] ^= 1
	return tenancy.FormatToken(id, secret)
}

func TestIntegrationDisablingThePrincipalStopsTheNextRequest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	srv, _ := f.server(t)
	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	if resp, body := get(t, srv, me, f.token.Secret); resp.StatusCode != 200 {
		t.Fatalf("before disable: %d %s", resp.StatusCode, body)
	}
	if _, err := f.svc.Tenancy.DisablePrincipal(postgrestest.Context(t), f.human, tenancy.DisablePrincipalInput{
		PrincipalID: f.agent.ID, Reason: "rotated", IdempotencyKey: uuid.NewString(),
	}); err != nil {
		t.Fatal(err)
	}
	if resp, body := get(t, srv, me, f.token.Secret); resp.StatusCode != 401 {
		t.Errorf("after disable: %d %s, want 401", resp.StatusCode, body)
	}
}

func TestIntegrationAuthenticatedRequestsAreLimitedPerPrincipal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	srv, logs := f.server(t)
	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	statuses := map[int]int{}
	for range perPrincipalBurst + perClientRate + 2 {
		resp, _ := get(t, srv, me, f.token.Secret)
		statuses[resp.StatusCode]++
		if resp.StatusCode == 429 && resp.Header.Get("Retry-After") != "1" {
			t.Errorf("429 without Retry-After")
		}
	}
	// The first 40 pass the per-address limit of 10 because each admitted
	// request is refunded there. The principal's next 10 are refused and not
	// refunded, which empties the address bucket, so the last 2 are refused
	// before any authentication work.
	if statuses[200] != perPrincipalBurst || statuses[429] != perClientRate+2 {
		t.Errorf("statuses = %v, want %d x 200 then %d x 429", statuses, perPrincipalBurst, perClientRate+2)
	}
	var authenticated429, preAuth429 int
	for _, l := range logs.lines(t) {
		if l["status"] != float64(429) {
			continue
		}
		if l["actor_id"] != nil {
			authenticated429++
		} else if l["token_id"] == nil {
			preAuth429++
		}
	}
	if authenticated429 != perClientRate || preAuth429 != 2 {
		t.Errorf("429s: %d after authentication, %d before, want %d and 2", authenticated429, preAuth429, perClientRate)
	}
}

func TestIntegrationReadyzChecksTheRealDatabase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	srv, _ := f.server(t)
	if resp, body := get(t, srv, "/readyz", ""); resp.StatusCode != 200 || body != "{\"status\":\"ok\"}\n" {
		t.Errorf("readyz = %d %s", resp.StatusCode, body)
	}
}

// idToken is a valid ID token of the fake issuer for subject at the clock's time.
func idToken(iss *httpapitest.Issuer, clk *manualClock, subject string) string {
	return iss.Mint(iss.Claims(clk.Now(), map[string]any{"sub": subject}))
}

func TestIntegrationAnIDTokenAuthenticatesTheLinkedHuman(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	const subject = "ada-subject-" + oidcCanary
	f.link(t, f.human.PrincipalID, iss.URL(), subject)
	srv, logs := f.idServer(t, iss, clk)

	raw := idToken(iss, clk, subject)
	resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/me", raw)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /me = %d %s", resp.StatusCode, body)
	}
	var me map[string]any
	if err := json.Unmarshal([]byte(body), &me); err != nil {
		t.Fatal(err)
	}
	p, _ := me["principal"].(map[string]any)
	if me["schema"] != "cohivela.me.v1" || me["workspace"] != f.ws.Slug || me["workspace_id"] != f.ws.ID.String() ||
		p["id"] != f.human.PrincipalID.String() || p["kind"] != "human" || p["handle"] != "ada" || len(me) != 4 || len(p) != 6 {
		t.Errorf("GET /me = %s, want cohivela.me.v1 for the human", body)
	}
	request := linesWithMsg(t, logs, "request")[0]
	if request["route"] != "GET /v1/workspaces/{ws}/me" || request["status"] != float64(200) || request["workspace_id"] != f.ws.ID.String() ||
		request["actor_id"] != f.human.PrincipalID.String() || request["actor_kind"] != "human" || request["token_id"] != nil || request["failure_reason"] != nil {
		t.Errorf("request log line = %v", request)
	}
	// The token, its parts and the claims in it never reach the log or a body.
	for _, secret := range append(strings.Split(raw, "."), raw, oidcCanary) {
		if strings.Contains(logs.String(), secret) || strings.Contains(body, secret) {
			t.Errorf("the log or the body holds the token or a part of it (%.20s)", secret)
		}
	}
	// An unknown route answers 404 only after authentication.
	if resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/no-such-route", raw); resp.StatusCode != 404 || !strings.Contains(body, `"not_found"`) {
		t.Errorf("unknown route, authenticated by ID token = %d %s, want 404", resp.StatusCode, body)
	}
}

func TestIntegrationEveryIDTokenThatLinksToNoActiveHumanHereIsTheSame401(t *testing.T) {
	t.Parallel()
	f, other := newFixture(t), newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	ctx := postgrestest.Context(t)
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	other.link(t, other.human.PrincipalID, iss.URL(), "bob")
	// A second human of f's workspace, linked and then disabled.
	grace, err := f.svc.Tenancy.AddPrincipal(ctx, f.human, tenancy.AddPrincipalInput{Handle: "grace", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	f.link(t, grace.ID, iss.URL(), "grace")
	if _, err := f.svc.Tenancy.DisablePrincipal(ctx, f.human, tenancy.DisablePrincipalInput{PrincipalID: grace.ID, Reason: "left", IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	srv, logs := f.idServer(t, iss, clk)

	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	cases := []struct{ name, path, subject string }{
		{"an identity linked only in another workspace", me, "bob"},
		{"a subject that is linked nowhere", me, "nobody"},
		{"an identity of a disabled human", me, "grace"},
		{"a linked subject at another workspace's URL", "/v1/workspaces/" + other.ws.Slug + "/me", "ada"},
		{"a linked subject at an unknown slug", "/v1/workspaces/no-such-" + uuid.NewString() + "/me", "ada"},
		{"a linked subject at a malformed slug", "/v1/workspaces/Bad%20Slug/me", "ada"},
	}
	var first string
	for _, tc := range cases {
		resp, body := get(t, srv, tc.path, idToken(iss, clk, tc.subject))
		if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d %s, want 401 with WWW-Authenticate", tc.name, resp.StatusCode, body)
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Errorf("%s: body %s differs from %s", tc.name, body, first)
		}
	}
	if first != mustJSON(t, unauthenticatedDoc) {
		t.Errorf("401 body = %s, want the fixed document", first)
	}
	lines := linesWithMsg(t, logs, "request")
	if len(lines) != len(cases) {
		t.Fatalf("%d request lines, want %d:\n%s", len(lines), len(cases), logs)
	}
	// tenancy answers every one of these with one reason, and the malformed
	// slug with its own: the log tells which, the client never does.
	for i, tc := range cases {
		want := "no_active_identity"
		if tc.path == "/v1/workspaces/Bad%20Slug/me" {
			want = "malformed"
		}
		if lines[i]["failure_reason"] != want || lines[i]["actor_id"] != nil {
			t.Errorf("%s: log line = %v, want failure_reason %s and no actor", tc.name, lines[i], want)
		}
	}
	// None of that disturbed the linked human.
	if resp, body := get(t, srv, me, idToken(iss, clk, "ada")); resp.StatusCode != 200 {
		t.Errorf("linked human = %d %s, want 200", resp.StatusCode, body)
	}
}

func TestIntegrationDisablingTheHumanStopsTheNextIDTokenRequest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	ctx := postgrestest.Context(t)
	grace, err := f.svc.Tenancy.AddPrincipal(ctx, f.human, tenancy.AddPrincipalInput{Handle: "grace", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	f.link(t, grace.ID, iss.URL(), "grace")
	srv, _ := f.idServer(t, iss, clk)
	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	if resp, body := get(t, srv, me, idToken(iss, clk, "grace")); resp.StatusCode != 200 {
		t.Fatalf("before disable: %d %s", resp.StatusCode, body)
	}
	if _, err := f.svc.Tenancy.DisablePrincipal(ctx, f.human, tenancy.DisablePrincipalInput{PrincipalID: grace.ID, Reason: "left", IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if resp, body := get(t, srv, me, idToken(iss, clk, "grace")); resp.StatusCode != 401 {
		t.Errorf("after disable: %d %s, want 401", resp.StatusCode, body)
	}
}

func TestIntegrationWhileTheIssuerIsDownEverySlugGetsTheSame503Until(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	srv, logs := f.idServer(t, iss, clk)
	raw := idToken(iss, clk, "ada")

	paths := []string{
		"/v1/workspaces/" + f.ws.Slug + "/me",
		"/v1/workspaces/no-such-" + uuid.NewString() + "/me",
		"/v1/workspaces/Bad%20Slug/me",
		"/v1/workspaces/" + f.ws.Slug + "/no-such-route",
	}
	for _, path := range paths {
		resp, body := get(t, srv, path, raw)
		if resp.StatusCode != 503 || body != issuerUnavailableBody {
			t.Errorf("GET %s = %d %s, want the one 503", path, resp.StatusCode, body)
		}
	}
	for i, l := range linesWithMsg(t, logs, "request") {
		if l["failure_reason"] != "issuer_unavailable" || l["status"] != float64(503) || l["actor_id"] != nil {
			t.Errorf("request line %d = %v", i, l)
		}
	}
	if got := iss.DiscoveryHits(); got != 1 {
		t.Errorf("discovery hits = %d, want 1: the retries are spaced", got)
	}

	// The issuer is back, and the spacing has passed: the same token works.
	iss.Override(httpapitest.DiscoveryPath, nil)
	clk.advance(discoveryMinInterval)
	if resp, body := get(t, srv, paths[0], raw); resp.StatusCode != 200 {
		t.Errorf("after recovery: %d %s, want 200", resp.StatusCode, body)
	}
}

func TestIntegrationAuthenticatedIDTokenRequestsAreLimitedPerPrincipal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, logs := f.idServer(t, iss, clk)
	me := "/v1/workspaces/" + f.ws.Slug + "/me"
	raw := idToken(iss, clk, "ada")
	statuses := map[int]int{}
	for range perPrincipalBurst + perClientRate + 2 {
		resp, _ := get(t, srv, me, raw)
		statuses[resp.StatusCode]++
	}
	// As for an agent token: the principal is charged first and only when it
	// admits the request is the address's token given back. The principal's 10
	// refused requests are not refunded, which empties the address's bucket, so
	// the last 2 are refused before any authentication work.
	if statuses[200] != perPrincipalBurst || statuses[429] != perClientRate+2 {
		t.Errorf("statuses = %v, want %d x 200 then %d x 429", statuses, perPrincipalBurst, perClientRate+2)
	}
	var authenticated429, preAuth429 int
	for _, l := range linesWithMsg(t, logs, "request") {
		switch {
		case l["status"] != float64(429):
		case l["actor_id"] != nil:
			authenticated429++
		default:
			preAuth429++
		}
	}
	if authenticated429 != perClientRate || preAuth429 != 2 {
		t.Errorf("429s: %d after authentication, %d before, want %d and 2", authenticated429, preAuth429, perClientRate)
	}
}
