//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The commands login and logout (09 §9.6, Login, Stored login, Documents of the new
// commands) against the fake issuer, with a real stored login in a directory of the
// test's own. The server is a server of the test that must never be asked.

// strictDecode decodes the one JSON document on stdout, refusing a field the test did
// not name (TEST-E2E-04), and fails when anything follows it.
func strictDecode(t testing.TB, stdout string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout %q is not the document: %v", stdout, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("stdout %q holds more than one document", stdout)
	}
}

// loginDocument is `cohivela.login.v1`, written out with its names (09 §9.6).
type loginDocument struct {
	Schema      string `json:"schema"`
	ServerURL   string `json:"server_url"`
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	ExpiresAt   string `json:"expires_at"`
	Refreshable bool   `json:"refreshable"`
}

// logoutDocument is `cohivela.logout.v1`.
type logoutDocument struct {
	Schema     string `json:"schema"`
	Removed    bool   `json:"removed"`
	Revocation string `json:"revocation"`
}

// A subject with what the escape of text output replaces: a right-to-left override and
// a newline, and a line that looks like output.
const hostileSubject = "eve\u202E\nforged: line"

func TestLoginLogsAPersonInAndPrintsTheServerTheIssuerAndTheSubject(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	db := newCountingDB(t)
	w.cfg.DatabaseURL = db.url
	w.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = hostileSubject })

	// Text. The subject is the provider's text: escaped as every string is.
	w.cfg.Workspace = "ignored-by-login"
	r := w.runBrowsing(w.cfg, nil, "login")
	wantText := "logged in to " + w.api.srv.URL + "\n  issuer: " + w.iss.URL() + "\n  subject: eve?␤forged: line\n"
	if r.code != ExitOK || r.stdout != wantText {
		t.Errorf("text: exit %d, stdout %q; want exit 0 and %q (stderr %q)", r.code, r.stdout, wantText, r.stderr)
	}
	lines := strings.Split(r.stderr, "\n")
	if len(lines) != 3 || lines[0] != "Open this URL in a browser to log in:" || lines[2] != "" ||
		!strings.HasPrefix(lines[1], w.iss.URL()+httpapitest.AuthorizePath+"?") {
		t.Errorf("stderr = %q, want the invitation and the authorization URL, nothing more", r.stderr)
	}
	requireNoSecret(t, r, w.secrets()...)

	// --json: one document with the subject as the provider wrote it, the URL still on
	// stderr and not on stdout.
	w.cfg.Workspace = ""
	r2 := w.runBrowsing(w.cfg, nil, "login", "--json")
	if r2.code != ExitOK {
		t.Fatalf("json: exit %d, stderr %q", r2.code, r2.stderr)
	}
	var doc loginDocument
	strictDecode(t, r2.stdout, &doc)
	exp, err := time.Parse(time.RFC3339, doc.ExpiresAt)
	if err != nil || !strings.HasSuffix(doc.ExpiresAt, "Z") || !exp.Equal(worldEpoch.Add(time.Hour)) {
		t.Errorf("expires_at = %q (%v), want the exp of the ID token, %v, in UTC", doc.ExpiresAt, err, worldEpoch.Add(time.Hour))
	}
	want := loginDocument{Schema: "cohivela.login.v1", ServerURL: w.api.srv.URL, Issuer: w.iss.URL(), Subject: hostileSubject, ExpiresAt: doc.ExpiresAt, Refreshable: true}
	if doc != want {
		t.Errorf("document = %+v, want %+v", doc, want)
	}
	if strings.Contains(r2.stdout, httpapitest.AuthorizePath) || !strings.Contains(r2.stderr, httpapitest.AuthorizePath) {
		t.Errorf("the authorization URL must be on stderr only: stdout %q, stderr %q", r2.stdout, r2.stderr)
	}
	requireNoSecret(t, r2, w.secrets()...)

	// What was stored, and where: the server URL as normalized, the file and the
	// directory private to the user, and one code exchange per login.
	l := w.stored()
	if l.ServerURL != w.api.srv.URL || l.Issuer != w.iss.URL() || l.ClientID != w.iss.ClientID || l.IDToken == "" || l.RefreshToken == "" {
		t.Errorf("the stored login is not for this server, issuer and client, or holds no tokens")
	}
	for path, mode := range map[string]os.FileMode{filepath.Dir(w.file()): 0o700, w.file(): 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v; want mode %v", filepath.Base(path), info, err, mode)
		}
	}
	var codes int
	for _, tr := range w.iss.TokenRequests() {
		if tr.Grant == httpapitest.GrantCode {
			codes++
		}
	}
	if codes != 2 {
		t.Errorf("code exchanges = %d, want one per login", codes)
	}

	// The Cohivela server is never contacted, and no database is opened.
	if n := len(w.api.requests()); n != 0 {
		t.Errorf("requests that reached the server = %d, want 0: login never contacts it", n)
	}
	if n := db.conns.Load(); n != 0 {
		t.Errorf("connections made to the database = %d, want 0", n)
	}
}

func TestLoginWithAFixedPortListensThereAndSaysSoWhenItIsTaken(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	w.cfg.LoginPort = strconv.Itoa(port)

	// Taken: the login cannot listen, says so and goes no further.
	r := w.run(w.cfg, "login")
	if r.code != ExitFailure || r.stderr != "cohivela: unavailable: login.Run (rule=cannot_listen)\n" || r.stdout != "" {
		t.Errorf("taken port: exit %d, stdout %q, stderr %q; want exit 1 and the rule cannot_listen", r.code, r.stdout, r.stderr)
	}
	if n := w.iss.AuthorizeHits(); n != 0 || w.fileBytes() != "" {
		t.Errorf("authorization hits = %d, login file %q; want none", n, w.fileBytes())
	}

	// Free: the redirect URI of the authorization request names that port.
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	w.login()
	reqs := w.iss.AuthorizeRequests()
	if len(reqs) != 1 || reqs[0].Query.Get("redirect_uri") != "http://127.0.0.1:"+strconv.Itoa(port)+"/callback" {
		t.Errorf("authorization requests = %+v, want one with the redirect URI on port %d", reqs, port)
	}
}

func TestLoginEndsWithTheRuleOfTheRefusalAndStoresNothing(t *testing.T) {
	t.Parallel()
	const description = "canary-description-5521"
	tests := []struct {
		name   string
		setup  func(w *loginWorld)
		code   int
		kind   string
		stderr string
	}{
		{"the provider refuses the person", func(w *loginWorld) {
			w.iss.Configure(func(b *httpapitest.Behavior) { b.AuthorizeError, b.ErrorDescription = "access_denied", description })
		}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Run (rule=login_refused)\n"},
		{"the answer has no ID token", func(w *loginWorld) {
			w.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Omit: true})
		}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Run (rule=malformed_id_token)\n"},
		{"the ID token is for another client", func(w *loginWorld) {
			w.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: map[string]any{"aud": "another-client"}})
		}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Run (rule=id_token_rejected)\n"},
		{"the token endpoint refuses the code", func(w *loginWorld) {
			w.iss.Override(httpapitest.TokenPath, http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(rw, `{"error":"invalid_client","error_description":"`+description+`"}`)
			}))
		}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Run (rule=token_refused)\n"},
		{"the discovery document names another issuer", func(w *loginWorld) {
			w.iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = "https://another.example" })
		}, ExitUsage, "invalid", "cohivela: invalid: login.Run (rule=issuer_mismatch variable=COHIVELA_OIDC_ISSUER)\n"},
		{"the issuer cannot be reached", func(w *loginWorld) {
			w.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				http.Error(rw, description, http.StatusBadGateway)
			}))
		}, ExitFailure, "unavailable", "cohivela: unavailable: login.Run (rule=issuer_unreachable)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, asJSON := range []bool{false, true} {
				w := newLoginWorld(t, anyAnswer)
				tt.setup(w)
				args := []string{"login"}
				if asJSON {
					args = append(args, "--json")
				}
				r := w.runBrowsing(w.cfg, nil, args...)
				if r.code != tt.code || !strings.HasSuffix(r.stderr, tt.stderr) {
					t.Errorf("json=%t: exit %d, stderr %q; want exit %d ending in %q", asJSON, r.code, r.stderr, tt.code, tt.stderr)
				}
				if asJSON {
					if got := errorDocument(t, r.stdout).Error.Code; got != tt.kind {
						t.Errorf("json=true: error code = %q, want %q", got, tt.kind)
					}
				} else if r.stdout != "" {
					t.Errorf("stdout = %q, want nothing", r.stdout)
				}
				requireNoSecret(t, r, description, "another-client")
				if w.fileBytes() != "" {
					t.Errorf("json=%t: a refused login stored something", asJSON)
				}
				if n := len(w.api.requests()); n != 0 {
					t.Errorf("requests that reached the server = %d, want 0", n)
				}
			}
		})
	}
}

func TestLoginEndsAsCanceledWhenItsContextEndsAndStoresNothing(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	ctx, cancel := context.WithCancel(postgrestest.Context(t))
	defer cancel()
	var stdout bytes.Buffer
	stderr := newWatchedStderr(w.iss.URL())
	done := make(chan int, 1)
	go func() { done <- RunWith(ctx, w.cfg, []string{"login"}, &stdout, stderr, w.deps()) }()
	select {
	case <-stderr.url:
	case <-time.After(10 * time.Second):
		t.Fatal("no authorization URL")
	}
	cancel() // Ctrl-C
	select {
	case code := <-done:
		if code != ExitFailure || !strings.HasSuffix(stderr.String(), "cohivela: unavailable: login.Run (rule=canceled)\n") || stdout.Len() != 0 {
			t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 and the rule canceled", code, stdout.String(), stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the login did not end after its context did")
	}
	if w.fileBytes() != "" {
		t.Error("a login that was canceled stored something")
	}
}

func TestLoginWithoutAConfigurationDirectoryIsInvalidAndContactsNoone(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	deps := w.deps()
	deps.ConfigDir = func() (string, error) { return "", os.ErrNotExist }
	for _, cmd := range []string{"login", "logout"} {
		var stdout, stderr bytes.Buffer
		code := RunWith(postgrestest.Context(t), w.cfg, []string{cmd}, &stdout, &stderr, deps)
		if code != ExitUsage || stderr.String() != "cohivela: invalid: login.Open (rule=no_config_directory)\n" || stdout.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 2 and the rule no_config_directory", cmd, code, stdout.String(), stderr.String())
		}
	}
	if n := w.issuerLog.count(); n != 0 {
		t.Errorf("requests to the issuer = %d, want 0", n)
	}
}

// TestLoginRefusesWhatItMustBeforeSendingOpeningOrListeningOnAnything is the table of
// 09 §9.6, Mode and settings, for login: each refusal comes in the order the design
// gives, sends nothing to the server or the issuer, asks for no directory, listens on
// nothing and shows no value (TEST-E2E-10).
func TestLoginRefusesWhatItMustBeforeSendingOpeningOrListeningOnAnything(t *testing.T) {
	t.Parallel()
	const (
		actorRule = "cohivela: usage: login acts for no principal of a workspace: it takes no --as and no COHIVELA_ACTOR\n"
		tokenRule = "cohivela: usage: login is for a person: COHIVELA_TOKEN is set, and an agent or service starts no login (unset it to log in)\n"
		canary    = "canary-value-7731"
	)
	settingLine := func(rule, variable string) string {
		return "cohivela: invalid: cli.settings (rule=" + rule + " variable=" + variable + ")\n"
	}
	tests := []struct {
		name   string
		mod    func(*config.Config)
		args   []string
		code   int
		kind   string
		stderr string // exact for an error with a kind; the start of it for a usage error
	}{
		{"no server URL", func(c *config.Config) { c.ServerURL = "" }, nil, ExitUsage, "invalid",
			"cohivela: invalid: config.Require (rule=required variable=COHIVELA_SERVER_URL)\n"},
		{"a server URL that is not allowed", func(c *config.Config) { c.ServerURL = "http://example.com/" + canary }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_SERVER_URL")},
		{"a token is set", func(c *config.Config) { c.Token = testToken }, nil, ExitUsage, "usage", tokenRule},
		{"a token that is no token is set: login does not read it", func(c *config.Config) { c.Token = canary }, nil, ExitUsage, "usage", tokenRule},
		{"the server URL is checked before the token", func(c *config.Config) { c.ServerURL = ""; c.Token = testToken }, nil, ExitUsage, "invalid",
			"cohivela: invalid: config.Require (rule=required variable=COHIVELA_SERVER_URL)\n"},
		{"a malformed server URL is checked before the token", func(c *config.Config) { c.ServerURL = canary; c.Token = testToken }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_SERVER_URL")},
		{"--as", nil, []string{"--as", "bob"}, ExitUsage, "usage", actorRule},
		{"an empty --as", nil, []string{"--as", ""}, ExitUsage, "usage", actorRule},
		{"COHIVELA_ACTOR", func(c *config.Config) { c.Actor = "bob" }, nil, ExitUsage, "usage", actorRule},
		{"the actor rule comes before the settings", func(c *config.Config) { c.ServerURL = ""; c.Token = testToken; c.LoginPort = canary }, []string{"--as", "bob"},
			ExitUsage, "usage", actorRule},
		{"an argument", func(c *config.Config) { c.ServerURL = "" }, []string{"extra"}, ExitUsage, "usage", "cohivela: usage: login takes 0 argument(s), got 1\n"},
		{"a flag it does not have", func(c *config.Config) { c.ServerURL = "" }, []string{"--bogus"}, ExitUsage, "usage", "cohivela: usage: login: flag provided but not defined: -bogus\n"},
		{"the token comes before the port", func(c *config.Config) { c.Token = testToken; c.LoginPort = canary }, nil, ExitUsage, "usage", tokenRule},
		{"the port comes before the issuer", func(c *config.Config) { c.LoginPort = canary; c.OIDCIssuer = "" }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_LOGIN_PORT")},
		{"no issuer", func(c *config.Config) { c.OIDCIssuer = "" }, nil, ExitUsage, "invalid", settingLine("required", "COHIVELA_OIDC_ISSUER")},
		{"the issuer is checked before the client ID", func(c *config.Config) { c.OIDCIssuer = "http://" + canary; c.OIDCClientID = "" }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_OIDC_ISSUER")},
		{"no client ID", func(c *config.Config) { c.OIDCClientID = "" }, nil, ExitUsage, "invalid", settingLine("required", "COHIVELA_OIDC_CLIENT_ID")},
		{"a client ID with a space", func(c *config.Config) { c.OIDCClientID = "a " + canary }, nil, ExitUsage, "invalid", settingLine("malformed", "COHIVELA_OIDC_CLIENT_ID")},
		{"a client ID with a control character", func(c *config.Config) { c.OIDCClientID = "a\x01" + canary }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_OIDC_CLIENT_ID")},
	}
	for _, issuer := range []string{
		"http://issuer.example", "https://", "https://issuer.example/?q=" + canary, "https://issuer.example/#" + canary, "https://user@issuer.example/" + canary,
		"https://issuer.example/ " + canary, "https://issuer.example/é" + canary, "issuer.example/" + canary, canary,
	} {
		tests = append(tests, struct {
			name   string
			mod    func(*config.Config)
			args   []string
			code   int
			kind   string
			stderr string
		}{"an issuer that is not allowed: " + issuer, func(c *config.Config) { c.OIDCIssuer = issuer }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_OIDC_ISSUER")})
	}
	for _, port := range []string{"abc", "+1024", "-1", "01024", "00", "1e3", " 1024", "1024 ", "0x400", "10 24", "١٠٢٤", canary} {
		tests = append(tests, struct {
			name   string
			mod    func(*config.Config)
			args   []string
			code   int
			kind   string
			stderr string
		}{"a port that is malformed: " + port, func(c *config.Config) { c.LoginPort = port }, nil, ExitUsage, "invalid",
			settingLine("malformed", "COHIVELA_LOGIN_PORT")})
	}
	for _, port := range []string{"0", "1", "80", "1023", "65536", "99999", "100000", "99999999999999999999"} {
		tests = append(tests, struct {
			name   string
			mod    func(*config.Config)
			args   []string
			code   int
			kind   string
			stderr string
		}{"a port out of range: " + port, func(c *config.Config) { c.LoginPort = port }, nil, ExitUsage, "invalid",
			settingLine("out_of_range", "COHIVELA_LOGIN_PORT")})
	}
	w := newLoginWorld(t, anyAnswer)
	db := newCountingDB(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := w.cfg
			cfg.DatabaseURL = db.url
			if tt.mod != nil {
				tt.mod(&cfg)
			}
			for _, asJSON := range []bool{false, true} {
				args := append([]string{"login"}, tt.args...)
				if asJSON {
					args = append(args, "--json")
				}
				r := w.run(cfg, args...)
				if r.code != tt.code || !strings.HasPrefix(r.stderr, tt.stderr) || (tt.kind != "usage" && r.stderr != tt.stderr) {
					t.Errorf("json=%t: exit %d, stderr %q; want exit %d and %q", asJSON, r.code, r.stderr, tt.code, tt.stderr)
				}
				if asJSON {
					if got := errorDocument(t, r.stdout).Error.Code; got != tt.kind {
						t.Errorf("json=true: error code = %q, want %q", got, tt.kind)
					}
				} else if r.stdout != "" {
					t.Errorf("stdout = %q, want nothing", r.stdout)
				}
				requireNoSecret(t, r, canary, testToken, dbPassword)
			}
		})
	}
	t.Cleanup(func() {
		// Run after every row: none of them sent, opened or listened on anything.
		if n := len(w.api.requests()); n != 0 {
			t.Errorf("requests that reached the server = %d, want 0", n)
		}
		if n := w.issuerLog.count(); n != 0 {
			t.Errorf("requests to the issuer = %d, want 0", n)
		}
		if n := w.configCalls.Load(); n != 0 {
			t.Errorf("the configuration directory was asked for %d times, want 0", n)
		}
		if n := db.conns.Load(); n != 0 {
			t.Errorf("connections made to the database = %d, want 0", n)
		}
	})
}

func TestLogoutRemovesTheLoginAndSaysWhatBecameOfTheRefreshToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		setup      func(w *loginWorld)
		removed    bool
		revocation string
		text       string
		revoked    int // revocation requests the provider received
	}{
		{"a login whose refresh token is revoked", nil, true, "revoked", "logged out\n", 1},
		{"a provider without a revocation endpoint", func(w *loginWorld) {
			w.iss.SetDiscovery(func(doc map[string]any) { delete(doc, "revocation_endpoint") })
		}, true, "not_supported", "logged out\nthe refresh token was not revoked: the provider names no revocation endpoint\n", 0},
		{"a revocation the provider does not confirm", func(w *loginWorld) {
			w.iss.Override(httpapitest.RevokePath, http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				http.Error(rw, "no", http.StatusInternalServerError)
			}))
		}, true, "failed", "logged out\nthe refresh token was not confirmed revoked: the provider may still accept it\n", 0},
		{"a login without a refresh token", func(w *loginWorld) {
			w.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
		}, true, "none", "logged out\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, asJSON := range []bool{false, true} {
				w := newLoginWorld(t, anyAnswer)
				if tt.setup != nil {
					tt.setup(w)
				}
				w.login()
				secrets := w.secrets()
				refresh := w.stored().RefreshToken
				args := []string{"logout"}
				if asJSON {
					args = append(args, "--json")
				}
				r := w.run(config.Config{}, args...) // logout needs no setting
				if r.code != ExitOK || r.stderr != "" {
					t.Errorf("json=%t: exit %d, stderr %q; want exit 0 and nothing on stderr", asJSON, r.code, r.stderr)
				}
				if asJSON {
					var doc logoutDocument
					strictDecode(t, r.stdout, &doc)
					if want := (logoutDocument{Schema: "cohivela.logout.v1", Removed: tt.removed, Revocation: tt.revocation}); doc != want {
						t.Errorf("document = %+v, want %+v", doc, want)
					}
				} else if r.stdout != tt.text {
					t.Errorf("stdout = %q, want %q", r.stdout, tt.text)
				}
				requireNoSecret(t, r, secrets...)
				if w.fileBytes() != "" {
					t.Errorf("json=%t: the login file is still there", asJSON)
				}
				if got := len(w.iss.RevokeRequests()); got != tt.revoked {
					t.Errorf("json=%t: revocation requests = %d, want %d", asJSON, got, tt.revoked)
				}
				if tt.revoked == 1 {
					if got := w.iss.RefreshTokenState(refresh); got != httpapitest.TokenRevoked {
						t.Errorf("json=%t: the refresh token is %s at the provider, want revoked", asJSON, got)
					}
				}
				if n := len(w.api.requests()); n != 0 {
					t.Errorf("requests that reached the server = %d, want 0", n)
				}
				// Logged out is logged out: the next command is not logged in and sends nothing.
				next := w.run(w.cfg, "whoami")
				if next.code != ExitUnauthenticated || next.stderr != "cohivela: unauthenticated: login.Load (rule=not_logged_in)\n" {
					t.Errorf("json=%t: whoami after logout: exit %d, stderr %q; want exit 6 and not_logged_in", asJSON, next.code, next.stderr)
				}
				if n := len(w.api.requests()); n != 0 {
					t.Errorf("requests that reached the server after logout = %d, want 0", n)
				}
			}
		})
	}
}

func TestLogoutWithoutALoginSucceedsWithNothingRemoved(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	if err := os.MkdirAll(filepath.Join(w.dir, "cohivela"), 0o700); err != nil { // a directory with no file, and one with no directory
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"an empty directory": w.dir, "no directory": t.TempDir()} {
		w.dir = dir
		r := w.run(config.Config{}, "logout")
		if r.code != ExitOK || r.stdout != "no stored login\n" || r.stderr != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 0 and \"no stored login\"", name, r.code, r.stdout, r.stderr)
		}
		r = w.run(config.Config{}, "logout", "--json")
		var doc logoutDocument
		strictDecode(t, r.stdout, &doc)
		if r.code != ExitOK || doc != (logoutDocument{Schema: "cohivela.logout.v1", Removed: false, Revocation: "none"}) {
			t.Errorf("%s: exit %d, document %+v; want removed false and revocation none", name, r.code, doc)
		}
	}
	if n := w.issuerLog.count(); n != 0 {
		t.Errorf("requests to the issuer = %d, want 0", n)
	}
}

func TestLogoutIgnoresTheTokenTheServerAndTheWorkspaceAndRefusesWhatItMust(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	w.login()
	cfg := w.cfg
	cfg.Token = testToken // logout ignores COHIVELA_TOKEN, and does not even check it
	cfg.Workspace = ""
	if r := w.run(cfg, "logout"); r.code != ExitOK || r.stdout != "logged out\n" {
		t.Errorf("logout with a token set: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	for name, tt := range map[string]struct {
		cfg  config.Config
		args []string
		want string
	}{
		"--as":           {config.Config{}, []string{"--as", "bob"}, "cohivela: usage: logout acts for no principal of a workspace: it takes no --as and no COHIVELA_ACTOR\n"},
		"an empty --as":  {config.Config{}, []string{"--as", ""}, "cohivela: usage: logout acts for no principal of a workspace: it takes no --as and no COHIVELA_ACTOR\n"},
		"COHIVELA_ACTOR": {config.Config{Actor: "bob"}, nil, "cohivela: usage: logout acts for no principal of a workspace: it takes no --as and no COHIVELA_ACTOR\n"},
		"an argument":    {config.Config{}, []string{"now"}, "cohivela: usage: logout takes 0 argument(s), got 1\n"},
	} {
		r := w.run(tt.cfg, append([]string{"logout"}, tt.args...)...)
		if r.code != ExitUsage || !strings.HasPrefix(r.stderr, tt.want) || r.stdout != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 2 and %q", name, r.code, r.stdout, r.stderr, tt.want)
		}
	}
}

func TestLogoutRemovesAFileThatIsNotSafeAndSaysThatItWasNotConfirmed(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	w.login()
	if err := os.Chmod(w.file(), 0o644); err != nil { // group and other may read it: unsafe
		t.Fatal(err)
	}
	r := w.run(config.Config{}, "logout", "--json")
	var doc logoutDocument
	strictDecode(t, r.stdout, &doc)
	if r.code != ExitOK || doc != (logoutDocument{Schema: "cohivela.logout.v1", Removed: true, Revocation: "failed"}) || w.fileBytes() != "" {
		t.Errorf("exit %d, document %+v, file %q; want it removed with the revocation failed", r.code, doc, w.fileBytes())
	}
	if n := len(w.iss.RevokeRequests()); n != 0 {
		t.Errorf("revocation requests = %d, want 0: an unsafe file is removed without being read", n)
	}

	// An unsafe directory is not removed, and logout says so.
	w.login()
	if err := os.Chmod(filepath.Dir(w.file()), 0o755); err != nil {
		t.Fatal(err)
	}
	r = w.run(config.Config{}, "logout")
	if r.code != ExitUsage || r.stderr != "cohivela: invalid: login.Delete (rule=login_file_unsafe)\n" || w.fileBytes() == "" {
		t.Errorf("exit %d, stderr %q; want exit 2, login_file_unsafe and the file left", r.code, r.stderr)
	}
}

// TestLoginURLIsTheOnlyThingThatReachesTheIssuerHostsOfTheDocument checks that the
// requests of a login go to the issuer and to nothing the Cohivela server owns.
func TestLoginTalksOnlyToTheIssuer(t *testing.T) {
	t.Parallel()
	w := newLoginWorld(t, anyAnswer)
	w.login()
	for _, req := range w.issuerLog.reqs {
		_, rest, _ := strings.Cut(req, " ")
		host, _, _ := strings.Cut(rest, "/")
		u, err := url.Parse(w.iss.URL())
		if err != nil || host != u.Host {
			t.Errorf("request %q went to a host other than the issuer's %s", req, u.Host)
		}
	}
	if len(w.issuerLog.reqs) == 0 {
		t.Error("the login made no request to the issuer")
	}
}
