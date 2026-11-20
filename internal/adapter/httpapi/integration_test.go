package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// fixture is a workspace with a human, an agent and the agent's token, made
// through the services with the system clock, like the server uses. pool is the
// application role's, for assertion-only SELECTs (TEST-DB-08).
type fixture struct {
	svc   *app.Services
	pool  *pgxpool.Pool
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
	return fixture{svc: svc, pool: postgrestest.Pool(t, postgrestest.URL(t)), ws: res.Workspace, human: human, agent: agent, token: token}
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
	srv := httptest.NewServer(NewHandler(t.Context(), o))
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
	return send(t, srv, http.MethodGet, path, credential)
}

func post(t *testing.T, srv *httptest.Server, path, credential string) (*http.Response, string) {
	t.Helper()
	return send(t, srv, http.MethodPost, path, credential)
}

func send(t *testing.T, srv *httptest.Server, method, path, credential string) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, nil)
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

// The bodies of the 401s and the 200 of a step-up route, written out so that no
// test derives them from the code it checks.
const (
	recentLoginBody     = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"recent login required","details":{"rule":"recent_login_required"}}}` + "\n"
	unauthenticatedBody = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"authentication failed","details":{}}}` + "\n"
	probeOKBody         = "{\"status\":\"ok\"}\n"
)

// stepUpProbe is the handler of the test-only step-up route. It counts its calls:
// a request that authed lets through shows itself by reaching it.
type stepUpProbe struct{ calls atomic.Int32 }

func (p *stepUpProbe) handle(w http.ResponseWriter, _ *http.Request, _ tenancy.Actor) {
	p.calls.Add(1)
	writeJSON(w, http.StatusOK, status{Status: "ok"})
}

// stepUpServer is idServer with the test-only step-up route mounted beside the
// production table, and the step-up window maxAge. The probe counts the requests
// that reach the route's handler.
func (f fixture) stepUpServer(t *testing.T, iss *httpapitest.Issuer, clk *manualClock, maxAge time.Duration) (*httptest.Server, *syncBuffer, *stepUpProbe) {
	t.Helper()
	logs, probe := &syncBuffer{}, &stepUpProbe{}
	a := newAPI(t.Context(), Options{
		Services: f.svc, Ready: f.svc.Ready, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: clk, IDs: ids.UUIDv7{},
		OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, OIDCTransport: iss.Transport(), StepUpMaxAge: maxAge,
	})
	srv := httptest.NewServer(a.handlerFor(append(a.routeTable(), route{stepUpProbePattern, stepUp, probe.handle})))
	t.Cleanup(srv.Close)
	return srv, logs, probe
}

// stepUpToken is an ID token of subject whose auth_time is offset from the clock's
// time; a nil offset leaves the claim out.
func stepUpToken(iss *httpapitest.Issuer, clk *manualClock, subject string, offset *time.Duration) string {
	authTime := any(nil)
	if offset != nil {
		authTime = clk.Now().Add(*offset).Unix()
	}
	return iss.Mint(iss.Claims(clk.Now(), map[string]any{"sub": subject, "auth_time": authTime}))
}

func offset(d time.Duration) *time.Duration { return &d }

func TestIntegrationAStepUpRouteNeedsARecentLoginOfThePerson(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, logs, probe := f.stepUpServer(t, iss, clk, DefaultStepUpMaxAge)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/test-step-up"
	mePath := "/v1/workspaces/" + f.ws.Slug + "/me"

	tests := []struct {
		name     string
		authTime *time.Duration // from the clock; nil: no claim
		ok       bool
	}{
		{"a login this second", offset(0), true},
		{"a login exactly the max age ago", offset(-DefaultStepUpMaxAge), true},
		{"a login one second more than the max age ago", offset(-DefaultStepUpMaxAge - time.Second), false},
		{"a login an hour ago", offset(-time.Hour), false},
		{"no auth_time claim", nil, false},
		{"an auth_time of the epoch", offset(-time.Duration(clk.Now().Unix()) * time.Second), false},
		{"a login exactly 60 seconds ahead of the clock", offset(60 * time.Second), true},
		{"a login 61 seconds ahead of the clock", offset(61 * time.Second), false},
	}
	for _, tt := range tests {
		before := probe.calls.Load()
		raw := stepUpToken(iss, clk, "ada", tt.authTime)
		resp, body := post(t, srv, probePath, raw)
		reached := probe.calls.Load() - before
		switch {
		case tt.ok && (resp.StatusCode != 200 || body != probeOKBody || reached != 1):
			t.Errorf("%s: %d %s (handler calls %d), want 200 and the handler to run once", tt.name, resp.StatusCode, body, reached)
		case !tt.ok && (resp.StatusCode != 401 || body != recentLoginBody || resp.Header.Get("WWW-Authenticate") != "Bearer" || reached != 0):
			t.Errorf("%s: %d %s (WWW-Authenticate %q, handler calls %d), want the recent_login_required 401 and no handler call",
				tt.name, resp.StatusCode, body, resp.Header.Get("WWW-Authenticate"), reached)
		}
		// A route that needs no step-up takes the same token whatever its auth_time.
		if resp, body := get(t, srv, mePath, raw); resp.StatusCode != 200 {
			t.Errorf("%s: GET /me = %d %s, want 200: only step-up routes look at auth_time", tt.name, resp.StatusCode, body)
		}
	}

	lines := linesWithMsg(t, logs, "request")
	if len(lines) != 2*len(tests) {
		t.Fatalf("%d request lines, want %d", len(lines), 2*len(tests))
	}
	for i, tt := range tests {
		step, me := lines[2*i], lines[2*i+1]
		if step["route"] != stepUpProbePattern || step["workspace_id"] != f.ws.ID.String() ||
			step["actor_id"] != f.human.PrincipalID.String() || step["actor_kind"] != "human" {
			t.Errorf("%s: step-up line = %v", tt.name, step)
		}
		if tt.ok && (step["status"] != float64(200) || step["failure_reason"] != nil || step["error"] != nil) {
			t.Errorf("%s: step-up line = %v, want a plain 200", tt.name, step)
		}
		if !tt.ok && (step["status"] != float64(401) || step["failure_reason"] != "recent_login_required" || step["error"] != "unauthenticated") {
			t.Errorf("%s: step-up line = %v, want a 401 with failure_reason recent_login_required", tt.name, step)
		}
		if me["status"] != float64(200) || me["failure_reason"] != nil {
			t.Errorf("%s: /me line = %v", tt.name, me)
		}
	}
}

func TestIntegrationAnAgentOrServiceOnAStepUpRouteIsForbidden(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	ctx := postgrestest.Context(t)
	robot, err := f.svc.Tenancy.AddPrincipal(ctx, f.human, tenancy.AddPrincipalInput{Handle: "robot", Kind: tenancy.KindService, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	robotToken, err := f.svc.Tenancy.IssueToken(ctx, f.human, tenancy.IssueTokenInput{PrincipalID: robot.ID, Label: "ci", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	srv, logs, probe := f.stepUpServer(t, iss, clk, DefaultStepUpMaxAge)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/test-step-up"
	mePath := "/v1/workspaces/" + f.ws.Slug + "/me"

	cases := []struct {
		kind      string
		token     tenancy.IssuedToken
		principal uuid.UUID
	}{
		{"agent", f.token, f.agent.ID},
		{"service", robotToken, robot.ID},
	}
	for _, tc := range cases {
		wantBody := `{"schema":"cohivela.error.v1","error":{"code":"forbidden","message":"httpapi.requireStepUp (actor_kind=` + tc.kind +
			` rule=kind_not_allowed)","details":{"actor_kind":"` + tc.kind + `","rule":"kind_not_allowed"}}}` + "\n"
		resp, body := post(t, srv, probePath, tc.token.Secret)
		if resp.StatusCode != 403 || body != wantBody || resp.Header.Get("WWW-Authenticate") != "" {
			t.Errorf("%s: step-up route = %d %s (WWW-Authenticate %q), want the 403 forbidden", tc.kind, resp.StatusCode, body, resp.Header.Get("WWW-Authenticate"))
		}
		// The routes that need no step-up are unchanged for them.
		if resp, body := get(t, srv, mePath, tc.token.Secret); resp.StatusCode != 200 || !strings.Contains(body, `"kind":"`+tc.kind+`"`) {
			t.Errorf("%s: GET /me = %d %s, want 200", tc.kind, resp.StatusCode, body)
		}
		if resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/no-such-route", tc.token.Secret); resp.StatusCode != 404 {
			t.Errorf("%s: unknown route = %d %s, want 404", tc.kind, resp.StatusCode, body)
		}
	}
	if got := probe.calls.Load(); got != 0 {
		t.Errorf("the step-up handler ran %d times for an agent or a service", got)
	}
	lines := linesWithMsg(t, logs, "request")
	if len(lines) != 3*len(cases) {
		t.Fatalf("%d request lines, want %d", len(lines), 3*len(cases))
	}
	for i, tc := range cases {
		step := lines[3*i]
		if step["route"] != stepUpProbePattern || step["status"] != float64(403) || step["error"] != "forbidden" ||
			step["actor_id"] != tc.principal.String() || step["actor_kind"] != tc.kind || step["token_id"] != tc.token.ID.String() || step["failure_reason"] != nil {
			t.Errorf("%s: step-up line = %v, want a 403 with no failure_reason", tc.kind, step)
		}
	}
}

func TestIntegrationARequestThatDoesNotAuthenticateNeverGetsTheStepUpRule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, logs, probe := f.stepUpServer(t, iss, clk, DefaultStepUpMaxAge)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/test-step-up"
	now := clk.Now()
	// Every token below has a stale auth_time, so that a step-up check that ran
	// before authentication would answer it with the rule.
	stale := map[string]any{"sub": "ada", "auth_time": now.Add(-time.Hour).Unix()}
	override := func(extra map[string]any) map[string]any {
		claims := map[string]any{}
		for k, v := range stale {
			claims[k] = v
		}
		for k, v := range extra {
			claims[k] = v
		}
		return claims
	}
	mint := func(claims map[string]any, opts ...httpapitest.MintOption) string {
		return iss.Mint(iss.Claims(now, claims), opts...)
	}
	cases := []struct {
		name, credential, reason string
	}{
		{"no credential", "", "no_bearer_credential"},
		{"a credential of no known shape", "garbage", "malformed_credential"},
		{"a token signed by another key", mint(stale, httpapitest.WithUnlistedKey()), "id_token_rejected"},
		{"an expired token", mint(override(map[string]any{"iat": now.Add(-3 * time.Hour).Unix(), "exp": now.Add(-time.Hour).Unix()})), "expired"},
		{"a token for another audience", mint(override(map[string]any{"aud": "another-client"})), "id_token_rejected"},
		{"a token with alg none", mint(stale, httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature(nil)), "alg_not_allowed"},
		{"a verified token of a subject linked nowhere", mint(override(map[string]any{"sub": "nobody"})), "no_active_identity"},
	}
	for _, tc := range cases {
		resp, body := post(t, srv, probePath, tc.credential)
		if resp.StatusCode != 401 || body != unauthenticatedBody || resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("%s: %d %s, want the one fixed 401", tc.name, resp.StatusCode, body)
		}
	}
	lines := linesWithMsg(t, logs, "request")
	if len(lines) != len(cases) {
		t.Fatalf("%d request lines, want %d", len(lines), len(cases))
	}
	for i, tc := range cases {
		if lines[i]["failure_reason"] != tc.reason || lines[i]["actor_id"] != nil {
			t.Errorf("%s: log line = %v, want failure_reason %s and no actor", tc.name, lines[i], tc.reason)
		}
	}
	// The same stale login of the linked person is what the rule is for.
	if resp, body := post(t, srv, probePath, mint(stale)); resp.StatusCode != 401 || body != recentLoginBody {
		t.Errorf("a verified, linked person with a stale login: %d %s, want the recent_login_required 401", resp.StatusCode, body)
	}
	if got := probe.calls.Load(); got != 0 {
		t.Errorf("the step-up handler ran %d times", got)
	}
}

func TestIntegrationTheConfiguredStepUpMaxAgeAndTheInjectedClockDecide(t *testing.T) {
	t.Parallel()
	const maxAge = 2 * time.Minute // not the default of 10 minutes
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, _, probe := f.stepUpServer(t, iss, clk, maxAge)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/test-step-up"

	tests := []struct {
		name     string
		authTime time.Duration
		ok       bool
	}{
		{"a login a minute ago", -time.Minute, true},
		{"a login exactly 2 minutes ago", -maxAge, true},
		{"a login 2 minutes and a second ago", -maxAge - time.Second, false},
		{"a login 3 minutes ago, which the default would admit", -3 * time.Minute, false},
	}
	for _, tt := range tests {
		resp, body := post(t, srv, probePath, stepUpToken(iss, clk, "ada", offset(tt.authTime)))
		if tt.ok != (resp.StatusCode == 200) || (!tt.ok && body != recentLoginBody) {
			t.Errorf("%s: %d %s, want ok = %t", tt.name, resp.StatusCode, body, tt.ok)
		}
	}

	// One token, and the clock moving: it is fresh until its age passes the window.
	raw := stepUpToken(iss, clk, "ada", offset(0))
	for _, step := range []struct {
		name    string
		advance time.Duration
		ok      bool
	}{
		{"at once", 0, true},
		{"a minute later", time.Minute, true},
		{"exactly the max age later", time.Minute, true},
		{"a second past the max age", time.Second, false},
	} {
		clk.advance(step.advance)
		resp, body := post(t, srv, probePath, raw)
		if step.ok != (resp.StatusCode == 200) || (!step.ok && body != recentLoginBody) {
			t.Errorf("same token, %s: %d %s, want ok = %t", step.name, resp.StatusCode, body, step.ok)
		}
	}
	if got := probe.calls.Load(); got != 2+3 {
		t.Errorf("the step-up handler ran %d times, want 5 (two of the first four requests, three of the last four)", got)
	}
}

// TestIntegrationTheTestOnlyStepUpRouteIsAbsentFromTheProductionHandler: the
// probe of the step-up tests is mounted through handlerFor and never through the
// production table, so on the production handler its path is an unknown route
// even for a person who has just logged in.
func TestIntegrationTheTestOnlyStepUpRouteIsAbsentFromTheProductionHandler(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, _ := f.idServer(t, iss, clk)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/" + stepUpProbeSegment
	resp, body := post(t, srv, probePath, idToken(iss, clk, "ada"))
	var doc errorDoc
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("body %q is not JSON: %v", body, err)
	}
	if resp.StatusCode != 404 || doc.Schema != "cohivela.error.v1" || doc.Error.Code != "not_found" || doc.Error.Details["rule"] != "no_such_route" {
		t.Errorf("POST %s = %d %s, want 404 not_found with rule no_such_route", stepUpProbeSegment, resp.StatusCode, body)
	}
}

func TestIntegrationAStepUpRefusalIsChargedToThePrincipalAndNotToTheAddress(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	srv, logs, probe := f.stepUpServer(t, iss, clk, DefaultStepUpMaxAge)
	probePath := "/v1/workspaces/" + f.ws.Slug + "/test-step-up"
	raw := stepUpToken(iss, clk, "ada", offset(-time.Hour)) // a login too old for the route
	statuses := map[int]int{}
	for range perPrincipalBurst + 2 { // the clock is frozen: no bucket refills
		resp, _ := post(t, srv, probePath, raw)
		statuses[resp.StatusCode]++
	}
	// The person is authenticated, so each refusal for a stale login is charged to
	// their limiter and the address gets its token back: all 40 of their burst are
	// answered, and the next two meet the principal's limit, which comes before the
	// step-up check. Were the refusals charged to the address, the 11th would be
	// refused before authentication.
	if statuses[401] != perPrincipalBurst || statuses[429] != 2 {
		t.Errorf("statuses = %v, want %d x 401 then 2 x 429", statuses, perPrincipalBurst)
	}
	var afterAuthentication int
	for _, l := range linesWithMsg(t, logs, "request") {
		if l["status"] == float64(429) && l["actor_id"] == f.human.PrincipalID.String() {
			afterAuthentication++
		}
	}
	if afterAuthentication != 2 {
		t.Errorf("%d of the 429s came after authentication, want 2", afterAuthentication)
	}
	if got := probe.calls.Load(); got != 0 {
		t.Errorf("the step-up handler ran %d times", got)
	}
}
