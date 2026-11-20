package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The tests of the tenancy routes of 09 §9.4 run the whole handler over HTTP
// against real PostgreSQL, with the fake issuer for the people (TEST-E2E-06).
// Each asserts the status, the Content-Type, the decoded schema of a success or
// the decoded error.code and details of a failure, and for a 401 its header and
// fixed body (TEST-E2E-07).

// tenancyCanary is put in every content field the routes take, a label, a reason
// and a display name, and must appear in no log line and no error body
// (TEST-NEG-08).
const tenancyCanary = "canary-5b1d7e90-content"

// reply is what the whole handler answered.
type reply struct {
	status int
	header http.Header
	body   string
}

// request is one call to the handler. path is below /v1/workspaces/{slug}.
type request struct {
	method, path, query string
	credential          string
	keys                []string // one Idempotency-Key header line for each
	contentType         string   // of the body; application/json when empty
	body                string
}

func jsonPost(path, credential, key, body string) request {
	return request{method: http.MethodPost, path: path, credential: credential, keys: []string{key}, body: body}
}

// tenancyAPI is a workspace behind the whole handler. Its human, ada, is linked
// to the fake issuer, so she acts with an ID token; grace is a second human with
// no identity; bot is an agent with a token and robot a service with one.
type tenancyAPI struct {
	f          fixture
	iss        *httpapitest.Issuer
	clk        *manualClock
	srv        *httptest.Server
	logs       *syncBuffer
	robot      tenancy.Principal
	robotToken tenancy.IssuedToken
}

func newTenancyAPI(t *testing.T) *tenancyAPI {
	t.Helper()
	f := newFixture(t)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	f.link(t, f.human.PrincipalID, iss.URL(), "ada")
	ctx := postgrestest.Context(t)
	robot, err := f.svc.Tenancy.AddPrincipal(ctx, f.human, tenancy.AddPrincipalInput{Handle: "robot", Kind: tenancy.KindService, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	robotToken, err := f.svc.Tenancy.IssueToken(ctx, f.human, tenancy.IssueTokenInput{PrincipalID: robot.ID, Label: "ci", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Tenancy.AddPrincipal(ctx, f.human, tenancy.AddPrincipalInput{Handle: "grace", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	srv, logs := f.idServer(t, iss, clk)
	return &tenancyAPI{f: f, iss: iss, clk: clk, srv: srv, logs: logs, robot: robot, robotToken: robotToken}
}

// fresh is an ID token of ada whose login is this second; login is one whose
// auth_time is offset from now, nil leaving the claim out.
func (h *tenancyAPI) fresh() string { return idToken(h.iss, h.clk, "ada") }

func (h *tenancyAPI) login(authTime *time.Duration) string {
	return stepUpToken(h.iss, h.clk, "ada", authTime)
}

// do sends r to the handler. The clock moves on a second first, so that the
// rate limits, which the injected clock drives, refill and never decide a test;
// the margins of the logins below are far wider than that second.
func (h *tenancyAPI) do(t *testing.T, r request) reply {
	t.Helper()
	h.clk.advance(time.Second)
	var body io.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
	}
	target := h.srv.URL + "/v1/workspaces/" + h.f.ws.Slug + r.path
	if r.query != "" {
		target += "?" + r.query
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if r.credential != "" {
		req.Header.Set("Authorization", "Bearer "+r.credential)
	}
	for _, k := range r.keys {
		req.Header.Add("Idempotency-Key", k)
	}
	if r.body != "" || r.contentType != "" {
		req.Header.Set("Content-Type", cmp.Or(r.contentType, "application/json"))
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

const jsonContentType = "application/json; charset=utf-8"

// success asserts a 200 whose body is the document of schema, and returns the
// decoded document.
func (r reply) success(t *testing.T, name, schema string) map[string]any {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("%s: status = %d %s, want 200", name, r.status, r.body)
	}
	if ct := r.header.Get("Content-Type"); ct != jsonContentType {
		t.Errorf("%s: Content-Type = %q, want %q", name, ct, jsonContentType)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(r.body), &doc); err != nil {
		t.Fatalf("%s: body %q is not JSON: %v", name, r.body, err)
	}
	if doc["schema"] != schema {
		t.Fatalf("%s: schema = %v, want %s", name, doc["schema"], schema)
	}
	return doc
}

// errorDoc is a decoded cohivela.error.v1.
type errorDoc struct {
	Schema string `json:"schema"`
	Error  struct {
		Code    string            `json:"code"`
		Message string            `json:"message"`
		Details map[string]string `json:"details"`
	} `json:"error"`
}

// failure asserts the status, the Content-Type, the decoded error.code and each
// of details, which are the field and rule the design names. A 401 also has its
// header; any other status has none. It returns the decoded document.
func (r reply) failure(t *testing.T, name string, status int, code string, details map[string]string) errorDoc {
	t.Helper()
	var doc errorDoc
	if r.status != status {
		t.Errorf("%s: status = %d %s, want %d %s", name, r.status, r.body, status, code)
		return doc
	}
	if ct := r.header.Get("Content-Type"); ct != jsonContentType {
		t.Errorf("%s: Content-Type = %q, want %q", name, ct, jsonContentType)
	}
	if err := json.Unmarshal([]byte(r.body), &doc); err != nil {
		t.Errorf("%s: body %q is not JSON: %v", name, r.body, err)
		return doc
	}
	if doc.Schema != "cohivela.error.v1" || doc.Error.Code != code {
		t.Errorf("%s: error document = %s, want schema cohivela.error.v1 and code %s", name, r.body, code)
	}
	for k, v := range details {
		if doc.Error.Details[k] != v {
			t.Errorf("%s: details[%s] = %q in %s, want %q", name, k, doc.Error.Details[k], r.body, v)
		}
	}
	wantChallenge := ""
	if status == 401 {
		wantChallenge = "Bearer"
	}
	if got := r.header.Get("WWW-Authenticate"); got != wantChallenge {
		t.Errorf("%s: WWW-Authenticate = %q, want %q", name, got, wantChallenge)
	}
	return doc
}

// recentLogin asserts the one 401 of a stale login: its fixed body and header.
func (r reply) recentLogin(t *testing.T, name string) {
	t.Helper()
	if r.status != 401 || r.body != recentLoginBody || r.header.Get("WWW-Authenticate") != "Bearer" || r.header.Get("Content-Type") != jsonContentType {
		t.Errorf("%s: %d %s (WWW-Authenticate %q), want the recent_login_required 401", name, r.status, r.body, r.header.Get("WWW-Authenticate"))
		return
	}
	r.failure(t, name, 401, "unauthenticated", map[string]string{"rule": "recent_login_required"})
}

// state is what a failed request must leave as it was: the principals and
// tokens of the workspace, as the services list them, with who is disabled and
// what is revoked, and the rows no list shows: the linked identities and the
// idempotency keys that were claimed.
type state struct {
	principals []string // handle, with "!" after a disabled one
	tokens     []string // ID, with "!" after a revoked one
	identities int
	keys       int
}

func (h *tenancyAPI) snapshot(t *testing.T) state { return snapshotOf(t, h.f) }

func snapshotOf(t *testing.T, f fixture) state {
	t.Helper()
	ctx := postgrestest.Context(t)
	ps, err := f.svc.Tenancy.ListPrincipals(ctx, f.human)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := f.svc.Tenancy.ListTokens(ctx, f.human)
	if err != nil {
		t.Fatal(err)
	}
	var s state
	for _, p := range ps {
		s.principals = append(s.principals, p.Handle+marked(p.DisabledAt != nil))
	}
	for _, tk := range ts {
		s.tokens = append(s.tokens, tk.ID.String()+marked(tk.Revocation != nil))
	}
	err = postgrestest.In(f.pool, f.ws.ID).QueryRow(ctx, `SELECT
		(SELECT count(*) FROM identities WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, f.ws.ID).Scan(&s.identities, &s.keys)
	if err != nil {
		t.Fatalf("count identities and idempotency keys: %v", err)
	}
	return s
}

// marked is the "!" of a disabled principal or a revoked token in a state.
func marked(yes bool) string {
	if yes {
		return "!"
	}
	return ""
}

func (h *tenancyAPI) wantUnchanged(t *testing.T, name string, before state) {
	t.Helper()
	if after := h.snapshot(t); !reflect.DeepEqual(after, before) {
		t.Errorf("%s: the workspace changed: now %v, was %v", name, after, before)
	}
}

// requestLog returns the log line of the last request.
func (h *tenancyAPI) requestLog(t *testing.T) map[string]any {
	t.Helper()
	lines := linesWithMsg(t, h.logs, "request")
	if len(lines) == 0 {
		t.Fatal("no request line was logged")
	}
	return lines[len(lines)-1]
}

// keysOf returns the field names of a decoded document, sorted.
func keysOf(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func wantKeys(t *testing.T, name string, doc map[string]any, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := keysOf(doc); !slices.Equal(got, want) {
		t.Errorf("%s: fields = %v, want %v", name, got, want)
	}
}

// asDocument returns what the CLI's --json prints for v, decoded, so that a
// route's document can be compared field by field with it.
func asDocument(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func parseTime(t *testing.T, v any) time.Time {
	t.Helper()
	s, _ := v.(string)
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("%v is not a time: %v", v, err)
	}
	return at
}

const principalFields = "id kind handle display_name disabled_at created_at"

func TestIntegrationGETPrincipalsListsEveryPrincipalByHandle(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	ctx := postgrestest.Context(t)
	old, err := h.f.svc.Tenancy.AddPrincipal(ctx, h.f.human, tenancy.AddPrincipalInput{Handle: "old", Kind: tenancy.KindAgent, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.svc.Tenancy.DisablePrincipal(ctx, h.f.human, tenancy.DisablePrincipalInput{PrincipalID: old.ID, Reason: "left", IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	ps, err := h.f.svc.Tenancy.ListPrincipals(ctx, h.f.human)
	if err != nil {
		t.Fatal(err)
	}
	want := asDocument(t, wire.NewPrincipals(ps))

	// Any kind may list, and a list is no step-up operation: the stale login of a
	// person is as good as a fresh one.
	for _, c := range []struct{ who, credential string }{
		{"a person with a fresh login", h.fresh()},
		{"a person whose login is an hour old", h.login(offset(-time.Hour))},
		{"a person whose ID token has no auth_time", h.login(nil)},
		{"an agent", h.f.token.Secret},
		{"a service", h.robotToken.Secret},
	} {
		res := h.do(t, request{method: http.MethodGet, path: "/principals", credential: c.credential})
		doc := res.success(t, c.who, "cohivela.principals.v1")
		wantKeys(t, c.who, doc, "schema", "principals")
		list, _ := doc["principals"].([]any)
		var handles []string
		for _, e := range list {
			p, _ := e.(map[string]any)
			wantKeys(t, c.who+": a principal", p, strings.Fields(principalFields)...)
			handles = append(handles, p["handle"].(string))
			if disabled := p["disabled_at"] != nil; disabled != (p["handle"] == "old") {
				t.Errorf("%s: %v has disabled_at %v", c.who, p["handle"], p["disabled_at"])
			}
		}
		// By handle, with the disabled principal included, as the CLI lists them.
		if !slices.Equal(handles, []string{"ada", "bot", "grace", "old", "robot"}) {
			t.Errorf("%s: handles = %v, want ada bot grace old robot", c.who, handles)
		}
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("%s: the document differs from the CLI's:\n got %v\nwant %v", c.who, doc, want)
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/principals" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}

	// Only a route's own query parameters are accepted, and this one lists none.
	before := h.snapshot(t)
	res := h.do(t, request{method: http.MethodGet, path: "/principals", query: "limit=1", credential: h.fresh()})
	res.failure(t, "an unknown query parameter", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	res = h.do(t, request{method: http.MethodGet, path: "/principals", query: "%zz", credential: h.fresh()})
	res.failure(t, "a query that does not parse", 400, "invalid", map[string]string{"field": "query", "rule": "malformed"})
	// A GET never reads its body.
	res = h.do(t, request{method: http.MethodGet, path: "/principals", credential: h.fresh(), body: "not json", contentType: "text/plain"})
	res.success(t, "a GET with a body", "cohivela.principals.v1")
	h.wantUnchanged(t, "the refused queries", before)
}

func TestIntegrationPOSTPrincipalsAddsAPrincipalAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	key := uuid.NewString()
	body := `{"handle":"newbie","kind":"agent","display_name":"New ` + tenancyCanary + `"}`
	first := h.do(t, jsonPost("/principals", h.fresh(), key, body))
	doc := first.success(t, "add", "cohivela.principal.v1")
	wantKeys(t, "add", doc, append(strings.Fields(principalFields), "schema", "idempotency_key")...)
	if doc["handle"] != "newbie" || doc["kind"] != "agent" || doc["display_name"] != "New "+tenancyCanary ||
		doc["idempotency_key"] != key || doc["disabled_at"] != nil {
		t.Errorf("add = %s", first.body)
	}
	ps, err := h.f.svc.Tenancy.ListPrincipals(postgrestest.Context(t), h.f.human)
	if err != nil {
		t.Fatal(err)
	}
	var created tenancy.Principal
	for _, p := range ps {
		if p.Handle == "newbie" {
			created = p
		}
	}
	if want := asDocument(t, wire.NewPrincipal(created, key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/principals" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	before := h.snapshot(t)

	// A replay is a 200 with the same document, not a second principal.
	replay := h.do(t, jsonPost("/principals", h.fresh(), key, body))
	replay.success(t, "replay", "cohivela.principal.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantUnchanged(t, "replay", before)

	// The display name defaults to the handle.
	plain := h.do(t, jsonPost("/principals", h.fresh(), uuid.NewString(), `{"handle":"plain","kind":"service"}`)).
		success(t, "no display name", "cohivela.principal.v1")
	if plain["display_name"] != "plain" || plain["kind"] != "service" {
		t.Errorf("no display name = %v, want the handle as display_name", plain)
	}
	before = h.snapshot(t)

	h.do(t, jsonPost("/principals", h.fresh(), key, `{"handle":"other","kind":"agent"}`)).
		failure(t, "the same key, another body", 409, "idempotency_conflict", nil)
	h.wantUnchanged(t, "the same key, another body", before)
	h.do(t, jsonPost("/principals", h.fresh(), uuid.NewString(), body)).
		failure(t, "a handle that is taken", 409, "conflict", nil)
	h.wantUnchanged(t, "a handle that is taken", before)

	for _, tc := range []struct {
		name, body, field, rule string
	}{
		{"no handle", `{"kind":"agent"}`, "handle", "required"},
		{"an empty handle", `{"handle":"","kind":"agent"}`, "handle", "required"},
		{"no kind", `{"handle":"x1"}`, "kind", "required"},
		{"neither", `{}`, "handle", "required"},
		{"a null document", `null`, "handle", "required"},
		{"a kind that does not exist", `{"handle":"x1","kind":"robot"}`, "kind", "unknown_kind"},
		{"a handle that is not one", `{"handle":"Bad Handle","kind":"agent"}`, "handle", "format"},
		{"a display name that is too long", `{"handle":"x1","kind":"agent","display_name":"` + strings.Repeat("n", 201) + `"}`, "display_name", "max_chars"},
	} {
		res := h.do(t, jsonPost("/principals", h.fresh(), uuid.NewString(), tc.body))
		res.failure(t, tc.name, 400, "invalid", map[string]string{"field": tc.field, "rule": tc.rule})
	}
	h.wantUnchanged(t, "the requests the server refused", before)

	// Nothing the client wrote, content least of all, reaches a log line.
	if strings.Contains(h.logs.String(), tenancyCanary) {
		t.Errorf("the log holds the display name:\n%s", h.logs)
	}
}

func TestIntegrationPOSTPrincipalDisableDisablesOnceAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	key := uuid.NewString()
	body := `{"reason":"left ` + tenancyCanary + `"}`
	first := h.do(t, jsonPost("/principals/bot/disable", h.fresh(), key, body))
	doc := first.success(t, "disable", "cohivela.principal.v1")
	wantKeys(t, "disable", doc, append(strings.Fields(principalFields), "schema", "idempotency_key")...)
	if doc["handle"] != "bot" || doc["id"] != h.f.agent.ID.String() || doc["idempotency_key"] != key || doc["disabled_at"] == nil {
		t.Errorf("disable = %s", first.body)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/principals/{handle}/disable" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	// The principal cannot act any more.
	h.do(t, request{method: http.MethodGet, path: "/me", credential: h.f.token.Secret}).failure(t, "the disabled agent's token", 401, "unauthenticated", nil)
	before := h.snapshot(t)

	replay := h.do(t, jsonPost("/principals/bot/disable", h.fresh(), key, body))
	replay.success(t, "replay", "cohivela.principal.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantUnchanged(t, "replay", before)

	h.do(t, jsonPost("/principals/bot/disable", h.fresh(), key, `{"reason":"another"}`)).
		failure(t, "the same key, another reason", 409, "idempotency_conflict", nil)
	h.do(t, jsonPost("/principals/bot/disable", h.fresh(), uuid.NewString(), body)).
		failure(t, "a principal that is already disabled", 409, "conflict", map[string]string{"rule": "already_disabled"})
	h.wantUnchanged(t, "the refused disables", before)

	for _, tc := range []struct {
		name, path, body, field, rule string
		status                        int
		code                          string
	}{
		{"no reason", "/principals/robot/disable", `{}`, "reason", "required", 400, "invalid"},
		{"an empty reason", "/principals/robot/disable", `{"reason":""}`, "reason", "required", 400, "invalid"},
		{"a reason that is too long", "/principals/robot/disable", `{"reason":"` + strings.Repeat("r", 8193) + `"}`, "reason", "max_bytes", 400, "invalid"},
		{"a handle that is not one", "/principals/Bad%20Handle/disable", body, "handle", "format", 400, "invalid"},
		{"a handle nobody has", "/principals/nobody/disable", body, "handle", "no_such_principal", 404, "not_found"},
	} {
		res := h.do(t, jsonPost(tc.path, h.fresh(), uuid.NewString(), tc.body))
		res.failure(t, tc.name, tc.status, tc.code, map[string]string{"field": tc.field, "rule": tc.rule})
		if strings.Contains(res.body, tenancyCanary) {
			t.Errorf("%s: the error holds the reason: %s", tc.name, res.body)
		}
	}
	h.wantUnchanged(t, "the refused disables", before)

	// With grace disabled, ada is the last active human, whom no one disables.
	h.do(t, jsonPost("/principals/grace/disable", h.fresh(), uuid.NewString(), body)).success(t, "disable grace", "cohivela.principal.v1")
	before = h.snapshot(t)
	h.do(t, jsonPost("/principals/ada/disable", h.fresh(), uuid.NewString(), body)).
		failure(t, "the last active human", 409, "conflict", map[string]string{"rule": "last_active_human"})
	h.wantUnchanged(t, "the last active human", before)
	if strings.Contains(h.logs.String(), tenancyCanary) {
		t.Errorf("the log holds the reason:\n%s", h.logs)
	}
}

func TestIntegrationPOSTPrincipalIdentitiesLinksAnIdentityOfTheConfiguredIssuer(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	ctx := postgrestest.Context(t)
	slug, issuer := h.f.ws.Slug, h.iss.URL()
	key := uuid.NewString()
	body := `{"issuer":"` + issuer + `","subject":"ada-second-` + tenancyCanary + `"}`
	grace, err := h.f.svc.Tenancy.PrincipalByHandle(ctx, h.f.human, "grace")
	if err != nil {
		t.Fatal(err)
	}
	subject := "grace-" + tenancyCanary
	body = strings.Replace(body, "ada-second-", "grace-", 1)
	first := h.do(t, jsonPost("/principals/grace/identities", h.fresh(), key, body))
	doc := first.success(t, "link", "cohivela.identity.v1")
	wantKeys(t, "link", doc, "schema", "idempotency_key", "principal_id", "issuer", "subject", "created_by", "created_at")
	if doc["principal_id"] != grace.ID.String() || doc["issuer"] != issuer || doc["subject"] != subject ||
		doc["created_by"] != h.f.human.PrincipalID.String() || doc["idempotency_key"] != key {
		t.Errorf("link = %s", first.body)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/principals/{handle}/identities" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	// The identity works: its subject now logs in as grace.
	if actor, err := h.f.svc.Tenancy.AuthenticateIdentity(ctx, slug, issuer, subject); err != nil || actor.PrincipalID != grace.ID {
		t.Errorf("AuthenticateIdentity = (%v, %v), want grace", actor, err)
	}
	res := h.do(t, request{method: http.MethodGet, path: "/me", credential: idToken(h.iss, h.clk, subject)})
	if me := res.success(t, "GET /me with the new identity", "cohivela.me.v1"); me["principal"].(map[string]any)["handle"] != "grace" {
		t.Errorf("GET /me with the new identity = %s", res.body)
	}

	replay := h.do(t, jsonPost("/principals/grace/identities", h.fresh(), key, body))
	replay.success(t, "replay", "cohivela.identity.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	linked := h.snapshot(t)
	h.do(t, jsonPost("/principals/grace/identities", h.fresh(), key, `{"issuer":"`+issuer+`","subject":"another"}`)).
		failure(t, "the same key, another subject", 409, "idempotency_conflict", nil)
	h.do(t, jsonPost("/principals/grace/identities", h.fresh(), uuid.NewString(), body)).
		failure(t, "an identity that is linked already", 409, "conflict", nil)
	h.do(t, jsonPost("/principals/ada/identities", h.fresh(), uuid.NewString(), `{"issuer":"`+issuer+`","subject":"ada-second"}`)).
		failure(t, "a person who has an identity of this issuer", 409, "conflict", map[string]string{"rule": "principal_has_identity_of_issuer"})
	h.wantUnchanged(t, "the conflicts of linking an identity", linked)

	// Over HTTP the issuer must be COHIVELA_OIDC_ISSUER, string for string
	// (09 §9.4): the server accepts only its tokens, so nothing else is written.
	if _, err := h.f.svc.Tenancy.AddPrincipal(ctx, h.f.human, tenancy.AddPrincipalInput{Handle: "heidi", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	before := h.snapshot(t)
	mismatchKey := uuid.NewString()
	for _, other := range []string{issuer + "/", "https://other.example", "https://" + strings.TrimPrefix(issuer, "https://") + "?x=1", strings.ToUpper(issuer)} {
		res := h.do(t, jsonPost("/principals/heidi/identities", h.fresh(), mismatchKey, `{"issuer":"`+other+`","subject":"mallory"}`))
		res.failure(t, "an issuer that is not the configured one: "+other, 400, "invalid", map[string]string{"field": "issuer", "rule": "issuer_mismatch"})
		if strings.Contains(res.body, other) {
			t.Errorf("the error echoes the issuer: %s", res.body)
		}
		if _, err := h.f.svc.Tenancy.AuthenticateIdentity(ctx, slug, other, "mallory"); errs.KindOf(err) != errs.Unauthenticated {
			t.Errorf("AuthenticateIdentity(%q, mallory) = %v, want unauthenticated: nothing was written", other, err)
		}
	}
	h.wantUnchanged(t, "an issuer mismatch", before)
	// The key was not claimed by the refused requests.
	h.do(t, jsonPost("/principals/heidi/identities", h.fresh(), mismatchKey, `{"issuer":"`+issuer+`","subject":"mallory"}`)).
		success(t, "the key of a refused request, used again", "cohivela.identity.v1")

	before = h.snapshot(t)
	for _, tc := range []struct {
		name, path, body  string
		status            int
		code, field, rule string
	}{
		{"no issuer", "/principals/grace/identities", `{"subject":"s"}`, 400, "invalid", "issuer", "required"},
		{"no subject", "/principals/grace/identities", `{"issuer":"` + issuer + `"}`, 400, "invalid", "subject", "required"},
		{"a subject that is too long", "/principals/grace/identities", `{"issuer":"` + issuer + `","subject":"` + strings.Repeat("s", 256) + `"}`, 400, "invalid", "subject", "max_chars"},
		{"an agent", "/principals/bot/identities", `{"issuer":"` + issuer + `","subject":"s"}`, 400, "invalid", "handle", "human_principal"},
		{"a handle nobody has", "/principals/nobody/identities", `{"issuer":"` + issuer + `","subject":"s"}`, 404, "not_found", "handle", "no_such_principal"},
	} {
		h.do(t, jsonPost(tc.path, h.fresh(), uuid.NewString(), tc.body)).
			failure(t, tc.name, tc.status, tc.code, map[string]string{"field": tc.field, "rule": tc.rule})
	}
	h.wantUnchanged(t, "the refused identity links", before)
	if strings.Contains(h.logs.String(), tenancyCanary) {
		t.Errorf("the log holds the subject:\n%s", h.logs)
	}
}

func TestIntegrationGETTokensListsTheWorkspacesTokensNeverTheirSecrets(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	ctx := postgrestest.Context(t)
	revoked, err := h.f.svc.Tenancy.IssueToken(ctx, h.f.human, tenancy.IssueTokenInput{PrincipalID: h.f.agent.ID, Label: "old", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.svc.Tenancy.RevokeToken(ctx, h.f.human, revoked.ID); err != nil {
		t.Fatal(err)
	}
	ts, err := h.f.svc.Tenancy.ListTokens(ctx, h.f.human)
	if err != nil {
		t.Fatal(err)
	}
	want := asDocument(t, wire.NewTokens(ts))

	// A list is no step-up operation, but only a person may list (03 §3.7).
	for _, credential := range []string{h.fresh(), h.login(offset(-time.Hour))} {
		res := h.do(t, request{method: http.MethodGet, path: "/tokens", credential: credential})
		doc := res.success(t, "list", "cohivela.tokens.v1")
		wantKeys(t, "list", doc, "schema", "tokens")
		list, _ := doc["tokens"].([]any)
		if len(list) != 3 {
			t.Fatalf("%d tokens, want 3 (revoked ones included): %s", len(list), res.body)
		}
		for _, e := range list {
			tk, _ := e.(map[string]any)
			wantKeys(t, "a token", tk, "id", "principal_id", "holder_kind", "label", "created_by", "created_at", "expires_at", "revocation")
		}
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
		}
		for _, secret := range []string{h.f.token.Secret, h.robotToken.Secret, revoked.Secret} {
			if strings.Contains(res.body, secret) || strings.Contains(res.body, secret[len(secret)-20:]) {
				t.Errorf("the list holds a token's secret: %s", res.body)
			}
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/tokens" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}

	before := h.snapshot(t)
	for _, c := range []struct{ who, credential, kind string }{
		{"an agent", h.f.token.Secret, "agent"},
		{"a service", h.robotToken.Secret, "service"},
	} {
		res := h.do(t, request{method: http.MethodGet, path: "/tokens", credential: c.credential})
		res.failure(t, c.who, 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
	}
	h.do(t, request{method: http.MethodGet, path: "/tokens", query: "state=open", credential: h.fresh()}).
		failure(t, "an unknown query parameter", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	h.wantUnchanged(t, "the refused lists", before)
}

func TestIntegrationPOSTTokensIssuesATokenWhoseSecretIsShownOnce(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	key := uuid.NewString()
	body := `{"holder":"bot","label":"deploy ` + tenancyCanary + `","expires_in":"30d"}`
	first := h.do(t, jsonPost("/tokens", h.fresh(), key, body))
	doc := first.success(t, "issue", "cohivela.token.v1")
	wantKeys(t, "issue", doc, "schema", "idempotency_key", "id", "principal_id", "holder_kind", "label", "created_by", "created_at",
		"expires_at", "revocation", "secret", "secret_shown")
	secret, _ := doc["secret"].(string)
	if id, _, ok := tenancy.ParseToken(secret); !ok || id.String() != doc["id"] || doc["secret_shown"] != true || doc["idempotency_key"] != key ||
		doc["principal_id"] != h.f.agent.ID.String() || doc["holder_kind"] != "agent" || doc["label"] != "deploy "+tenancyCanary ||
		doc["created_by"] != h.f.human.PrincipalID.String() || doc["revocation"] != nil {
		t.Errorf("issue = %s", redact(first.body, secret))
	}
	if life := parseTime(t, doc["expires_at"]).Sub(parseTime(t, doc["created_at"])); life != 30*24*time.Hour {
		t.Errorf("lifetime = %v, want 30 days", life)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/tokens" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}

	// The secret is the agent's credential.
	res := h.do(t, request{method: http.MethodGet, path: "/me", credential: secret})
	if me := res.success(t, "GET /me with the new token", "cohivela.me.v1"); me["principal"].(map[string]any)["handle"] != "bot" {
		t.Errorf("GET /me with the new token = %s", res.body)
	}
	before := h.snapshot(t)

	// A replay is a 200 with the token but not its secret, which was shown once.
	replay := h.do(t, jsonPost("/tokens", h.fresh(), key, body))
	again := replay.success(t, "replay", "cohivela.token.v1")
	if _, has := again["secret"]; has || again["secret_shown"] != false {
		t.Errorf("replay = %s, want no secret and secret_shown false", redact(replay.body, secret))
	}
	if strings.Contains(replay.body, secret) {
		t.Errorf("the replay holds the secret")
	}
	wantSame := maps.Clone(doc)
	delete(wantSame, "secret")
	wantSame["secret_shown"] = false
	if !reflect.DeepEqual(again, wantSame) {
		t.Errorf("replay = %v, want the first document without its secret %v", again, wantSame)
	}
	h.wantUnchanged(t, "replay", before)

	h.do(t, jsonPost("/tokens", h.fresh(), key, `{"holder":"bot","label":"another"}`)).
		failure(t, "the same key, another label", 409, "idempotency_conflict", nil)
	h.wantUnchanged(t, "the same key, another label", before)

	// The lifetime is 90 days when none is given, and a Go duration is accepted.
	def := h.do(t, jsonPost("/tokens", h.fresh(), uuid.NewString(), `{"holder":"robot","label":"default"}`)).success(t, "default lifetime", "cohivela.token.v1")
	if life := parseTime(t, def["expires_at"]).Sub(parseTime(t, def["created_at"])); life != 90*24*time.Hour || def["holder_kind"] != "service" {
		t.Errorf("default token: lifetime %v, holder_kind %v, want 90 days and service", life, def["holder_kind"])
	}
	dur := h.do(t, jsonPost("/tokens", h.fresh(), uuid.NewString(), `{"holder":"bot","label":"duration","expires_in":"48h"}`)).success(t, "a Go duration", "cohivela.token.v1")
	if life := parseTime(t, dur["expires_at"]).Sub(parseTime(t, dur["created_at"])); life != 48*time.Hour {
		t.Errorf("lifetime = %v, want 48h", life)
	}
	before = h.snapshot(t)

	for _, tc := range []struct {
		name, body        string
		status            int
		code, field, rule string
	}{
		{"no holder", `{"label":"x"}`, 400, "invalid", "holder", "required"},
		{"no label", `{"holder":"bot"}`, 400, "invalid", "label", "required"},
		{"an empty label", `{"holder":"bot","label":""}`, 400, "invalid", "label", "required"},
		{"a label that is too long", `{"holder":"bot","label":"` + strings.Repeat("l", 201) + `"}`, 400, "invalid", "label", "max_chars"},
		{"an empty lifetime", `{"holder":"bot","label":"x","expires_in":""}`, 400, "invalid", "expires_in", "days_or_duration"},
		{"a lifetime that is not one", `{"holder":"bot","label":"x","expires_in":"soon"}`, 400, "invalid", "expires_in", "days_or_duration"},
		{"a lifetime of zero days", `{"holder":"bot","label":"x","expires_in":"0d"}`, 400, "invalid", "expires_in", "days_or_duration"},
		{"a lifetime over a year", `{"holder":"bot","label":"x","expires_in":"366d"}`, 400, "invalid", "expires_in", "max_365_days"},
		{"a lifetime under a day", `{"holder":"bot","label":"x","expires_in":"12h"}`, 400, "invalid", "expires_in", "min_1_day"},
		{"a lifetime that is a number", `{"holder":"bot","label":"x","expires_in":30}`, 400, "invalid", "body", "malformed"},
		{"a holder that is not a handle", `{"holder":"Bad Handle","label":"x"}`, 400, "invalid", "holder", "format"},
		{"a holder nobody has", `{"holder":"nobody","label":"x"}`, 404, "not_found", "holder", "no_such_principal"},
		{"a person as the holder", `{"holder":"ada","label":"x"}`, 400, "invalid", "holder", "agent_or_service_principal"},
		{"the field of a CLI flag", `{"handle":"bot","label":"x"}`, 400, "invalid", "body", "malformed"},
	} {
		res := h.do(t, jsonPost("/tokens", h.fresh(), uuid.NewString(), tc.body))
		res.failure(t, tc.name, tc.status, tc.code, map[string]string{"field": tc.field, "rule": tc.rule})
		if strings.Contains(res.body, tenancyCanary) {
			t.Errorf("%s: the error holds the label: %s", tc.name, res.body)
		}
	}
	h.wantUnchanged(t, "the refused requests", before)

	// A disabled holder gets no token.
	if _, err := h.f.svc.Tenancy.DisablePrincipal(postgrestest.Context(t), h.f.human, tenancy.DisablePrincipalInput{
		PrincipalID: h.robot.ID, Reason: "left", IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	before = h.snapshot(t)
	h.do(t, jsonPost("/tokens", h.fresh(), uuid.NewString(), `{"holder":"robot","label":"x"}`)).
		failure(t, "a disabled holder", 400, "invalid", map[string]string{"field": "holder", "rule": "principal_disabled"})
	h.wantUnchanged(t, "a disabled holder", before)

	// The secret, its parts and the label reach no log line. A failure names the
	// candidate by its position, never by its text: three of the four are the
	// token's secret.
	logs := h.logs.String()
	for i, leak := range []string{secret, secret[len(secret)-20:], secret[strings.LastIndex(secret, "_")+1:], tenancyCanary} {
		if strings.Contains(logs, leak) {
			t.Errorf("a log line holds candidate %d (0: the secret, 1 and 2: parts of it, 3: the label)", i)
		}
	}
}

// redact hides secret in a document that is printed on a failure.
func redact(doc, secret string) string {
	if secret == "" {
		return doc
	}
	return strings.ReplaceAll(doc, secret, "<secret>")
}

func TestIntegrationPOSTTokenRevokeRevokesAndRevokingAgainReturnsTheRevocation(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	id := h.f.token.ID.String()
	path := "/tokens/" + id + "/revoke"
	post := func(r request) reply { r.method = http.MethodPost; r.path = cmp.Or(r.path, path); return h.do(t, r) }

	first := post(request{credential: h.fresh()})
	doc := first.success(t, "revoke", "cohivela.token.revocation.v1")
	wantKeys(t, "revoke", doc, "schema", "token_id", "revoked_by", "revoked_at")
	if doc["token_id"] != id || doc["revoked_by"] != h.f.human.PrincipalID.String() {
		t.Errorf("revoke = %s", first.body)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/tokens/{id}/revoke" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	rev, err := h.f.svc.Tenancy.RevokeToken(postgrestest.Context(t), h.f.human, h.f.token.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := asDocument(t, wire.NewRevocation(rev)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	// The token no longer authenticates.
	h.do(t, request{method: http.MethodGet, path: "/me", credential: h.f.token.Secret}).failure(t, "the revoked token", 401, "unauthenticated", nil)
	before := h.snapshot(t)

	// Revoking is naturally idempotent: it needs no key and returns the revocation
	// that exists, whatever Idempotency-Key lines the request carries.
	for _, keys := range [][]string{nil, {uuid.NewString()}, {"k-1", "k-2"}} {
		again := post(request{credential: h.fresh(), keys: keys})
		again.success(t, "revoke again", "cohivela.token.revocation.v1")
		if again.body != first.body {
			t.Errorf("revoke again (%d key lines) = %s, want the first document %s", len(keys), again.body, first.body)
		}
	}
	h.wantUnchanged(t, "revoke again", before)

	// It takes no document: any body is refused, whatever its content type.
	for _, b := range []request{
		{body: "{}"}, {body: "\n"}, {body: "x", contentType: "text/plain"},
		{body: `{"token_id":"` + id + `"}`},
	} {
		b.credential = h.fresh()
		post(b).failure(t, "a body: "+b.body, 400, "invalid", map[string]string{"field": "body", "rule": "unexpected"})
	}
	post(request{credential: h.fresh(), query: "force=1"}).
		failure(t, "an unknown query parameter", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})

	// The id of a token is a UUID, in its canonical form.
	for _, bad := range []string{"not-a-uuid", "latest", strings.ReplaceAll(id, "-", ""), "urn:uuid:" + id, id + "0", "%7B" + id + "%7D"} {
		post(request{path: "/tokens/" + bad + "/revoke", credential: h.fresh()}).
			failure(t, "a token id of "+bad, 400, "invalid", map[string]string{"field": "token_id", "rule": "uuid"})
	}
	h.wantUnchanged(t, "the refused revokes", before)

	// An unknown token is 404, and so is a token of another workspace, which is
	// not revoked (TEST-NEG-01).
	other := newFixture(t)
	otherBefore := snapshotOf(t, other)
	for name, unknown := range map[string]string{"a token nobody issued": uuid.NewString(), "a token of another workspace": other.token.ID.String()} {
		post(request{path: "/tokens/" + unknown + "/revoke", credential: h.fresh()}).
			failure(t, name, 404, "not_found", map[string]string{"rule": "no_such_token"})
	}
	if ts, err := other.svc.Tenancy.ListTokens(postgrestest.Context(t), other.human); err != nil || len(ts) != 1 || ts[0].Revocation != nil {
		t.Errorf("the other workspace's tokens = (%v, %v), want its one token not revoked", ts, err)
	}
	// An unknown method on the route is an unknown route.
	h.do(t, request{method: http.MethodGet, path: path, credential: h.fresh()}).
		failure(t, "GET on a POST route", 404, "not_found", map[string]string{"rule": "no_such_route"})
	h.wantUnchanged(t, "the revokes of tokens that are not this workspace's", before)
	if got := snapshotOf(t, other); !reflect.DeepEqual(got, otherBefore) {
		t.Errorf("the other workspace changed: now %v, was %v", got, otherBefore)
	}
}

// The five step-up routes, each with a request that is valid in every respect
// but its caller (03 §3.7): the person's login, the kind of the caller and
// nothing else decide the answer.
func (h *tenancyAPI) stepUpRoutes() []struct {
	name, path, body string
	keyed            bool
} {
	return []struct {
		name, path, body string
		keyed            bool
	}{
		{"add a principal", "/principals", `{"handle":"never","kind":"agent"}`, true},
		{"link an identity", "/principals/grace/identities", `{"issuer":"` + h.iss.URL() + `","subject":"never"}`, true},
		{"issue a token", "/tokens", `{"holder":"bot","label":"never"}`, true},
		{"revoke a token", "/tokens/" + h.f.token.ID.String() + "/revoke", "", false},
		// Last, because it disables bot, whom the routes above name.
		{"disable a principal", "/principals/bot/disable", `{"reason":"never"}`, true},
	}
}

func (h *tenancyAPI) stepUpRequest(path, body string, keyed bool, credential string) request {
	r := request{method: http.MethodPost, path: path, credential: credential, body: body}
	if keyed {
		r.keys = []string{uuid.NewString()}
	}
	return r
}

func TestIntegrationAnAgentOrServiceOnAStepUpRouteIsForbiddenAndNothingIsWritten(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)
	for _, c := range []struct{ kind, credential string }{{"agent", h.f.token.Secret}, {"service", h.robotToken.Secret}} {
		for _, rt := range h.stepUpRoutes() {
			res := h.do(t, h.stepUpRequest(rt.path, rt.body, rt.keyed, c.credential))
			// The step-up check of the adapter answers, before the service's own check
			// of the kind: its operation is in the message.
			doc := res.failure(t, c.kind+" on "+rt.name, 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
			if want := "httpapi.requireStepUp (actor_kind=" + c.kind + " rule=kind_not_allowed)"; doc.Error.Message != want {
				t.Errorf("%s on %s: message = %q, want %q", c.kind, rt.name, doc.Error.Message, want)
			}
			// Nothing of the request has been read by then: no key, no document, no
			// well-formed path is needed to be refused.
			res = h.do(t, request{method: http.MethodPost, path: rt.path, credential: c.credential, body: "not json", contentType: "text/plain", query: "x=1"})
			res.failure(t, c.kind+" on "+rt.name+", with a request that is not valid", 403, "forbidden", map[string]string{"rule": "kind_not_allowed"})
		}
	}
	h.wantUnchanged(t, "the refused requests", before)
	if _, err := h.f.svc.Tenancy.AuthenticateToken(postgrestest.Context(t), h.f.ws.Slug, h.f.token.Secret); err != nil {
		t.Errorf("the agent's token was revoked by the refused request: %v", err)
	}
}

func TestIntegrationEveryStepUpTenancyRouteNeedsARecentLoginOfThePerson(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)
	for _, lg := range []struct {
		name     string
		authTime *time.Duration
	}{
		{"a login an hour ago", offset(-time.Hour)},
		{"an ID token with no auth_time", nil},
		{"a login two minutes in the future", offset(2 * time.Minute)},
	} {
		for _, rt := range h.stepUpRoutes() {
			name := rt.name + " with " + lg.name
			h.do(t, h.stepUpRequest(rt.path, rt.body, rt.keyed, h.login(lg.authTime))).recentLogin(t, name)
			// Nothing of the request has been read by then.
			h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.login(lg.authTime), body: "not json", contentType: "text/plain", query: "x=1"}).
				recentLogin(t, name+", with a request that is not valid")
		}
	}
	h.wantUnchanged(t, "the refused requests", before)
	for _, line := range linesWithMsg(t, h.logs, "request") {
		if line["status"] == float64(401) && (line["failure_reason"] != "recent_login_required" || line["actor_kind"] != "human") {
			t.Errorf("request line = %v, want the reason recent_login_required of a person", line)
		}
	}

	// The same person with a fresh login is let through every one of them.
	for _, rt := range h.stepUpRoutes() {
		res := h.do(t, h.stepUpRequest(rt.path, rt.body, rt.keyed, h.fresh()))
		if res.status != 200 {
			t.Errorf("%s with a fresh login = %d %s, want 200", rt.name, res.status, res.body)
		}
	}
}

func TestIntegrationEveryKeyedRouteNeedsExactlyOneIdempotencyKey(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)
	for _, rt := range h.stepUpRoutes() {
		if !rt.keyed {
			continue // revoking takes no key and ignores the header
		}
		post := func(name string, keys []string, rule string) {
			res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: keys, body: rt.body})
			res.failure(t, rt.name+": "+name, 400, "invalid", map[string]string{"field": "idempotency_key", "rule": rule})
		}
		post("no key", nil, "required")
		post("two key lines", []string{uuid.NewString(), uuid.NewString()}, "repeated")
		// The service checks the format of the one key there is.
		for _, bad := range []string{"", "has\ttab", strings.Repeat("k", 129)} {
			res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: []string{bad}, body: rt.body})
			res.failure(t, rt.name+": a key that is not one", 400, "invalid", map[string]string{"field": "idempotency_key", "rule": "printable_ascii_1_128"})
		}
		// The checks run in the order of 09 §9.4: the query, then the key, then the
		// body.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), query: "x=1", body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": a query before the key", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
		res = h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": the key before the body", 400, "invalid", map[string]string{"field": "idempotency_key", "rule": "required"})
	}
	h.wantUnchanged(t, "the refused requests", before)
}

func TestIntegrationARequestDocumentIsDecodedStrictly(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)
	valid := `{"handle":"newbie","kind":"agent"}`
	tests := []struct {
		name, contentType, body, rule string
	}{
		{"a field that does not exist", "", `{"handle":"newbie","kind":"agent","canary":"` + tenancyCanary + `"}`, "malformed"},
		{"the field of another route", "", `{"handle":"newbie","kind":"agent","reason":"x"}`, "malformed"},
		{"a wrong type", "", `{"handle":5,"kind":"agent"}`, "malformed"},
		{"a document that is a list", "", `[` + valid + `]`, "malformed"},
		{"syntax that is not JSON", "", `{"handle":`, "malformed"},
		{"a second document", "", valid + valid, "trailing_data"},
		{"text after the document", "", valid + ` x`, "trailing_data"},
		{"no body", "application/json", ``, "empty"},
		{"the wrong content type", "text/plain", valid, "content_type"},
		{"a JSON content type that is not json", "application/merge-patch+json", valid, "content_type"},
		{"another charset", "application/json; charset=latin1", valid, "content_type"},
		{"a body over 1 MiB", "", `{"handle":"` + strings.Repeat("h", maxBody) + `","kind":"agent"}`, "too_large"},
	}
	for _, c := range strictMemberCases(valid, "handle") {
		tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
	}
	for _, tt := range tests {
		r := jsonPost("/principals", h.fresh(), uuid.NewString(), tt.body)
		r.contentType = tt.contentType
		res := h.do(t, r)
		doc := res.failure(t, tt.name, 400, "invalid", map[string]string{"field": "body", "rule": tt.rule})
		if strings.Contains(res.body, tenancyCanary) || len(doc.Error.Message) > 200 {
			t.Errorf("%s: the error echoes the document: %.200s", tt.name, res.body)
		}
	}
	// A request with no body and no Content-Type at all.
	res := h.do(t, request{method: http.MethodPost, path: "/principals", credential: h.fresh(), keys: []string{uuid.NewString()}})
	res.failure(t, "no body and no content type", 400, "invalid", map[string]string{"field": "body", "rule": "content_type"})
	h.wantUnchanged(t, "the refused requests", before)
	if strings.Contains(h.logs.String(), tenancyCanary) {
		t.Errorf("the log holds the document:\n%s", h.logs)
	}
}

func TestIntegrationAHandleOrTokenOfAnotherWorkspaceIsNotFound(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	other := newFixture(t)
	ctx := postgrestest.Context(t)
	// A principal that only the other workspace has, and its token.
	stranger, err := other.svc.Tenancy.AddPrincipal(ctx, other.human, tenancy.AddPrincipalInput{Handle: "stranger", Kind: tenancy.KindAgent, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	strangerToken, err := other.svc.Tenancy.IssueToken(ctx, other.human, tenancy.IssueTokenInput{PrincipalID: stranger.ID, Label: "x", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	before, otherBefore := h.snapshot(t), snapshotOf(t, other)
	if len(otherBefore.principals) != 3 || len(otherBefore.tokens) != 2 {
		t.Fatalf("the other workspace = %v", otherBefore)
	}
	for _, tc := range []struct {
		name, path, body string
		keyed            bool
		field            string
	}{
		{"disable", "/principals/stranger/disable", `{"reason":"x"}`, true, "handle"},
		{"link an identity", "/principals/stranger/identities", `{"issuer":"` + h.iss.URL() + `","subject":"x"}`, true, "handle"},
		{"issue a token", "/tokens", `{"holder":"stranger","label":"x"}`, true, "holder"},
		{"revoke", "/tokens/" + strangerToken.ID.String() + "/revoke", "", false, ""},
	} {
		res := h.do(t, h.stepUpRequest(tc.path, tc.body, tc.keyed, h.fresh()))
		want := map[string]string{"rule": "no_such_principal", "field": tc.field}
		if tc.field == "" {
			want = map[string]string{"rule": "no_such_token"}
		}
		res.failure(t, tc.name, 404, "not_found", want)
	}
	h.wantUnchanged(t, "the refused requests", before)
	if after := snapshotOf(t, other); !reflect.DeepEqual(after, otherBefore) {
		t.Errorf("the other workspace changed: now %v, was %v", after, otherBefore)
	}
}

func TestIntegrationAnUnknownRouteOrMethodOfTheTenancyRoutesIsNotFoundAfterAuthentication(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/principals/bot/disable"},    // a POST route
		{http.MethodPut, "/principals"},                // a route with another method
		{http.MethodDelete, "/tokens"},                 // likewise
		{http.MethodGet, "/principals/bot/identities"}, // a POST route
		{http.MethodPost, "/tokens/" + uuid.NewString()},
		{http.MethodPost, "/principals/bot"},
	} {
		res := h.do(t, request{method: c.method, path: c.path, credential: h.fresh()})
		res.failure(t, c.method+" "+c.path, 404, "not_found", map[string]string{"rule": "no_such_route"})
		// Before authentication it is the one 401, which names no route.
		res = h.do(t, request{method: c.method, path: c.path})
		if res.status != 401 || res.body != unauthenticatedBody {
			t.Errorf("%s %s without a credential = %d %s, want the one 401", c.method, c.path, res.status, res.body)
		}
	}
	h.wantUnchanged(t, "the requests of no route", before)
}

// TestIntegrationGETMeTakesNoQueryParameter: GET /me lists no query parameter, so,
// like every route that lists none, it refuses one before it reads anything
// (09 §9.4), under either kind of caller.
func TestIntegrationGETMeTakesNoQueryParameter(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	h.do(t, request{method: http.MethodGet, path: "/me", credential: h.fresh()}).success(t, "no query", "cohivela.me.v1")
	before := h.snapshot(t)
	for _, tc := range []struct{ name, query, rule string }{
		{"a parameter", "x=1", "unknown_parameter"},
		{"a parameter with no value", "x", "unknown_parameter"},
		{"a parameter of another route", "state=open", "unknown_parameter"},
		{"a query that does not parse", "%zz", "malformed"},
	} {
		for who, credential := range map[string]string{"a person": h.fresh(), "an agent": h.f.token.Secret} {
			h.do(t, request{method: http.MethodGet, path: "/me", query: tc.query, credential: credential}).
				failure(t, who+" with "+tc.name, 400, "invalid", map[string]string{"field": "query", "rule": tc.rule})
		}
	}
	h.wantUnchanged(t, "the refused queries", before)
}

// TestIntegrationHEADIsAGETWithoutABodyAndOtherwiseNoRoute: a HEAD request is
// served by the route of the GET it names, authenticated and checked like it,
// and its answer has no body (the ServeMux and HTTP semantics); a path with no GET
// route is not_found after authentication, as for every other method (09 §9.4).
func TestIntegrationHEADIsAGETWithoutABodyAndOtherwiseNoRoute(t *testing.T) {
	t.Parallel()
	h := newTenancyAPI(t)
	before := h.snapshot(t)

	res := h.do(t, request{method: http.MethodHead, path: "/me", credential: h.fresh()})
	if res.status != 200 || res.body != "" || res.header.Get("Content-Type") != jsonContentType ||
		res.header.Get("Cache-Control") != "no-store" || res.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("HEAD /me = %d %q (%v), want 200 with no body and the headers of GET", res.status, res.body, res.header)
	}
	// It is checked like the GET: a query it does not list is refused, and a
	// request with no credential gets the one 401, with no body.
	res = h.do(t, request{method: http.MethodHead, path: "/me", query: "x=1", credential: h.fresh()})
	if res.status != 400 || res.body != "" {
		t.Errorf("HEAD /me?x=1 = %d %q, want 400 with no body", res.status, res.body)
	}
	res = h.do(t, request{method: http.MethodHead, path: "/me"})
	if res.status != 401 || res.body != "" || res.header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("HEAD /me without a credential = %d %q (%v), want the 401 with no body", res.status, res.body, res.header)
	}

	// A path that only POST has is no route for HEAD, after authentication.
	for _, path := range []string{"/tokens/" + uuid.NewString() + "/revoke", "/principals/bot/disable", "/tasks/" + uuid.NewString() + "/transitions"} {
		res = h.do(t, request{method: http.MethodHead, path: path, credential: h.fresh()})
		if res.status != 404 || res.body != "" || res.header.Get("Content-Type") != jsonContentType {
			t.Errorf("HEAD %s = %d %q (%v), want 404 with no body", path, res.status, res.body, res.header)
		}
		res = h.do(t, request{method: http.MethodHead, path: path})
		if res.status != 401 {
			t.Errorf("HEAD %s without a credential = %d, want 401", path, res.status)
		}
	}
	h.wantUnchanged(t, "the HEAD requests", before)
}

// TestLinkIdentityComparesTheIssuerWithTheConfiguredOneBeforeAnyService calls the
// handler with no services behind it: a request whose issuer is not
// COHIVELA_OIDC_ISSUER, string for string, is refused before tenancy is reached,
// and with no issuer configured every request is (09 §9.4).
func TestLinkIdentityComparesTheIssuerWithTheConfiguredOneBeforeAnyService(t *testing.T) {
	t.Parallel()
	const configured = "https://idp.example.com"
	human := tenancy.Actor{WorkspaceID: uuid.New(), PrincipalID: uuid.New(), Kind: tenancy.KindHuman}
	for _, tc := range []struct{ name, configured, issuer string }{
		{"a final slash", configured, configured + "/"},
		{"another issuer", configured, "https://other.example.com"},
		{"another letter case", configured, "https://IDP.example.com"},
		{"no issuer configured", "", configured},
	} {
		a := newAPI(t.Context(), Options{Clock: newManualClock(), IDs: ids.UUIDv7{}, OIDCIssuer: tc.configured, OIDCClientID: "client"})
		if a.issuer != tc.configured {
			t.Errorf("%s: api.issuer = %q, want the configured %q", tc.name, a.issuer, tc.configured)
		}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"issuer":"`+tc.issuer+`","subject":"s"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", uuid.NewString())
		r.SetPathValue("handle", "grace")
		w := httptest.NewRecorder()
		a.linkIdentity(w, r, human) // a.svc is nil: reaching tenancy would panic
		res := reply{status: w.Code, header: w.Header(), body: w.Body.String()}
		res.failure(t, tc.name, 400, "invalid", map[string]string{"field": "issuer", "rule": "issuer_mismatch"})
		if strings.Contains(res.body, tc.issuer) {
			t.Errorf("%s: the error echoes the issuer: %s", tc.name, res.body)
		}
	}
}

// TestTheErrorsOfIssuingATokenNameTheFieldsOfTheRequest: the service names the ID
// of the principal the token goes to, where the request document has holder, so
// an error is renamed to the field the client sent (09 §9.4). Only the field
// detail changes.
func TestTheErrorsOfIssuingATokenNameTheFieldsOfTheRequest(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	tests := []struct {
		name, field, wantField string
	}{
		{"the holder who is a person", "principal_id", "holder"},
		{"a label that is too long", "label", "label"},
		{"a lifetime", "expires_in", "expires_in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orig := errs.E(errs.Invalid, "tenancy.IssueToken", map[string]string{"field": tt.field, "rule": "agent_or_service_principal"}, cause)
			got, ok := errors.AsType[*errs.Error](issueTokenError(orig))
			if !ok || got.Kind != errs.Invalid || got.Op != "tenancy.IssueToken" || got.Detail["rule"] != "agent_or_service_principal" ||
				got.Detail["field"] != tt.wantField || len(got.Detail) != 2 || !errors.Is(got, cause) {
				t.Errorf("renamed error = %v, want field %s and nothing else changed", got, tt.wantField)
			}
		})
	}
}

// TestTheErrorsOfLinkingAnIdentityAndOfDisablingAPrincipalNameTheHandleOfThePath:
// the service names the ID of the target principal, which the client gave as the
// {handle} of the path, so an error is renamed to the field the client sent
// (09 §9.4). Only the field detail changes, and the fields that are the
// request's own, or name the caller, stay. Disabling reaches no error of its own
// that names the target over HTTP, so its mapping is tested here.
func TestTheErrorsOfLinkingAnIdentityAndOfDisablingAPrincipalNameTheHandleOfThePath(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	for _, route := range []struct {
		name   string
		rename func(error) error
		op     string
		own    []string // fields of the request document, and the one that names the caller
	}{
		{"link an identity", linkIdentityError, "tenancy.LinkIdentity", []string{"issuer", "subject", "idempotency_key", "actor"}},
		{"disable a principal", disablePrincipalError, "tenancy.DisablePrincipal", []string{"reason", "idempotency_key", "actor"}},
	} {
		t.Run(route.name, func(t *testing.T) {
			t.Parallel()
			fields := map[string]string{"principal_id": "handle"}
			for _, own := range route.own {
				fields[own] = own
			}
			for field, want := range fields {
				orig := errs.E(errs.Invalid, route.op, map[string]string{"field": field, "rule": "human_principal", "id": "kept"}, cause)
				got, ok := errors.AsType[*errs.Error](route.rename(orig))
				if !ok || got.Kind != errs.Invalid || got.Op != route.op || got.Detail["rule"] != "human_principal" || got.Detail["id"] != "kept" ||
					got.Detail["field"] != want || len(got.Detail) != 3 || !errors.Is(got, cause) {
					t.Errorf("field %s: renamed error = %v, want field %s and nothing else changed", field, got, want)
				}
			}
		})
	}
}
