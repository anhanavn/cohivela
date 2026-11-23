package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Valid values of the two OIDC variables `serve` requires (09 §9.3), for the
// tests that stop before the issuer is contacted. A test that gets that far uses
// a fake issuer: no test reaches a real host.
const (
	testIssuer   = "https://issuer.example.com"
	testClientID = "cohivela-cli"
)

func TestServeChecksSettingsBeforeTheDatabase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  config.Config
		args []string
		code int
		want string
	}{
		{"arguments", config.Config{}, []string{"serve", "now"}, ExitUsage, "serve takes no arguments"},
		{"no issuer", config.Config{OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=required variable=COHIVELA_OIDC_ISSUER)"},
		{"no client ID", config.Config{OIDCIssuer: testIssuer}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=required variable=COHIVELA_OIDC_CLIENT_ID)"},
		{"issuer over plain http", config.Config{OIDCIssuer: "http://issuer.example.com", OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=malformed variable=COHIVELA_OIDC_ISSUER)"},
		{"step-up window too short", config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID, StepUpMaxAge: "30s"}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=out_of_range variable=COHIVELA_STEP_UP_MAX_AGE)"},
		{"no TLS off loopback", config.Config{HTTPAddr: "0.0.0.0:8080", OIDCIssuer: testIssuer, OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=tls_required_off_loopback variable=COHIVELA_TLS_CERT_FILE)"},
		{"no database URL", config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID}, []string{"serve"}, ExitUsage, "variable=COHIVELA_DATABASE_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), tt.cfg, tt.args, &stdout, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("exit %d, stderr %q, want %d and %q", code, stderr.String(), tt.code, tt.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// TestIntegrationServeRefusesTheOwnerRole: a role that bypasses row-level
// security never gets a port (09 §9.2).
func TestIntegrationServeRefusesTheOwnerRole(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	cfg := config.Config{DatabaseURL: postgrestest.OwnerURL(t), HTTPAddr: "127.0.0.1:0", OIDCIssuer: testIssuer, OIDCClientID: testClientID}
	code := Run(postgrestest.Context(t), cfg, []string{"serve"}, &stdout, &stderr)
	if code != ExitUsage || !strings.Contains(stderr.String(), "invalid: postgres.CheckAppRole (rule=role_is_owner_member)") {
		t.Errorf("exit %d, stderr %q, want the owner role refused", code, stderr.String())
	}
	if strings.Contains(stderr.String(), `"msg":"serving"`) {
		t.Error("the server started listening with the owner role")
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", stdout.String())
	}
}

// serveRun is a `serve` running in the background on a free loopback port.
type serveRun struct {
	t      *testing.T
	cancel context.CancelFunc
	lines  chan map[string]any
	done   chan error // serve's result
	addr   string
}

// startServe runs serve with cfg and deps and returns once it has logged that it
// is serving; the log lines before that are returned too. The server blocks on
// its log writes, so a goroutine drains the pipe.
func startServe(t *testing.T, cfg config.Config, deps serveDeps) (*serveRun, []map[string]any) {
	t.Helper()
	ctx, cancel := context.WithCancel(postgrestest.Context(t))
	t.Cleanup(cancel)
	logR, logW := io.Pipe()
	r := &serveRun{t: t, cancel: cancel, lines: make(chan map[string]any, 256), done: make(chan error, 1)}
	go func() {
		err := runServe(ctx, cfg, nil, logW, deps)
		_ = logW.Close()
		r.done <- err
	}()
	go func() {
		defer close(r.lines)
		sc := bufio.NewScanner(logR)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				m = map[string]any{"unparsed": sc.Text()}
			}
			r.lines <- m
		}
	}()
	before := r.until(func(m map[string]any) bool { return m["msg"] == "serving" })
	start := before[len(before)-1]
	r.addr, _ = start["addr"].(string)
	if ts, _ := start["time"].(string); !strings.HasSuffix(ts, "Z") {
		t.Errorf("log time %q, want UTC", ts)
	}
	if start["tls"] != false || !strings.HasPrefix(r.addr, "127.0.0.1:") {
		t.Fatalf("serving line = %v, want loopback without TLS", start)
	}
	return r, before[:len(before)-1]
}

// until returns the log lines up to and including the first that match.
func (r *serveRun) until(match func(map[string]any) bool) []map[string]any {
	r.t.Helper()
	var got []map[string]any
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-r.lines:
			if !ok {
				r.t.Fatalf("log ended before the line was seen; read %v", got)
			}
			got = append(got, m)
			if match(m) {
				return got
			}
		case <-timeout:
			r.t.Fatalf("the awaited log line did not come within 10s; read %v", got)
		}
	}
}

// nextRequest returns the lines up to and including the next request line.
func (r *serveRun) nextRequest() []map[string]any {
	r.t.Helper()
	return r.until(func(m map[string]any) bool { return m["msg"] == "request" })
}

// get sends a GET to the running server and waits for its request line.
func (r *serveRun) get(path, credential string) (int, string, []map[string]any) {
	r.t.Helper()
	return r.send(http.MethodGet, path, credential, "", "")
}

// post sends a JSON POST with an Idempotency-Key to the running server and waits
// for its request line.
func (r *serveRun) post(path, credential, key, body string) (int, string, []map[string]any) {
	r.t.Helper()
	return r.send(http.MethodPost, path, credential, key, body)
}

func (r *serveRun) send(method, path, credential, key, body string) (int, string, []map[string]any) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 10*time.Second)
	defer cancel()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+r.addr+path, rdr)
	if err != nil {
		r.t.Fatal(err)
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return resp.StatusCode, string(b), r.nextRequest()
}

// stop ends the server as SIGTERM does and returns the lines it logs on the way
// out, and serve's result.
func (r *serveRun) stop() ([]map[string]any, error) {
	r.t.Helper()
	r.cancel()
	var rest []map[string]any
	for m := range r.lines {
		rest = append(rest, m)
	}
	select {
	case err := <-r.done:
		return rest, err
	case <-time.After(10 * time.Second):
		r.t.Fatal("serve did not return within 10s of the stop")
		return nil, nil
	}
}

// outbound returns the lines among ls that log a request to the issuer.
func outbound(ls []map[string]any) []string {
	var out []string
	for _, m := range ls {
		if m["msg"] == "issuer request" {
			out = append(out, fmt.Sprintf("%v/%v", m["target"], m["outcome"]))
		}
	}
	return out
}

// TestIntegrationServeRunsAndStopsOnSignal starts the real command on a free
// loopback port, probes it, then cancels its context as SIGTERM does.
func TestIntegrationServeRunsAndStopsOnSignal(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	// Trusted proxies: each forwarded client then has its own rate-limit
	// bucket, which proves the setting reaches the limiter.
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0", TrustedProxies: "127.0.0.1",
		OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID}
	r, before := startServe(t, cfg, serveDeps{oidcTransport: iss.Transport()})
	// serve read the discovery document before it opened the port, and nothing
	// else came first.
	if got := outbound(before); len(before) != 1 || !slices.Equal(got, []string{"discovery/ok"}) {
		t.Errorf("log before serving = %v, want the one discovery request", before)
	}
	if iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d, want 1", iss.DiscoveryHits())
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if code, _, lines := r.get(path, ""); code != 200 || lines[len(lines)-1]["route"] != "GET "+path {
			t.Errorf("GET %s = %d, log %v, want 200 and the request line", path, code, lines)
		}
	}
	// 12 requests from one TCP peer, forwarded for 12 clients: over the
	// per-address limit of 10 if the proxy were not trusted.
	client := &http.Client{Timeout: 10 * time.Second}
	for i := range 12 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+r.addr+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+1))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("forwarded client %d: %d, want 200", i+1, resp.StatusCode)
		}
		r.nextRequest()
	}
	rest, err := r.stop()
	if err != nil {
		t.Errorf("serve = %v, want nil after a graceful stop", err)
	}
	var msgs []any
	for _, m := range rest {
		msgs = append(msgs, m["msg"])
	}
	if len(msgs) != 2 || msgs[0] != "shutting down" || msgs[1] != "stopped" {
		t.Errorf("shutdown log = %v, want shutting down, stopped", msgs)
	}
	if iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d after serving, want still 1: the document is read once", iss.DiscoveryHits())
	}
}

// movingClock is a clock the test moves.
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

// workspaceWithHuman creates a workspace whose first human is linked to
// (issuer, subject), as a person's login would find it.
func workspaceWithHuman(t *testing.T, issuer, subject string) (slug string, human tenancy.Actor) {
	t.Helper()
	ctx := postgrestest.Context(t)
	svc, err := app.New(ctx, config.Config{DatabaseURL: postgrestest.URL(t)})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	slug = "ws-" + uuid.NewString()
	res, err := svc.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: slug, Name: "serve test", FirstHumanHandle: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	human = tenancy.Actor{WorkspaceID: res.Workspace.ID, PrincipalID: res.FirstHuman.ID, Kind: tenancy.KindHuman}
	if _, err := svc.Tenancy.LinkIdentity(ctx, human, tenancy.LinkIdentityInput{
		PrincipalID: human.PrincipalID, Issuer: issuer, Subject: subject, IdempotencyKey: uuid.NewString(),
	}); err != nil {
		t.Fatal(err)
	}
	return slug, human
}

const issuerUnavailableBody = `{"schema":"cohivela.error.v1","error":{"code":"unavailable","message":"service unavailable","details":{"rule":"issuer_unavailable"}}}` + "\n"

// TestIntegrationServeStartsWithAnUnreachableIssuerAndRecovers: an issuer that
// is down at start is a warning, not a failure; ID tokens get a 503 for every
// slug until a retry succeeds, a document that turns out unusable on a retry
// keeps them at 503 without stopping the server, and /readyz never depends on
// the issuer (09 §9.3).
func TestIntegrationServeStartsWithAnUnreachableIssuerAndRecovers(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	const subject = "ada-subject"
	slug, human := workspaceWithHuman(t, iss.URL(), subject)
	down := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) })
	iss.Override(httpapitest.DiscoveryPath, down)
	clk := &movingClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0", OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID}
	r, before := startServe(t, cfg, serveDeps{clock: clk, oidcTransport: iss.Transport()})

	if got := outbound(before); !slices.Equal(got, []string{"discovery/status"}) {
		t.Errorf("outbound requests before serving = %v, want discovery/status", got)
	}
	var warned bool
	for _, m := range before {
		if m["msg"] == warnIssuerUnreachable {
			warned = m["level"] == "WARN" && m["reason"] == "http_status"
		}
	}
	if !warned {
		t.Errorf("log before serving = %v, want the warning that discovery failed, with its reason", before)
	}
	if code, body, _ := r.get("/readyz", ""); code != 200 || body != "{\"status\":\"ok\"}\n" {
		t.Errorf("/readyz with the issuer down = %d %s, want 200", code, body)
	}

	token := func() string { return iss.Mint(iss.Claims(clk.Now(), map[string]any{"sub": subject})) }
	me := "/v1/workspaces/" + slug + "/me"
	for _, path := range []string{me, "/v1/workspaces/no-such-" + uuid.NewString() + "/me"} {
		code, body, lines := r.get(path, token())
		if code != 503 || body != issuerUnavailableBody {
			t.Errorf("GET %s with the issuer down = %d %s, want the one 503", path, code, body)
		}
		if last := lines[len(lines)-1]; last["failure_reason"] != "issuer_unavailable" {
			t.Errorf("request line = %v, want failure_reason issuer_unavailable", last)
		}
	}
	if iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d, want 1: the retries are spaced", iss.DiscoveryHits())
	}

	// The provider answers, but with a document of another issuer: still a
	// 503, an error line with the rule, and no end to the server.
	iss.Override(httpapitest.DiscoveryPath, nil)
	iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = "https://other.example" })
	clk.advance(10 * time.Second)
	code, body, lines := r.get(me, token())
	if code != 503 || body != issuerUnavailableBody {
		t.Errorf("GET /me with an unusable document = %d %s, want the 503", code, body)
	}
	var logged bool
	for _, m := range lines {
		if m["msg"] == "issuer discovery document unusable" {
			logged = m["level"] == "ERROR" && m["rule"] == "issuer_mismatch"
		}
	}
	if !logged {
		t.Errorf("log = %v, want an error line with rule issuer_mismatch", lines)
	}
	select {
	case err := <-r.done:
		t.Fatalf("serve ended with %v after an unusable document on a retry; it must keep serving", err)
	default:
	}
	if code, _, _ := r.get("/readyz", ""); code != 200 {
		t.Errorf("/readyz with an unusable document = %d, want 200", code)
	}

	// The operator fixes the provider: the same kind of token works.
	iss.SetDiscovery(nil)
	clk.advance(10 * time.Second)
	code, body, _ = r.get(me, token())
	if code != 200 || !strings.Contains(body, human.PrincipalID.String()) {
		t.Errorf("GET /me after recovery = %d %s, want 200 for the human", code, body)
	}
	if _, err := r.stop(); err != nil {
		t.Errorf("serve = %v, want nil after a graceful stop", err)
	}
}

const recentLoginBody = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"recent login required","details":{"rule":"recent_login_required"}}}` + "\n"

// TestIntegrationServeAppliesTheStepUpWindowOfItsSettings: COHIVELA_STEP_UP_MAX_AGE
// reaches the step-up check through serve's own settings. With 2m, a login exactly
// 120 seconds old is let through to a step-up route and one of 121 seconds is told
// to log in again, before the service is called (09 §9.3).
func TestIntegrationServeAppliesTheStepUpWindowOfItsSettings(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	const subject = "ada-subject"
	slug, _ := workspaceWithHuman(t, iss.URL(), subject)
	clk := &movingClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0", OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, StepUpMaxAge: "2m"}
	r, _ := startServe(t, cfg, serveDeps{clock: clk, oidcTransport: iss.Transport()})

	// The clock does not move, so each token's login is exactly as old as asked.
	login := func(age time.Duration) string {
		return iss.Mint(iss.Claims(clk.Now(), map[string]any{"sub": subject, "auth_time": clk.Now().Add(-age).Unix()}))
	}
	principals := "/v1/workspaces/" + slug + "/principals"
	add := func(handle string, age time.Duration) (int, string, []map[string]any) {
		return r.post(principals, login(age), uuid.NewString(), `{"handle":"`+handle+`","kind":"agent"}`)
	}
	code, body, _ := add("login-at-the-window", 120*time.Second)
	var added struct {
		Schema string `json:"schema"`
		Handle string `json:"handle"`
	}
	if err := json.Unmarshal([]byte(body), &added); err != nil || code != 200 || added.Schema != "cohivela.principal.v1" || added.Handle != "login-at-the-window" {
		t.Errorf("a login of 120 s with a window of 2m = %d %s (%v), want 200 and the principal added", code, body, err)
	}
	code, body, lines := add("login-past-the-window", 121*time.Second)
	if code != 401 || body != recentLoginBody {
		t.Errorf("a login of 121 s with a window of 2m = %d %s, want the recent_login_required 401", code, body)
	}
	if last := lines[len(lines)-1]; last["failure_reason"] != "recent_login_required" || last["status"] != float64(401) {
		t.Errorf("request line = %v, want status 401 and failure_reason recent_login_required", last)
	}

	// The refused request wrote nothing: the first principal is there, the second is not.
	code, body, _ = r.get(principals, login(0))
	var list struct {
		Principals []struct {
			Handle string `json:"handle"`
		} `json:"principals"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || code != 200 {
		t.Fatalf("GET principals = %d %s (%v), want 200", code, body, err)
	}
	var handles []string
	for _, p := range list.Principals {
		handles = append(handles, p.Handle)
	}
	if !slices.Contains(handles, "login-at-the-window") || slices.Contains(handles, "login-past-the-window") {
		t.Errorf("principals = %v, want login-at-the-window and not login-past-the-window", handles)
	}
	if _, err := r.stop(); err != nil {
		t.Errorf("serve = %v, want nil after a graceful stop", err)
	}
}

// TestIntegrationServeRefusesToStartOnADiscoveryDocumentItCannotUse: a document
// that was fetched but cannot be used is a configuration error and ends the
// start with invalid, before a port is opened (09 §9.3).
func TestIntegrationServeRefusesToStartOnADiscoveryDocumentItCannotUse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		edit func(doc map[string]any)
		rule string
	}{
		{"another issuer", func(doc map[string]any) { doc["issuer"] = "https://other.example" }, "issuer_mismatch"},
		{"no algorithm that Cohivela accepts", func(doc map[string]any) { doc["id_token_signing_alg_values_supported"] = []string{"HS256"} }, "no_allowed_algorithm"},
		{"a jwks_uri that is not https", func(doc map[string]any) { doc["jwks_uri"] = "http://keys.example/jwks" }, "jwks_uri_invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t)
			iss.SetDiscovery(tt.edit)
			cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0", OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID}
			var logs, stdout, stderr bytes.Buffer
			err := runServe(postgrestest.Context(t), cfg, nil, &logs, serveDeps{oidcTransport: iss.Transport()})
			if errs.KindOf(err) != errs.Invalid {
				t.Fatalf("serve = %v, want an invalid error", err)
			}
			want := "cohivela: invalid: httpapi.DiscoverIssuer (rule=" + tt.rule + " variable=COHIVELA_OIDC_ISSUER)\n"
			if code := report(&stdout, &stderr, false, err); code != ExitUsage || stderr.String() != want || stdout.Len() != 0 {
				t.Errorf("exit %d, stderr %q, stdout %q, want %d and %q", code, stderr.String(), stdout.String(), ExitUsage, want)
			}
			if strings.Contains(logs.String(), `"msg":"serving"`) || strings.Contains(stderr.String(), iss.URL()) {
				t.Errorf("the server started, or the error names the issuer:\nlog %s\nstderr %s", &logs, &stderr)
			}
		})
	}
}

func TestStartupWarnings(t *testing.T) {
	t.Parallel()
	proxies := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	tests := []struct {
		name string
		s    httpapi.Settings
		want []string
	}{
		{"TLS", httpapi.Settings{TLS: tlsConfig}, nil},
		{"TLS with trusted proxies", httpapi.Settings{TLS: tlsConfig, TrustedProxies: proxies}, nil},
		{"plain HTTP opt-in without trusted proxies", httpapi.Settings{PlaintextOptIn: true}, []string{warnPlaintext, warnSharedAddress}},
		{"plain HTTP opt-in with trusted proxies", httpapi.Settings{PlaintextOptIn: true, TrustedProxies: proxies}, []string{warnPlaintext}},
		{"loopback without trusted proxies", httpapi.Settings{}, []string{warnSharedAddress}},
		{"loopback with trusted proxies", httpapi.Settings{TrustedProxies: proxies}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := startupWarnings(tt.s); !slices.Equal(got, tt.want) {
				t.Errorf("startupWarnings = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestParsedSettingsGetTheWarningsOfTheirAddress runs the warnings on what
// ParseSettings makes of an address, so the two cannot drift apart: loopback
// and the opt-in are the two ways to plain HTTP (09 §9.2).
func TestParsedSettingsGetTheWarningsOfTheirAddress(t *testing.T) {
	t.Parallel()
	base := config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID}
	tests := []struct {
		name string
		cfg  config.Config
		want []string
	}{
		{"loopback", config.Config{HTTPAddr: "127.0.0.1:8080"}, []string{warnSharedAddress}},
		{"loopback with trusted proxies", config.Config{HTTPAddr: "127.0.0.1:8080", TrustedProxies: "127.0.0.1"}, nil},
		{"off loopback by opt-in", config.Config{HTTPAddr: "0.0.0.0:8080", HTTPAllowPlaintext: "1"}, []string{warnPlaintext, warnSharedAddress}},
		{"off loopback by opt-in with trusted proxies", config.Config{HTTPAddr: "0.0.0.0:8080", HTTPAllowPlaintext: "1", TrustedProxies: "10.0.0.0/8"}, []string{warnPlaintext}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			cfg.OIDCIssuer, cfg.OIDCClientID = base.OIDCIssuer, base.OIDCClientID
			s, err := httpapi.ParseSettings(cfg)
			if err != nil {
				t.Fatalf("ParseSettings = %v", err)
			}
			if got := startupWarnings(s); !slices.Equal(got, tt.want) {
				t.Errorf("startupWarnings = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewLoggerAppliesTheLevelAndWritesUTC(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := newLogger(&buf, slog.LevelWarn)
	logger.Info("hidden")
	logger.Warn("shown")
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), "shown") {
		t.Errorf("log = %q, want only the warning at level warn", buf.String())
	}
	// The local zone of a runner may be UTC, so the conversion is checked
	// on a fixed non-UTC instant.
	a := utcTime(nil, slog.Time(slog.TimeKey, time.Date(2026, 1, 1, 7, 0, 0, 0, time.FixedZone("ICT", 7*3600))))
	if got := a.Value.Time(); got.Location() != time.UTC || got.Hour() != 0 {
		t.Errorf("utcTime = %v, want 00:00 UTC", got)
	}
	if b := utcTime([]string{"group"}, slog.Time(slog.TimeKey, time.Unix(0, 0).In(time.FixedZone("X", 3600)))); b.Value.Time().Location() == time.UTC {
		t.Error("utcTime changed a nested time attribute")
	}
}
