package e2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The helpers of the end-to-end tests over HTTP (TEST-E2E-06): the whole handler
// of adapter/httpapi, built from the same settings and options as `serve`, runs in
// process on an httptest server against real PostgreSQL, with the fake issuer for
// the people. The scenario of the CLI's remote mode runs the same handler on a real
// listener instead (remote_scenario_test.go). The tests of `serve` itself are in
// the CLI adapter.

// The two 401 bodies of 09 §9.4, written out so that no test derives them from the
// code it checks.
const (
	unauthenticatedBody = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"authentication failed","details":{}}}` + "\n"
	recentLoginBody     = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"recent login required","details":{"rule":"recent_login_required"}}}` + "\n"
)

// movingClock is a clock the test moves. The handler's rate limits, the
// verification of ID tokens and the step-up window all run on it, so that no wait
// decides a test.
type movingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *movingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *movingClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// lockedBuffer is the log writer of the server under test, read by the test while
// the server may still write to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// httpWorld is a server with its fake issuer, its clock and a pool for
// assertions. It serves every workspace of the test database; slug is the one the
// test makes first.
type httpWorld struct {
	cfg    config.Config
	iss    *httpapitest.Issuer
	clk    *movingClock
	base   string       // the server's URL, with no path
	client *http.Client // reaches base
	logs   *lockedBuffer
	pool   *pgxpool.Pool
	slug   string
}

// listen starts a server for h that stops with the test, and returns its URL and a
// client that reaches it. The server's log lines go to logger.
type listen func(t *testing.T, h http.Handler, logger *slog.Logger) (base string, client *http.Client)

// onHTTPTest serves h on an httptest server, the in-process server of TEST-E2E-06.
func onHTTPTest(t *testing.T, h http.Handler, _ *slog.Logger) (string, *http.Client) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL, srv.Client()
}

// newHTTPWorld is newWorld on an httptest server.
func newHTTPWorld(t *testing.T) *httpWorld {
	t.Helper()
	return newWorld(t, onHTTPTest)
}

// newWorld starts the server as `serve` does, apart from the listener, which the
// caller chooses: the settings come from httpapi.ParseSettings, the services from
// app.NewServer, and the issuer's discovery document is read before the first
// request.
func newWorld(t *testing.T, serveOn listen) *httpWorld {
	t.Helper()
	// One clock moves the server, the issuer's token and authorization endpoints and,
	// in the tests where people log in, the CLI.
	clk := &movingClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(clk))
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID}
	settings, err := httpapi.ParseSettings(cfg)
	if err != nil {
		t.Fatalf("ParseSettings: %v", err)
	}
	svc, err := app.NewServer(postgrestest.Context(t), cfg)
	if err != nil {
		t.Fatalf("app.NewServer: %v", err)
	}
	t.Cleanup(svc.Close)
	logs := &lockedBuffer{}
	api := httpapi.New(t.Context(), httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: clk, IDs: ids.UUIDv7{},
		TrustedProxies: settings.TrustedProxies, OIDCIssuer: settings.OIDCIssuer, OIDCClientID: settings.OIDCClientID,
		OIDCTransport: iss.Transport(), StepUpMaxAge: settings.StepUpMaxAge,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := api.DiscoverIssuer(ctx); err != nil {
		t.Fatalf("DiscoverIssuer: %v", err)
	}
	base, client := serveOn(t, api.Handler(), slog.New(slog.NewJSONHandler(logs, nil)))
	return &httpWorld{cfg: cfg, iss: iss, clk: clk, base: base, client: client, logs: logs, pool: postgrestest.Pool(t, cfg.DatabaseURL), slug: uuid.NewString()}
}

// createWorkspace bootstraps a workspace as an operator does (09 §9.3): through
// the CLI, with the fake issuer as COHIVELA_OIDC_ISSUER and the person's issuer and
// subject. It checks the three streams and the identity in the document, and
// returns the workspace ID.
func (w *httpWorld) createWorkspace(t *testing.T, slug, handle, subject string) string {
	t.Helper()
	r := run(w.cfg, "workspace", "create", slug, "--name", "Scenario over HTTP", "--first-human", handle,
		"--first-human-issuer", w.iss.URL(), "--first-human-subject", subject, "--json")
	var doc map[string]any
	if r.code != 0 || r.stderr != "" || json.Unmarshal([]byte(r.stdout), &doc) != nil || doc["schema"] != "cohivela.workspace.v1" || doc["slug"] != slug {
		t.Fatalf("workspace create: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if field(t, doc, "first_human_identity", "issuer") != w.iss.URL() || field(t, doc, "first_human_identity", "subject") != subject {
		t.Fatalf("workspace create: first_human_identity = %v, want the issuer and subject given", doc["first_human_identity"])
	}
	return doc["id"].(string)
}

// idToken is a valid ID token of subject at the clock's time whose login happened
// loginAge ago: zero is a login this second.
func (w *httpWorld) idToken(subject string, loginAge time.Duration) string {
	now := w.clk.Now()
	return w.iss.Mint(w.iss.Claims(now, map[string]any{"sub": subject, "auth_time": now.Add(-loginAge).Unix()}))
}

// call is one request. path is below /v1/workspaces/{slug}.
type call struct {
	method, path, query string
	ws                  string // the slug, when it is not the world's
	credential          string
	key                 string // the Idempotency-Key header
	body                any    // a string is sent as it is, anything else as JSON
}

func get(path, credential string) call {
	return call{method: http.MethodGet, path: path, credential: credential}
}

func post(path, credential, key string, body any) call {
	return call{method: http.MethodPost, path: path, credential: credential, key: key, body: body}
}

// reply is what the handler answered.
type reply struct {
	status int
	header http.Header
	body   string
}

// send runs c without moving the clock, and returns an error instead of failing
// the test, so that goroutines can call it.
func (w *httpWorld) send(c call) (reply, error) {
	var rdr io.Reader
	switch b := c.body.(type) {
	case nil:
	case string:
		rdr = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return reply{}, err
		}
		rdr = bytes.NewReader(raw)
	}
	target := w.base + "/v1/workspaces/" + cmp.Or(c.ws, w.slug) + c.path
	if c.query != "" {
		target += "?" + c.query
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, c.method, target, rdr)
	if err != nil {
		return reply{}, err
	}
	if c.credential != "" {
		req.Header.Set("Authorization", "Bearer "+c.credential)
	}
	if c.key != "" {
		req.Header.Set("Idempotency-Key", c.key)
	}
	if rdr != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: string(b)}, nil
}

// do sends c after the clock has moved on a second, so that the rate limits, which
// the injected clock drives, refill and never decide a test. Every margin of the
// tests, a login an hour old against a window of ten minutes, is far wider than
// that second.
func (w *httpWorld) do(t testing.TB, c call) reply {
	t.Helper()
	w.clk.advance(time.Second)
	r, err := w.send(c)
	if err != nil {
		t.Fatalf("%s %s: %v", c.method, c.path, err)
	}
	return r
}

// decode returns the one JSON document of the body.
func (r reply) decode(t testing.TB, name string) map[string]any {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(r.body))
	if err := dec.Decode(&doc); err != nil || dec.More() {
		t.Fatalf("%s: body %q is not one JSON document: %v", name, r.body, err)
	}
	return doc
}

// success asserts a 200 whose body is the document of schema (TEST-E2E-07) and
// returns it decoded.
func (r reply) success(t testing.TB, name, schema string) map[string]any {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("%s: status = %d %s, want 200", name, r.status, r.body)
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("%s: Content-Type = %q, want application/json", name, ct)
	}
	doc := r.decode(t, name)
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

// failure asserts the status, the decoded error.code and each of details (the
// design's field and rule words), and that only a 401 carries WWW-Authenticate
// (TEST-E2E-07). It returns the decoded document.
func (r reply) failure(t testing.TB, name string, status int, code string, details map[string]string) errorDoc {
	t.Helper()
	var doc errorDoc
	if r.status != status {
		t.Errorf("%s: status = %d %s, want %d %s", name, r.status, r.body, status, code)
		return doc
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
	if status == http.StatusUnauthorized {
		wantChallenge = "Bearer"
	}
	if got := r.header.Get("WWW-Authenticate"); got != wantChallenge {
		t.Errorf("%s: WWW-Authenticate = %q, want %q", name, got, wantChallenge)
	}
	return doc
}

// unauthenticated asserts the one 401 every failed authentication gets: its fixed
// body and its challenge.
func (r reply) unauthenticated(t testing.TB, name string) {
	t.Helper()
	if r.status != http.StatusUnauthorized || r.body != unauthenticatedBody || r.header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("%s: %d %s (WWW-Authenticate %q), want the fixed 401", name, r.status, r.body, r.header.Get("WWW-Authenticate"))
	}
}

// recentLogin asserts the one 401 of a person whose login is stale: its fixed body
// and its challenge.
func (r reply) recentLogin(t testing.TB, name string) {
	t.Helper()
	if r.status != http.StatusUnauthorized || r.body != recentLoginBody || r.header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("%s: %d %s (WWW-Authenticate %q), want the recent_login_required 401", name, r.status, r.body, r.header.Get("WWW-Authenticate"))
		return
	}
	r.failure(t, name, http.StatusUnauthorized, "unauthenticated", map[string]string{"rule": "recent_login_required"})
}

// stepUpRefusal is the message of the adapter's own refusal of an agent or a
// service on a step-up route: it comes before the service's check of the kind, and
// its operation names it.
func stepUpRefusal(kind string) string {
	return "httpapi.requireStepUp (actor_kind=" + kind + " rule=kind_not_allowed)"
}

// enrolled is an agent or service a person added and issued a token to over HTTP.
type enrolled struct {
	handle, kind, principalID, tokenID, token string
}

// enroll has the person with subject add a principal and issue it a token, as the
// first step of §5.1 does for each agent, and returns the secret that was shown
// once.
func (w *httpWorld) enroll(t testing.TB, personSubject, handle, kind string) enrolled {
	t.Helper()
	p := w.do(t, post("/principals", w.idToken(personSubject, 0), uuid.NewString(), map[string]any{"handle": handle, "kind": kind})).
		success(t, "add "+handle, "cohivela.principal.v1")
	tok := w.do(t, post("/tokens", w.idToken(personSubject, 0), uuid.NewString(),
		map[string]any{"holder": handle, "label": "token of " + handle, "expires_in": "30d"})).
		success(t, "issue a token to "+handle, "cohivela.token.v1")
	secret, _ := tok["secret"].(string)
	if !strings.HasPrefix(secret, "chv_") || tok["secret_shown"] != true || tok["holder_kind"] != kind || tok["principal_id"] != p["id"] {
		t.Fatalf("issue a token to %s: document = %v, want an %s token with its secret shown once", handle, redact(tok), kind)
	}
	return enrolled{handle: handle, kind: kind, principalID: p["id"].(string), tokenID: tok["id"].(string), token: secret}
}

// redact copies a token document without its secret, for a message.
func redact(doc map[string]any) map[string]any {
	c := make(map[string]any, len(doc))
	for k, v := range doc {
		if k != "secret" {
			c[k] = v
		}
	}
	return c
}

// The paths of the routes of 09 §9.4 for a key, which is one percent-encoded
// segment.
func decisionPath(subject string) string { return "/decisions/" + url.PathEscape(subject) }
func revisionsPath(subject string) string {
	return decisionPath(subject) + "/revisions"
}

func decidePath(subject string, n int) string {
	return revisionsPath(subject) + "/" + strconv.Itoa(n) + "/decision"
}

func versionsPath(dependency string) string {
	return "/dependencies/" + url.PathEscape(dependency) + "/versions"
}

// proposal is a request document of POST …/revisions: the proposer names the chosen
// option and rejects each of the alternatives with a reason. The first proposal of a
// subject (expected 0) names the person who owns the record.
func proposal(expected int, chosen string, alternatives ...string) map[string]any {
	doc := map[string]any{
		"title": "Choice of " + chosen, "context": "Which option to take",
		"chosen":                   map[string]any{"key": chosen, "summary": "Use " + chosen, "rationale": "Because " + chosen},
		"expected_latest_revision": expected,
	}
	var alts []map[string]any
	for _, a := range alternatives {
		alts = append(alts, map[string]any{"key": a, "summary": "Use " + a, "rejection_reason": "Not " + a})
	}
	if alts != nil {
		doc["alternatives"] = alts
	}
	if expected == 0 {
		doc["owner"] = "alice"
	}
	return doc
}

// count counts the rows of a table in workspace ws with an assertion-only SELECT
// (TEST-DB-08). The table is a constant of the test, never input.
func (w *httpWorld) count(t testing.TB, ws, table string) int {
	t.Helper()
	var n int
	err := postgrestest.In(w.pool, ws).QueryRow(postgrestest.Context(t),
		`SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` WHERE workspace_id = $1`, uuid.MustParse(ws)).Scan(&n)
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// decisionRows is what proposals and decisions leave in a workspace: the records,
// their revisions, the human decisions and the idempotency keys that were claimed.
type decisionRows struct{ records, revisions, decisions, keys int }

func (w *httpWorld) decisionRows(t testing.TB, ws string) decisionRows {
	t.Helper()
	return decisionRows{w.count(t, ws, "decision_records"), w.count(t, ws, "decision_revisions"), w.count(t, ws, "human_decisions"), w.count(t, ws, "idempotency_keys")}
}

// statuses reads a record as the person with subject and returns the derived status
// of each revision, in order, and its accepted revision number.
func (w *httpWorld) statuses(t testing.TB, personSubject, subject string) (revisions []string, accepted any) {
	t.Helper()
	doc := w.do(t, get(decisionPath(subject), w.idToken(personSubject, 0))).success(t, "show "+subject, "cohivela.decision.v1")
	for _, r := range doc["revisions"].([]any) {
		revisions = append(revisions, r.(map[string]any)["status"].(string))
	}
	return revisions, doc["accepted_revision_no"]
}
