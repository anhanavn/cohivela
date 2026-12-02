//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

// The stored login in use by the other commands, and step-up (09 §9.6, Stored login,
// Step-up in the CLI), against the fake issuer and a server of the test that counts
// what reaches it (TEST-E2E-10, TEST-E2E-11, TEST-NEG-10). The commands run as a
// person with the whole handler and the database are in login_db_test.go.

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/adapter/login"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

const (
	noLogin         = "cohivela: unauthenticated: login.Load (rule=not_logged_in)\n"
	decideSubj      = "billing/limits"
	decideHash      = "abababababababababababababababababababababababababababababababab"
	wantDecidedText = "revision 1 of billing/limits: accept\n"
)

// decidePath is the route of `decision accept billing/limits --revision 1`.
const decidePath = "/v1/workspaces/ws-login/decisions/billing%2Flimits/revisions/1/decision"

// gatedAPI is a server that refuses the ID token it is told is stale with the 401 of
// a step-up (09 §9.4) and answers every other credential with a success, or refuses
// every request when always is set.
type gatedAPI struct {
	mu     sync.Mutex
	stale  string // the token that is refused
	always bool
	before func() // runs before a refusal is sent: what another command does meanwhile
}

func (g *gatedAPI) set(stale string, always bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stale, g.always = stale, always
}

// beforeRefusing sets what runs before the server sends a refusal as too old.
func (g *gatedAPI) beforeRefusing(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.before = f
}

func (g *gatedAPI) answer(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	stale, always, before := g.stale, g.always, g.before
	g.mu.Unlock()
	if always || (stale != "" && r.Header.Get("Authorization") == "Bearer "+stale) {
		if before != nil {
			before()
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		reply(w, http.StatusUnauthorized, recentLoginBody)
		return
	}
	if strings.HasSuffix(r.URL.EscapedPath(), "/me") {
		reply(w, http.StatusOK, jsonDoc(meOf("alice", "human", "ws-login")))
		return
	}
	id := uuid.MustParse("01890000-0000-7000-8000-0000000000cc")
	reply(w, http.StatusOK, jsonDoc(wire.Decided{Schema: "cohivela.decision.decided.v1", DecisionID: id, Decision: wire.HumanDecision{
		ID: id, RevisionNo: 1, ContentHash: decideHash, Outcome: "accept", DecidedBy: id, DecidedAt: worldEpoch,
	}}))
}

// jsonDoc encodes a document as the server writes one; a document that cannot be
// encoded is a bug of the test, shown as the answer.
func jsonDoc(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "unencodable test document"
	}
	return b.String()
}

// closedPort reports whether nothing listens at hostPort any more.
func closedPort(hostPort string) bool {
	conn, err := net.DialTimeout("tcp", hostPort, time.Second)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return true
}

// stepUpWorld is a person logged in at a server that refuses their login as too old.
type stepUpWorld struct {
	*loginWorld
	gate *gatedAPI
	old  string // the ID token of the login before the step-up
}

func newStepUpWorld(t *testing.T, always bool) *stepUpWorld {
	t.Helper()
	g := &gatedAPI{}
	w := newLoginWorld(t, g.answer)
	w.login()
	sw := &stepUpWorld{loginWorld: w, gate: g, old: w.stored().IDToken}
	g.set(sw.old, always)
	w.api.reset() // the login sent nothing; this is for the count that follows
	w.clk.advance(11 * time.Minute)
	return sw
}

// reset forgets the requests seen so far.
func (f *fakeAPI) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = nil
}

func (sw *stepUpWorld) accept(extra ...string) []string {
	return append([]string{"--workspace", "ws-login", "decision", "accept", decideSubj, "--revision", "1", "--hash", decideHash}, extra...)
}

func (sw *stepUpWorld) run(during func(), args ...string) cliResult {
	sw.t.Helper()
	cfg := sw.cfg
	cfg.Workspace = ""
	return sw.runBrowsing(cfg, during, args...)
}

func TestAPersonsCommandSendsTheStoredIDTokenToTheRecordedServerAndNothingElse(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, (&gatedAPI{}).answer)
	w.login()
	l := w.stored()
	r := w.run(w.cfg, "whoami")
	if r.code != ExitOK || r.stdout != "alice (human) in workspace ws-login\n" || r.stderr != "" {
		t.Fatalf("whoami: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	req := w.api.only(t)
	if req.method != http.MethodGet || req.path != "/v1/workspaces/ws-login/me" || req.authorization != "Bearer "+l.IDToken {
		t.Errorf("request = %s %s, want GET …/me with the stored ID token as the bearer", req.method, req.path)
	}
	requireNoSecret(t, r, w.secrets()...)

	// The OIDC variables are only compared, and an unset one is not.
	for name, mod := range map[string]func(*config.Config){
		"both unset":   func(c *config.Config) { c.OIDCIssuer, c.OIDCClientID = "", "" },
		"issuer unset": func(c *config.Config) { c.OIDCIssuer = "" },
		"client unset": func(c *config.Config) { c.OIDCClientID = "" },
	} {
		cfg := w.cfg
		mod(&cfg)
		if r := w.run(cfg, "whoami"); r.code != ExitOK {
			t.Errorf("%s: exit %d, stderr %q; want the stored login used", name, r.code, r.stderr)
		}
	}
}

func TestAPersonIsNotLoggedInForWhatTheStoredLoginIsNotForAndNothingIsSent(t *testing.T) {
	t.Parallel()
	other := newFakeAPI(t, anyAnswer)
	w := newLoginWorld(t, (&gatedAPI{}).answer)
	w.login()
	file := w.fileBytes()
	loginRequests := w.issuerLog.count()
	tests := []struct {
		name string
		mod  func(*config.Config)
	}{
		{"another server", func(c *config.Config) { c.ServerURL = other.srv.URL }},
		{"another issuer", func(c *config.Config) { c.OIDCIssuer = "https://another-issuer.example" }},
		{"another client ID", func(c *config.Config) { c.OIDCClientID = "another-client" }},
		{"an issuer that is malformed", func(c *config.Config) { c.OIDCIssuer = "http://canary-issuer-5 \x01" }},
		{"a client ID that is malformed", func(c *config.Config) { c.OIDCClientID = "a b\x01" }},
	}
	for _, tt := range tests {
		cfg := w.cfg
		tt.mod(&cfg)
		for _, asJSON := range []bool{false, true} {
			args := []string{"whoami"}
			if asJSON {
				args = append(args, "--json")
			}
			r := w.run(cfg, args...)
			if r.code != ExitUnauthenticated || r.stderr != noLogin {
				t.Errorf("%s json=%t: exit %d, stderr %q; want exit 6 and %q", tt.name, asJSON, r.code, r.stderr, noLogin)
			}
			if asJSON {
				doc := errorDocument(t, r.stdout)
				if doc.Error.Code != "unauthenticated" || doc.Error.Details["rule"] != "not_logged_in" {
					t.Errorf("%s: document %+v, want unauthenticated with rule not_logged_in", tt.name, doc.Error)
				}
			} else if r.stdout != "" {
				t.Errorf("%s: stdout = %q, want nothing", tt.name, r.stdout)
			}
			requireNoSecret(t, r, w.secrets("canary-issuer-5")...)
		}
	}
	if n := len(w.api.requests()) + len(other.requests()); n != 0 {
		t.Errorf("requests that reached a server = %d, want 0", n)
	}
	if w.issuerLog.count() != loginRequests || w.fileBytes() != file {
		t.Error("a login that is not for the command was renewed, replaced or contacted the issuer")
	}
}

func TestAPersonsCommandRenewsTheLoginBeforeItSendsItAndEndsLoginRequiredWithoutOne(t *testing.T) {
	t.Parallel()
	t.Run("a login about to expire is renewed under the lock", func(t *testing.T) {
		t.Parallel()
		w := newLoginWorld(t, (&gatedAPI{}).answer)
		w.login()
		before := w.stored()
		w.clk.advance(time.Hour - 30*time.Second) // exp is 30 seconds ahead
		r := w.run(w.cfg, "whoami")
		if r.code != ExitOK {
			t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
		}
		after := w.stored()
		if after.IDToken == before.IDToken || after.RefreshToken == before.RefreshToken {
			t.Error("the renewal stored no new tokens")
		}
		if req := w.api.only(t); req.authorization != "Bearer "+after.IDToken {
			t.Error("the request did not carry the renewed ID token")
		}
		var refreshes int
		for _, tr := range w.iss.TokenRequests() {
			if tr.Grant == httpapitest.GrantRefresh {
				refreshes++
			}
		}
		if refreshes != 1 {
			t.Errorf("refresh grants = %d, want 1", refreshes)
		}
		requireNoSecret(t, r, before.IDToken, before.RefreshToken, after.IDToken, after.RefreshToken)
	})
	t.Run("an expired login without a refresh token is login_required and sends nothing", func(t *testing.T) {
		t.Parallel()
		w := newLoginWorld(t, (&gatedAPI{}).answer)
		w.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
		w.login()
		secrets := w.secrets()
		w.clk.advance(time.Hour + time.Second)
		r := w.run(w.cfg, "whoami")
		const want = "cohivela: unauthenticated: login.Credential (rule=login_required)\n"
		if r.code != ExitUnauthenticated || r.stderr != want || r.stdout != "" {
			t.Errorf("exit %d, stdout %q, stderr %q; want exit 6 and %q", r.code, r.stdout, r.stderr, want)
		}
		if n := len(w.api.requests()); n != 0 {
			t.Errorf("requests that reached the server = %d, want 0", n)
		}
		requireNoSecret(t, r, secrets...)
	})
}

// TestTheSettingsOfAStoredLoginComeAfterTheWorkspaceAndAreNotReadWithAToken is the
// order of 09 §9.6, Mode and settings: the server URL, the token when it is set, the
// workspace, then the credential, whose settings are the port, the issuer and the
// client ID, and then the stored login.
func TestTheSettingsOfAStoredLoginComeAfterTheWorkspaceAndAreNotReadWithAToken(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, (&gatedAPI{}).answer)
	w.login()
	port := func(c *config.Config) { c.LoginPort = "canary-port" }
	tests := []struct {
		name   string
		mod    func(*config.Config)
		code   int
		stderr string
	}{
		{"a malformed port is invalid", port, ExitUsage, "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_LOGIN_PORT)\n"},
		{"a port out of range is invalid", func(c *config.Config) { c.LoginPort = "80" }, ExitUsage,
			"cohivela: invalid: cli.settings (rule=out_of_range variable=COHIVELA_LOGIN_PORT)\n"},
		{"the workspace comes before the port", func(c *config.Config) { port(c); c.Workspace = "" }, ExitUsage,
			"cohivela: invalid: cli.actor (flag=--workspace rule=required variable=COHIVELA_WORKSPACE)\n"},
		{"the server URL comes before the port", func(c *config.Config) { port(c); c.ServerURL = "canary-url" }, ExitUsage,
			"cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_SERVER_URL)\n"},
		{"the port comes before the stored login", func(c *config.Config) { port(c); c.OIDCIssuer = "https://another.example" }, ExitUsage,
			"cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_LOGIN_PORT)\n"},
		{"a token: the port is not read", func(c *config.Config) { port(c); c.Token = testToken }, ExitOK, ""},
		{"a token: the issuer and the client are not read", func(c *config.Config) {
			c.Token, c.OIDCIssuer, c.OIDCClientID = testToken, "canary-issuer", "a b"
		}, ExitOK, ""},
	}
	for _, tt := range tests {
		cfg := w.cfg
		tt.mod(&cfg)
		before := len(w.api.requests())
		r := w.run(cfg, "whoami")
		if r.code != tt.code || r.stderr != tt.stderr {
			t.Errorf("%s: exit %d, stderr %q; want exit %d and %q", tt.name, r.code, r.stderr, tt.code, tt.stderr)
		}
		if sent := len(w.api.requests()) - before; (tt.code == ExitOK) != (sent == 1) {
			t.Errorf("%s: requests sent = %d, want one for a success and none for a refusal", tt.name, sent)
		}
		requireNoSecret(t, r, "canary-port", "canary-issuer", "canary-url", testToken)
	}
}

// TestWithATokenNoLoginIsReadAndNoStepUpStarts: COHIVELA_TOKEN is the only credential
// when it is set. The configuration directory is never asked for, a login file that
// would fail every read is never touched, a failure never falls back to the stored
// login and the server's step-up refusal is reported as it is (09 §9.6, Mode and
// settings, Step-up in the CLI).
func TestWithATokenNoLoginIsReadAndNoStepUpStarts(t *testing.T) {
	t.Parallel()
	g := &gatedAPI{}
	w := newLoginWorld(t, g.answer)
	// A login file that every read refuses: the mode lets others read it.
	w.login()
	if err := os.Chmod(w.file(), 0o644); err != nil {
		t.Fatal(err)
	}
	w.configCalls.Store(0)
	w.terminal.Store(true) // a person is at the terminal: still no login starts
	loginRequests := w.issuerLog.count()
	cfg := w.cfg
	cfg.Token = testToken

	// A token the server knows.
	if r := w.run(cfg, "whoami"); r.code != ExitOK || r.stdout != "alice (human) in workspace ws-login\n" {
		t.Errorf("whoami: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	if req := w.api.requests(); len(req) != 1 || req[0].authorization != "Bearer "+testToken {
		t.Errorf("requests = %+v, want one with the token as the bearer", req)
	}

	// A token that is no token: invalid, and no fall back to the stored login.
	bad := cfg
	bad.Token = "canary-token-9"
	r := w.run(bad, "whoami")
	if r.code != ExitUsage || r.stderr != "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_TOKEN)\n" {
		t.Errorf("malformed token: exit %d, stderr %q", r.code, r.stderr)
	}
	requireNoSecret(t, r, "canary-token-9")

	// The server refuses the token as a step-up: the CLI reports it and starts nothing.
	g.set("", true)
	for _, asJSON := range []bool{false, true} {
		args := append([]string{"--workspace", "ws-login", "decision", "accept", decideSubj, "--revision", "1", "--hash", decideHash}, "--idempotency-key", "k-token")
		if asJSON {
			args = append(args, "--json")
		}
		r := w.run(cfg, args...)
		if r.code != ExitUnauthenticated || r.stderr != "cohivela: unauthenticated: recent login required\n" {
			t.Errorf("json=%t: exit %d, stderr %q; want exit 6 and the server's refusal", asJSON, r.code, r.stderr)
		}
		if asJSON && errorDocument(t, r.stdout).Error.Details["rule"] != "recent_login_required" {
			t.Errorf("json=true: the document is not the server's: %q", r.stdout)
		}
	}
	if n := w.configCalls.Load(); n != 0 {
		t.Errorf("the configuration directory was asked for %d times, want 0: no login file is read with a token", n)
	}
	if n := w.issuerLog.count(); n != loginRequests {
		t.Errorf("requests to the issuer = %d, want none: no login starts with a token", n-loginRequests)
	}
	if n := w.iss.AuthorizeHits(); n != 1 {
		t.Errorf("authorization hits = %d, want only the login of the fixture", n)
	}
}

func TestAStepUpLogsThePersonInAgainAndSendsTheSameRequestOnceMoreWithTheSameKey(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"a generated key", nil},
		{"a key of the person's", []string{"--idempotency-key", "k-accept-1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, asJSON := range []bool{false, true} {
				sw := newStepUpWorld(t, false)
				sw.terminal.Store(true)
				args := sw.accept(tt.args...)
				if asJSON {
					args = append(args, "--json")
				}
				r := sw.run(nil, args...)
				if r.code != ExitOK {
					t.Fatalf("json=%t: exit %d, stdout %q, stderr %q", asJSON, r.code, r.stdout, r.stderr)
				}

				// Stdout holds the command's own output and nothing of the login.
				if asJSON {
					var doc wire.Decided
					strictDecode(t, r.stdout, &doc)
					if doc.Schema != "cohivela.decision.decided.v1" || doc.Decision.Outcome != "accept" {
						t.Errorf("document = %+v", doc)
					}
				} else if r.stdout != wantDecidedText {
					t.Errorf("stdout = %q, want %q", r.stdout, wantDecidedText)
				}
				if strings.Contains(r.stdout, httpapitest.AuthorizePath) || strings.Contains(r.stdout, "http") && !asJSON {
					t.Errorf("stdout shows the login: %q", r.stdout)
				}

				// Two requests, the same, with the same key; the second carries the new login.
				reqs := sw.api.requests()
				if len(reqs) != 2 {
					t.Fatalf("requests = %d, want the refused one and the retry", len(reqs))
				}
				fresh := sw.stored()
				if reqs[0].authorization != "Bearer "+sw.old || reqs[1].authorization != "Bearer "+fresh.IDToken || fresh.IDToken == sw.old {
					t.Error("the retry must carry the new login and the first request the old one")
				}
				a, b := reqs[0], reqs[1]
				if a.method != http.MethodPost || a.path != decidePath || b.method != a.method || b.path != a.path || b.body != a.body {
					t.Errorf("the retry is not the same request: %+v then %+v", a, b)
				}
				if a.key == "" || b.key != a.key {
					t.Errorf("idempotency keys = %q then %q, want the same, not empty", a.key, b.key)
				}
				if len(tt.args) == 2 && a.key != tt.args[1] {
					t.Errorf("key = %q, want the person's %q", a.key, tt.args[1])
				}
				if len(tt.args) == 0 && strings.Count(r.stderr, "idempotency key: "+a.key+"\n") != 1 {
					t.Errorf("stderr = %q, want the key %q reported once, before the request", r.stderr, a.key)
				}

				// What the person saw on stderr: the key, what they are approving, the URL.
				wantNotice := "recent login required for: decision accept " + decideSubj + " --revision 1 --hash " + decideHash + "\n"
				if !strings.Contains(r.stderr, wantNotice+"Open this URL in a browser to log in again:\n"+sw.iss.URL()+httpapitest.AuthorizePath+"?") {
					t.Errorf("stderr = %q, want the command named and then the URL", r.stderr)
				}

				// One more login, with prompt=login and max_age=0; the stored login is
				// the new one and its listener is gone.
				authz := sw.iss.AuthorizeRequests()
				if len(authz) != 2 {
					t.Fatalf("authorization requests = %d, want the login's and the step-up's", len(authz))
				}
				q := authz[1].Query
				if q.Get("prompt") != "login" || q.Get("max_age") != "0" {
					t.Errorf("prompt=%q max_age=%q, want login and 0", q.Get("prompt"), q.Get("max_age"))
				}
				if !authz[1].AuthTime.Equal(sw.clk.Now()) {
					t.Errorf("auth_time = %v, want now: %v", authz[1].AuthTime, sw.clk.Now())
				}
				redirect, err := url.Parse(q.Get("redirect_uri"))
				if err != nil || !closedPort(redirect.Host) {
					t.Errorf("the callback listener at %q is still open", q.Get("redirect_uri"))
				}
				requireNoSecret(t, r, sw.old, fresh.IDToken, fresh.RefreshToken)
			}
		})
	}
}

func TestAStepUpIsTriedOncePerCommandAndASecondRefusalIsReportedAndNotRetried(t *testing.T) {
	t.Parallel()
	for _, asJSON := range []bool{false, true} {
		sw := newStepUpWorld(t, true) // the server refuses every request as too old
		sw.terminal.Store(true)
		args := sw.accept("--idempotency-key", "k-twice")
		if asJSON {
			args = append(args, "--json")
		}
		r := sw.run(nil, args...)
		if r.code != ExitUnauthenticated || !strings.HasSuffix(r.stderr, "cohivela: unauthenticated: recent login required\n") {
			t.Errorf("json=%t: exit %d, stderr %q; want exit 6 and the server's refusal", asJSON, r.code, r.stderr)
		}
		if asJSON {
			if doc := errorDocument(t, r.stdout); doc.Error.Code != "unauthenticated" || doc.Error.Details["rule"] != "recent_login_required" {
				t.Errorf("json=true: document %+v, want the server's", doc.Error)
			}
		} else if r.stdout != "" {
			t.Errorf("stdout = %q, want nothing", r.stdout)
		}
		if reqs := sw.api.requests(); len(reqs) != 2 {
			t.Errorf("json=%t: requests = %d, want the refused one and one retry, no more", asJSON, len(reqs))
		}
		if n := len(sw.iss.AuthorizeRequests()); n != 2 {
			t.Errorf("json=%t: authorization requests = %d, want the login's and one step-up", asJSON, n)
		}
		if got := sw.stored().IDToken; got == sw.old {
			t.Error("the step-up login is not stored")
		}
	}
}

func TestAStepUpWithoutATerminalEndsAtOnceWithTheServersRefusalAndStartsNothing(t *testing.T) {
	t.Parallel()
	for _, asJSON := range []bool{false, true} {
		sw := newStepUpWorld(t, false)
		sw.terminal.Store(false) // stderr is a pipe or a file: a script or an agent
		before, hits, file := sw.issuerLog.count(), sw.iss.AuthorizeHits(), sw.fileBytes()
		args := sw.accept("--idempotency-key", "k-script")
		if asJSON {
			args = append(args, "--json")
		}
		r := sw.run(nil, args...)
		if r.code != ExitUnauthenticated || r.stderr != "cohivela: unauthenticated: recent login required\n" {
			t.Errorf("json=%t: exit %d, stderr %q; want exit 6 and the refusal only", asJSON, r.code, r.stderr)
		}
		if asJSON {
			if doc := errorDocument(t, r.stdout); doc.Error.Details["rule"] != "recent_login_required" {
				t.Errorf("json=true: document %+v, want rule=recent_login_required", doc.Error)
			}
		} else if r.stdout != "" {
			t.Errorf("stdout = %q, want nothing", r.stdout)
		}
		if n := len(sw.api.requests()); n != 1 {
			t.Errorf("json=%t: requests = %d, want the refused one only", asJSON, n)
		}
		if sw.issuerLog.count() != before || sw.iss.AuthorizeHits() != hits {
			t.Error("a login was started without a terminal: the issuer was contacted")
		}
		if strings.Contains(r.stderr, "Open this URL") || strings.Contains(r.stderr, httpapitest.AuthorizePath) {
			t.Errorf("stderr = %q, want no URL", r.stderr)
		}
		if sw.fileBytes() != file {
			t.Error("the stored login changed")
		}
	}
}

func TestAStepUpThatCannotBeApprovedEndsWithItsRuleKeepsTheLoginAndSendsNoRetry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		setup  func(sw *stepUpWorld)
		during func(sw *stepUpWorld) func()
		want   string
		file   bool // the stored login must be as it was
	}{
		{"another account", func(sw *stepUpWorld) {
			sw.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = "canary-another-person" })
		}, nil, "cohivela: unauthenticated: login.StepUp (rule=another_account)\n", true},
		{"an ID token without auth_time", func(sw *stepUpWorld) {
			sw.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: map[string]any{"auth_time": nil}})
		}, nil, "cohivela: unauthenticated: login.StepUp (rule=no_auth_time)\n", true},
		{"a provider that refuses", func(sw *stepUpWorld) {
			sw.iss.Configure(func(b *httpapitest.Behavior) { b.AuthorizeError = "access_denied" })
		}, nil, "cohivela: unauthenticated: login.Run (rule=login_refused)\n", true},
		{"a login removed while the person approves", nil, func(sw *stepUpWorld) func() {
			return func() { _ = os.Remove(sw.file()) }
		}, "cohivela: unauthenticated: login.Update (rule=not_logged_in)\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sw := newStepUpWorld(t, false)
			sw.terminal.Store(true)
			if tt.setup != nil {
				tt.setup(sw)
			}
			var during func()
			if tt.during != nil {
				during = tt.during(sw)
			}
			file := sw.fileBytes()
			secrets := sw.secrets("canary-another-person")
			r := sw.run(during, sw.accept("--idempotency-key", "k-refused")...)
			if r.code != ExitUnauthenticated || !strings.HasSuffix(r.stderr, tt.want) || r.stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit 6 ending in %q", r.code, r.stdout, r.stderr, tt.want)
			}
			if n := len(sw.api.requests()); n != 1 {
				t.Errorf("requests = %d, want the refused one only: a step-up that failed is not retried", n)
			}
			if tt.file && sw.fileBytes() != file {
				t.Error("a refused step-up changed the stored login")
			}
			if !tt.file && sw.fileBytes() != "" {
				t.Error("a step-up wrote a login that was removed meanwhile")
			}
			requireNoSecret(t, r, secrets...)
		})
	}
}

// TestAStepUpFindsTheLoginTheCommandSentEvenWhenTheClientIDIsNotSet: with
// COHIVELA_OIDC_CLIENT_ID unset the command compares nothing of the client at its
// start, so the step-up must hold it to the login it sent. A login that another
// command stored for the same server, issuer and subject but another client ID, before
// the step-up begins, is not that login: nothing is sent to the issuer, the file is as
// the other command left it, the request is not sent again, and the command is not
// logged in (09 §9.6, Step-up in the CLI).
func TestAStepUpFindsTheLoginTheCommandSentEvenWhenTheClientIDIsNotSet(t *testing.T) {
	t.Parallel()
	sw := newStepUpWorld(t, false)
	sw.terminal.Store(true)
	store, err := login.Open(sw.dir)
	if err != nil {
		t.Fatalf("login.Open: %v", err)
	}
	other := sw.stored()
	other.ClientID = "canary-another-client"
	ctx := postgrestest.Context(t)
	sw.gate.beforeRefusing(func() {
		if err := store.Save(ctx, other); err != nil { // not t.Fatal: this is not the test's goroutine
			t.Errorf("Save: %v", err)
		}
	})
	cfg := sw.cfg
	cfg.Workspace, cfg.OIDCClientID = "", ""
	issuerRequests := sw.issuerLog.count()

	r := sw.runBrowsing(cfg, nil, sw.accept("--idempotency-key", "k-client")...)
	if r.code != ExitUnauthenticated || !strings.HasSuffix(r.stderr, noLogin) || r.stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 6 ending in %q", r.code, r.stdout, r.stderr, noLogin)
	}
	if n := sw.issuerLog.count() - issuerRequests; n != 0 {
		t.Errorf("the step-up sent %d requests to the issuer, want none", n)
	}
	if n := len(sw.api.requests()); n != 1 {
		t.Errorf("requests to the server = %d, want the refused one only: a step-up that did not run is not retried", n)
	}
	got, err := store.Load(ctx, other.Key())
	if err != nil || got != other {
		t.Errorf("the file holds %+v (%v), want the login the other command stored, unchanged", got.Key(), err)
	}
	requireNoSecret(t, r, sw.old, other.IDToken, other.RefreshToken, "canary-another-client")
}

func TestTheStepUpNamesTheCommandEscapedAndBeforeTheURL(t *testing.T) {
	t.Parallel()
	sw := newStepUpWorld(t, false)
	sw.terminal.Store(true)
	reason := "bad \x1b[31m\u202E\nforged: line\there"
	r := sw.run(nil, "--workspace", "ws-login", "decision", "reject", decideSubj, "--revision", "1", "--hash", decideHash, "--reason", reason, "--idempotency-key", "k-reject")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	const want = "recent login required for: decision reject billing/limits --revision 1 --hash " + decideHash + " --reason bad ?[31m?␤forged: line␉here\n"
	if !strings.Contains(r.stderr, want) {
		t.Errorf("stderr = %q, want the notice %q", r.stderr, want)
	}
	for _, raw := range []string{"\x1b", "\u202E", "\nforged"} {
		if strings.Contains(r.stderr, raw) {
			t.Errorf("stderr holds %q unescaped", raw)
		}
	}
}

func TestIsTerminalIsACharacterDeviceThatIsNotTheNullDevice(t *testing.T) {
	t.Parallel()
	open := func(name string) *os.File {
		f, err := os.Open(name)
		if err != nil {
			t.Skipf("%s: %v", name, err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	regular, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = regular.Close() })
	closed := open(os.DevNull)
	_ = closed.Close()

	for name, tt := range map[string]struct {
		w    interface{ Write([]byte) (int, error) }
		want bool
	}{
		"a character device that is not the null device": {open("/dev/zero"), true},
		"the null device":       {open(os.DevNull), false},
		"a pipe":                {pw, false},
		"a regular file":        {regular, false},
		"a file that is closed": {closed, false},
		"a buffer":              {&strings.Builder{}, false},
	} {
		if got := isTerminal(tt.w); got != tt.want {
			t.Errorf("%s: isTerminal = %t, want %t", name, got, tt.want)
		}
	}
}
