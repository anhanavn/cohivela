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
	logs := &syncBuffer{}
	h := NewHandler(Options{
		Services: f.svc, Ready: f.svc.Ready, Logger: slog.New(slog.NewJSONHandler(logs, nil)),
		Clock: newManualClock(), IDs: ids.UUIDv7{},
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, logs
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
