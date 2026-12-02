package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The tests of the CLI's remote mode that need no database: the mode and settings
// table of 09 §9.6, what each request holds, and what the CLI prints for each kind
// of answer, against a server of the test that counts what reaches it. The tests of
// the two modes side by side, on a real handler and database, are in
// remote_db_test.go.

// testToken parses as a chv_ token, and no server knows it. Its bytes are synthetic.
var testToken = tenancy.FormatToken(uuid.MustParse("01890000-0000-7000-8000-0000000000aa"),
	[32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32})

// Canaries for what must reach no output: the text of a token that is no token, and
// of a server URL that is not allowed.
const (
	canaryToken = "canary-token-4411"
	canaryURL   = "://canary-url-9"
)

// seenRequest is what reached the server of a test.
type seenRequest struct {
	method, path, query, authorization, accept, key, body string
}

// fakeAPI is a server of the test, on a loopback address, that records every request
// and answers as the test says. A request that must not be sent shows as a count.
type fakeAPI struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []seenRequest
}

func newFakeAPI(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *fakeAPI {
	t.Helper()
	f := &fakeAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body)) // the answer may be a real handler, which reads the body again
		f.mu.Lock()
		f.seen = append(f.seen, seenRequest{method: r.Method, path: r.URL.EscapedPath(), query: r.URL.RawQuery,
			authorization: r.Header.Get("Authorization"), accept: r.Header.Get("Accept"), key: r.Header.Get("Idempotency-Key"), body: string(body)})
		f.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) requests() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenRequest(nil), f.seen...)
}

// only returns the one request that reached the server, or fails.
func (f *fakeAPI) only(t *testing.T) seenRequest {
	t.Helper()
	rs := f.requests()
	if len(rs) != 1 {
		t.Fatalf("requests that reached the server = %d (%+v), want 1", len(rs), rs)
	}
	return rs[0]
}

// reply writes an answer of the server as it writes one: JSON, UTF-8.
func reply(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// encodeDoc encodes v the way the server writes a success: JSON with no HTML escape.
func encodeDoc(t testing.TB, v any) string {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// errorBody encodes an error document the way the server writes one.
func errorBody(t testing.TB, code, message string, details map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(wire.NewError(code, message, details)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func meOf(handle, kind, slug string) wire.Me {
	id := uuid.MustParse("01890000-0000-7000-8000-0000000000bb")
	return wire.Me{Schema: "cohivela.me.v1", WorkspaceID: id, Workspace: slug,
		Principal: wire.Principal{ID: id, Kind: kind, Handle: handle, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
}

// countingDB stands for the database of a configuration that must not be used: a
// loopback address that counts the connections made to it and closes them. Its URL
// carries a password that must reach no output.
type countingDB struct {
	url   string
	conns atomic.Int64
}

func newCountingDB(t *testing.T) *countingDB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	db := &countingDB{url: "postgres://cohivela_app:" + dbPassword + "@" + ln.Addr().String() + "/cohivela?sslmode=disable"}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			db.conns.Add(1)
			_ = c.Close()
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return db
}

// remoteConfig is a configuration of the remote mode against api: the token, a
// workspace and a database URL that must stay unused.
func remoteConfig(api *fakeAPI, db *countingDB) config.Config {
	return config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws-remote", DatabaseURL: db.url}
}

// anyAnswer is the answer of a server that no test expects to be asked.
func anyAnswer(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusInternalServerError, `{"schema":"cohivela.error.v1","error":{"code":"internal","message":"unexpected error","details":{}}}`)
}

// errorDocument decodes the error document on stdout of a run with --json.
func errorDocument(t testing.TB, stdout string) wire.Error {
	t.Helper()
	var doc wire.Error
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(&doc); err != nil || dec.More() || doc.Schema != "cohivela.error.v1" {
		t.Fatalf("stdout = %q (%v), want one cohivela.error.v1 document", stdout, err)
	}
	return doc
}

// TestRemoteModeRefusesWhatItMustBeforeOpeningOrSendingAnything is the table of
// 09 §9.6, Mode and settings, as tests: each row that is refused sends nothing to the
// server and opens no connection to the database that the configuration names, in
// text and with --json, and no value of the configuration reaches the output. The
// order of the checks is part of it: the global flags, the local-only commands, the
// actor rule, the command's own flags, then the settings (TEST-E2E-10).
func TestRemoteModeRefusesWhatItMustBeforeOpeningOrSendingAnything(t *testing.T) {
	t.Parallel()
	const (
		localOnlyLine = "works on the database and has no remote mode: unset COHIVELA_SERVER_URL to use it"
		actorRule     = "--as and COHIVELA_ACTOR are for local mode: with COHIVELA_SERVER_URL set the credential names the actor"
		taskLine      = "01890000-0000-7000-8000-00000000000a"
	)
	api := newFakeAPI(t, anyAnswer)
	db := newCountingDB(t)
	tests := []struct {
		name   string
		mod    func(*config.Config)
		args   []string
		code   int
		kind   string // the code of the error document, and of the line
		stderr string // the line, or the start of it for a usage error, which the usage text follows
	}{
		{"workspace create is local only", nil, []string{"workspace", "create", "s", "--name", "N", "--first-human", "h"},
			ExitUsage, "usage", "cohivela: usage: workspace create " + localOnlyLine + "\n"},
		{"migrate is local only", nil, []string{"migrate", "up"}, ExitUsage, "usage", "cohivela: usage: migrate " + localOnlyLine + "\n"},
		{"doctor is local only", nil, []string{"doctor"}, ExitUsage, "usage", "cohivela: usage: doctor " + localOnlyLine + "\n"},
		{"serve is local only", nil, []string{"serve"}, ExitUsage, "usage", "cohivela: usage: serve " + localOnlyLine + "\n"},
		{"a local-only command is refused whatever the server URL holds", func(c *config.Config) { c.ServerURL = canaryURL },
			[]string{"doctor"}, ExitUsage, "usage", "cohivela: usage: doctor " + localOnlyLine + "\n"},
		{"a local-only command is refused whatever else is configured", func(c *config.Config) { c.Token = canaryToken; c.Workspace = ""; c.Actor = "bob" },
			[]string{"migrate", "up"}, ExitUsage, "usage", "cohivela: usage: migrate " + localOnlyLine + "\n"},
		{"local-only commands are refused before their own flags", nil, []string{"workspace", "create"},
			ExitUsage, "usage", "cohivela: usage: workspace create " + localOnlyLine + "\n"},
		{"--as is a usage error in remote mode", nil, []string{"principal", "list", "--as", "bob"}, ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"an empty --as is a usage error in remote mode, whatever its value", nil, []string{"principal", "list", "--as", ""},
			ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"--as= with no value is a usage error in remote mode", nil, []string{"principal", "list", "--as="},
			ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"an empty --as does not cancel COHIVELA_ACTOR in remote mode", func(c *config.Config) { c.Actor = "bob" },
			[]string{"principal", "list", "--as", ""}, ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"an empty --as comes before the command's own flags", nil, []string{"task", "show", "not-a-uuid", "--as", ""},
			ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"COHIVELA_ACTOR is a usage error in remote mode", func(c *config.Config) { c.Actor = "bob" },
			[]string{"principal", "list"}, ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"the actor rule comes before the command's own flags", nil, []string{"task", "show", "not-a-uuid", "--as", "bob"},
			ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"the actor rule comes before the settings", func(c *config.Config) { c.Token = canaryToken },
			[]string{"task", "show", taskLine, "--as", "bob"}, ExitUsage, "usage", "cohivela: usage: " + actorRule + "\n"},
		{"whoami takes no --as, with or without a server", func(c *config.Config) { c.ServerURL = "" },
			[]string{"whoami", "--as", "bob"}, ExitUsage, "usage", "cohivela: usage: whoami names the principal of the credential: it takes no --as and no COHIVELA_ACTOR\n"},
		{"whoami takes no --as, even an empty one", nil,
			[]string{"whoami", "--as", ""}, ExitUsage, "usage", "cohivela: usage: whoami names the principal of the credential: it takes no --as and no COHIVELA_ACTOR\n"},
		{"whoami takes no --as, even an empty one, without a server", func(c *config.Config) { c.ServerURL = "" },
			[]string{"whoami", "--as", ""}, ExitUsage, "usage", "cohivela: usage: whoami names the principal of the credential: it takes no --as and no COHIVELA_ACTOR\n"},
		{"whoami takes no COHIVELA_ACTOR", func(c *config.Config) { c.Actor = "bob" },
			[]string{"whoami"}, ExitUsage, "usage", "cohivela: usage: whoami names the principal of the credential: it takes no --as and no COHIVELA_ACTOR\n"},
		{"whoami takes no argument", nil, []string{"whoami", "x"}, ExitUsage, "usage", "cohivela: usage: whoami takes 0 argument(s), got 1\n"},
		{"the command's own flags come before the settings", func(c *config.Config) { c.ServerURL = canaryURL; c.Token = canaryToken },
			[]string{"task", "show", "not-a-uuid"}, ExitUsage, "invalid", "cohivela: invalid: cli.task (field=task_id rule=uuid)\n"},
		{"a server URL that is not allowed is invalid", func(c *config.Config) { c.ServerURL = "http://example.com/" + canaryURL },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_SERVER_URL)\n"},
		{"a token that is no token is invalid", func(c *config.Config) { c.Token = canaryToken },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_TOKEN)\n"},
		{"the server URL is checked before the token", func(c *config.Config) { c.ServerURL = canaryURL; c.Token = canaryToken },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_SERVER_URL)\n"},
		{"the token is checked before the workspace", func(c *config.Config) { c.Token = canaryToken; c.Workspace = "" },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_TOKEN)\n"},
		{"a missing workspace is invalid, as in local mode", func(c *config.Config) { c.Workspace = "" },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.actor (flag=--workspace rule=required variable=COHIVELA_WORKSPACE)\n"},
		{"the workspace is checked before the credential", func(c *config.Config) { c.Token = ""; c.Workspace = "" },
			[]string{"task", "show", taskLine}, ExitUsage, "invalid", "cohivela: invalid: cli.actor (flag=--workspace rule=required variable=COHIVELA_WORKSPACE)\n"},
		{"a keyed command that fails on a setting reports no key", func(c *config.Config) { c.Token = canaryToken },
			[]string{"principal", "add", "bot", "--kind", "agent"}, ExitUsage, "invalid", "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_TOKEN)\n"},
		{"a keyed command without a credential reports no key", func(c *config.Config) { c.Token = "" },
			[]string{"principal", "add", "bot", "--kind", "agent"}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Load (rule=not_logged_in)\n"},
		{"without a token the person is not logged in", func(c *config.Config) { c.Token = "" },
			[]string{"task", "show", taskLine}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Load (rule=not_logged_in)\n"},
		{"whoami without a token is not logged in either", func(c *config.Config) { c.Token = "" },
			[]string{"whoami"}, ExitUnauthenticated, "unauthenticated", "cohivela: unauthenticated: login.Load (rule=not_logged_in)\n"},
		{"whoami without a server URL names the variable", func(c *config.Config) { c.ServerURL = "" },
			[]string{"whoami"}, ExitUsage, "invalid", "cohivela: invalid: config.Require (rule=required variable=COHIVELA_SERVER_URL)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := remoteConfig(api, db)
			if tt.mod != nil {
				tt.mod(&cfg)
			}
			for _, asJSON := range []bool{false, true} {
				args := tt.args
				if asJSON {
					args = append(append([]string{}, args...), "--json")
				}
				r := runCLI(t, cfg, args...)
				if r.code != tt.code || !strings.HasPrefix(r.stderr, tt.stderr) {
					t.Errorf("json=%t: exit %d, stderr %q; want exit %d and %q", asJSON, r.code, r.stderr, tt.code, tt.stderr)
				}
				if tt.kind != "usage" && r.stderr != tt.stderr {
					t.Errorf("json=%t: stderr = %q, want exactly %q", asJSON, r.stderr, tt.stderr)
				}
				switch {
				case asJSON:
					if got := errorDocument(t, r.stdout).Error.Code; got != tt.kind {
						t.Errorf("json=true: error code = %q, want %q", got, tt.kind)
					}
				case r.stdout != "":
					t.Errorf("stdout = %q, want nothing", r.stdout)
				}
				for _, secret := range []string{canaryToken, canaryURL, dbPassword, testToken} {
					if strings.Contains(r.stdout, secret) || strings.Contains(r.stderr, secret) {
						t.Errorf("json=%t: the output shows %q: stdout %q, stderr %q", asJSON, secret, r.stdout, r.stderr)
					}
				}
			}
			// Nothing was sent, and no connection was made to the database the
			// configuration names. No row sends or opens anything, so the totals of
			// the server and the database, which the rows share, stay at zero.
			if n := len(api.requests()); n != 0 {
				t.Errorf("requests that reached the server = %d, want 0", n)
			}
			if n := db.conns.Load(); n != 0 {
				t.Errorf("connections made to the database = %d, want 0", n)
			}
		})
	}
}

// TestRemoteModeRefusesAServerURLThatIsNotAllowed: https, or http on a loopback IP
// literal, with a host and no user information, path, query or fragment (09 §9.6).
// The value is never shown, and nothing is sent.
func TestRemoteModeRefusesAServerURLThatIsNotAllowed(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, anyAnswer)
	for _, bad := range []string{
		"http://example.com", "http://localhost", "http://127.0.0.1.example.com", "http://[::ffff:127.0.0.1]",
		"https://user@example.com", "https://user:" + canaryToken + "@example.com", "https://example.com/v1", "https://example.com/%2F",
		"https://example.com?x=1", "https://example.com?", "https://example.com#frag", "https://example.com#",
		"ftp://example.com", "ws://example.com", "example.com:8080", "//example.com", "https://", "https://example.com:",
		" https://example.com", "https://example.com ", "https://exa mple.com", "not a url", canaryURL,
	} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{ServerURL: bad, Token: testToken, Workspace: "ws"}
			r := runCLI(t, cfg, "whoami")
			const want = "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_SERVER_URL)\n"
			if r.code != ExitUsage || r.stderr != want || r.stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, ExitUsage, want)
			}
		})
	}
	if n := len(api.requests()); n != 0 {
		t.Errorf("requests that reached the server = %d, want 0", n)
	}
}

// TestRemoteModeTakesAFinalSlashOfTheServerURLAndNoOtherChange: https://host/ is the
// server https://host (one final slash is dropped); a loopback IP literal over http
// is allowed.
func TestRemoteModeTakesAFinalSlashOfTheServerURLAndNoOtherChange(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, encodeDoc(t, meOf("bot", "agent", "ws")))
	})
	for _, suffix := range []string{"", "/"} {
		cfg := config.Config{ServerURL: api.srv.URL + suffix, Token: testToken, Workspace: "ws"}
		if r := runCLI(t, cfg, "whoami"); r.code != ExitOK || r.stdout != "bot (agent) in workspace ws\n" || r.stderr != "" {
			t.Errorf("server URL %q: exit %d, stdout %q, stderr %q; want the principal", suffix, r.code, r.stdout, r.stderr)
		}
	}
	for _, r := range api.requests() {
		if r.path != "/v1/workspaces/ws/me" {
			t.Errorf("path = %q, want /v1/workspaces/ws/me: a final slash of the URL adds none", r.path)
		}
	}
}

// TestRemoteModeRefusesATokenThatIsNoToken: it must parse as a chv_ token before
// anything is sent; the value is never shown, and there is no fall back.
func TestRemoteModeRefusesATokenThatIsNoToken(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, anyAnswer)
	for name, bad := range map[string]string{
		"a word":                 canaryToken,
		"the prefix alone":       "chv_",
		"one part":               "chv_" + canaryToken,
		"parts that are no id":   "chv_abc_def",
		"a token with a suffix":  testToken + "x",
		"a token in capitals":    strings.ToUpper(testToken),
		"a token with a space":   " " + testToken,
		"an ID token":            "aaaa.bbbb.cccc",
		"a token with a newline": testToken + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{ServerURL: api.srv.URL, Token: bad, Workspace: "ws"}
			r := runCLI(t, cfg, "whoami")
			const want = "cohivela: invalid: cli.settings (rule=malformed variable=COHIVELA_TOKEN)\n"
			if r.code != ExitUsage || r.stderr != want || r.stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, ExitUsage, want)
			}
		})
	}
	if n := len(api.requests()); n != 0 {
		t.Errorf("requests that reached the server = %d, want 0", n)
	}
}

// TestRemoteModeNeverUsesTheDatabaseAndSendsTheTokenOnlyAsTheCredential: a set
// COHIVELA_SERVER_URL wins over a database URL, which is ignored and never opened;
// the request names the workspace, carries the token as the bearer credential and
// no key, and the token is in no output.
func TestRemoteModeNeverUsesTheDatabaseAndSendsTheTokenOnlyAsTheCredential(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, encodeDoc(t, meOf("bot", "agent", "my team/x")))
	})
	db := newCountingDB(t)
	cfg := remoteConfig(api, db)
	cfg.Workspace = "my team/x" // a slug is sent percent-encoded, whatever bytes it holds
	r := runCLI(t, cfg, "whoami")
	if r.code != ExitOK || r.stdout != "bot (agent) in workspace my team/x\n" || r.stderr != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want the principal", r.code, r.stdout, r.stderr)
	}
	got := api.only(t)
	want := seenRequest{method: http.MethodGet, path: "/v1/workspaces/my%20team%2Fx/me", authorization: "Bearer " + testToken, accept: "application/json"}
	if got != want {
		t.Errorf("request = %+v, want %+v", got, want)
	}
	if n := db.conns.Load(); n != 0 {
		t.Errorf("connections made to the database = %d, want 0: its URL is ignored in remote mode", n)
	}
	if strings.Contains(r.stdout+r.stderr, testToken) {
		t.Errorf("the token is in the output: %q %q", r.stdout, r.stderr)
	}
}

// TestTheTokenIsNotReadInLocalMode: without COHIVELA_SERVER_URL the token is not
// looked at, so a malformed one is no error (09 §9.6).
func TestTheTokenIsNotReadInLocalMode(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Token: canaryToken, Workspace: "ws", Actor: "bob"}
	r := runCLI(t, cfg, "principal", "list")
	const want = "cohivela: invalid: config.Require (rule=required variable=COHIVELA_DATABASE_URL)\n"
	if r.code != ExitUsage || r.stderr != want || r.stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, ExitUsage, want)
	}
}

// TestTheLocalBackendHasNoWhoami: it answers with the missing variable, and a caller
// that built it with a server URL gets an error and no document.
func TestTheLocalBackendHasNoWhoami(t *testing.T) {
	t.Parallel()
	_, err := (&localBackend{}).whoami(t.Context())
	if e, ok := errors.AsType[*errs.Error](err); !ok || e.Kind != errs.Invalid || e.Detail["variable"] != config.EnvServerURL || e.Detail["rule"] != "required" {
		t.Errorf("whoami of the local backend without a URL = %v, want invalid naming COHIVELA_SERVER_URL with rule required", err)
	}
	d, err := (&localBackend{cfg: config.Config{ServerURL: "https://example.com"}}).whoami(t.Context())
	if err == nil || d.Doc.Schema != "" {
		t.Errorf("whoami of the local backend with a URL = %+v, %v, want an error and no document", d, err)
	}
}

// TestRemoteModePrintsTheAnswerAndWritesTheServersBytesWithJSON: the text of whoami,
// and with --json the bytes of the server unchanged, an unknown field and the
// server's own layout included (09 §9.6, Answers and errors).
func TestRemoteModePrintsTheAnswerAndWritesTheServersBytesWithJSON(t *testing.T) {
	t.Parallel()
	body := `{ "schema":"cohivela.me.v1", "a_new_field": [1, 2],"workspace_id":"01890000-0000-7000-8000-0000000000bb","workspace":"ws",` +
		`"principal":{"id":"01890000-0000-7000-8000-0000000000bb","kind":"agent","handle":"bot","display_name":"","disabled_at":null,"created_at":"2026-01-02T03:04:05Z"}}` + "\n"
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, body) })
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}

	if r := runCLI(t, cfg, "whoami"); r.code != ExitOK || r.stdout != "bot (agent) in workspace ws\n" || r.stderr != "" {
		t.Errorf("text: exit %d, stdout %q, stderr %q; want the principal on one line", r.code, r.stdout, r.stderr)
	}
	if r := runCLI(t, cfg, "whoami", "--json"); r.code != ExitOK || r.stdout != body || r.stderr != "" {
		t.Errorf("--json: exit %d, stdout %q, stderr %q; want the server's bytes %q", r.code, r.stdout, r.stderr, body)
	}
}

// TestRemoteModeSendsTheRevisionOfDecisionShowAsLocalModeReadsIt: 1 to 2,147,483,647 is
// sent as revision_no, 0 is the whole record, and any other number reads the whole
// record and ends not_found with rule no_such_revision, as in local mode, not as
// the invalid that the server would give (09 §9.6, Requests).
func TestRemoteModeSendsTheRevisionOfDecisionShowAsLocalModeReadsIt(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		doc := wire.Decision{Schema: "cohivela.decision.v1", SubjectKey: "cache/engine", LatestRevisionNo: 1,
			Revisions: []wire.Revision{{RevisionNo: 1, Status: "pending"}}}
		reply(w, http.StatusOK, encodeDoc(t, doc))
	})
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
	const notFound = "cohivela: not_found: cli.decision (rule=no_such_revision)\n"
	tests := []struct {
		name       string
		revision   []string
		wantQuery  string
		wantCode   int
		wantStderr string
	}{
		{"no revision is the whole record", nil, "", ExitOK, ""},
		{"revision 0 is the whole record", []string{"--revision", "0"}, "", ExitOK, ""},
		{"revision 1 is sent", []string{"--revision", "1"}, "revision_no=1", ExitOK, ""},
		{"the largest revision is sent", []string{"--revision", "2147483647"}, "revision_no=2147483647", ExitOK, ""},
		{"a number above it reads the whole record", []string{"--revision", "2147483648"}, "", ExitNotFound, notFound},
		{"a huge number reads the whole record", []string{"--revision", "9999999999"}, "", ExitNotFound, notFound},
		{"a negative number reads the whole record", []string{"--revision", "-1"}, "", ExitNotFound, notFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(api.requests())
			r := runCLI(t, cfg, append([]string{"decision", "show", "cache/engine"}, tt.revision...)...)
			if r.code != tt.wantCode || r.stderr != tt.wantStderr || (tt.wantCode != ExitOK && r.stdout != "") {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit %d and stderr %q", r.code, r.stdout, r.stderr, tt.wantCode, tt.wantStderr)
			}
			rs := api.requests()[before:]
			if len(rs) != 1 || rs[0].query != tt.wantQuery || rs[0].path != "/v1/workspaces/ws/decisions/cache%2Fengine" {
				t.Errorf("requests = %+v, want one for the record with the query %q", rs, tt.wantQuery)
			}
		})
	}
}

// TestRemoteModeSendsNoStateForAnEmptyOne: revalidation list --state "" is every
// state, as in local mode, where the server would refuse an empty state (09 §9.4).
func TestRemoteModeSendsNoStateForAnEmptyOne(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, encodeDoc(t, wire.Items{Schema: "cohivela.revalidation.items.v1"}))
	})
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
	for name, tt := range map[string]struct {
		args  []string
		query string
	}{
		"no state":                {[]string{"revalidation", "list"}, ""},
		"an empty state":          {[]string{"revalidation", "list", "--state", ""}, ""},
		"the state open":          {[]string{"revalidation", "list", "--state", "open"}, "state=open"},
		"a state that is unknown": {[]string{"revalidation", "list", "--state", "all"}, "state=all"},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(api.requests())
			if r := runCLI(t, cfg, tt.args...); r.code != ExitOK || r.stderr != "" {
				t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
			}
			if rs := api.requests()[before:]; len(rs) != 1 || rs[0].query != tt.query || rs[0].path != "/v1/workspaces/ws/revalidation/items" {
				t.Errorf("requests = %+v, want one with the query %q", rs, tt.query)
			}
		})
	}
}

// TestRemoteModeSendsTheHashOfAContentFileAndNeverItsPathOrContent: the file is read
// to compute a hash, and only the hash is sent (06 §6.1, GO-SEC-08).
func TestRemoteModeSendsTheHashOfAContentFileAndNeverItsPathOrContent(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, encodeDoc(t, wire.Version{Schema: "cohivela.dependency.version.v1", DependencyKey: "contract:x", Seq: 1}))
	})
	const content = "canary-file-content-3\n"
	path := filepath.Join(t.TempDir(), "canary-file-name-7.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
	r := runCLI(t, cfg, "dependency", "record", "contract:x", "--label", "v1", "--content-file", path, "--idempotency-key", "k1")
	if r.code != ExitOK {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	got := api.only(t)
	var in wire.RecordVersionRequest
	if err := json.Unmarshal([]byte(got.body), &in); err != nil || in.ContentHash != hex.EncodeToString(sum[:]) {
		t.Errorf("body = %q (%v), want the SHA-256 of the file as content_hash", got.body, err)
	}
	for _, leak := range []string{path, filepath.Base(path), "canary-file", content} {
		if all := got.path + got.query + got.body + got.authorization + got.key; strings.Contains(all, leak) {
			t.Errorf("the request holds %q: %+v", leak, got)
		}
	}
}

// TestRemoteModeSendsTheKeyItReportsAndRefusesOneTheServerCannotRead: the generated
// key is on stderr and in the header; a given one is sent as it is; a key with a
// space at an end cannot be an HTTP header value and is refused before anything is
// sent, where local mode accepts it (09 §9.6, Requests).
func TestRemoteModeSendsTheKeyItReportsAndRefusesOneTheServerCannotRead(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, encodeDoc(t, wire.Task{Schema: "cohivela.task.v1", ID: uuid.MustParse("01890000-0000-7000-8000-0000000000cc")}))
	})
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
	create := []string{"task", "create", "--title", "T", "--objective", "O", "--owner", "alice"}

	r := runCLI(t, cfg, create...)
	key := strings.TrimSuffix(strings.TrimPrefix(r.stderr, "idempotency key: "), "\n")
	if r.code != ExitOK || key == "" || strings.Contains(key, "\n") || r.stderr != "idempotency key: "+key+"\n" {
		t.Fatalf("exit %d, stderr %q; want the generated key on stderr and nothing else", r.code, r.stderr)
	}
	if got := api.only(t); got.key != key || got.method != http.MethodPost || got.path != "/v1/workspaces/ws/tasks" {
		t.Errorf("request = %+v, want a POST of the tasks with the key %q", got, key)
	}

	before := len(api.requests())
	r = runCLI(t, cfg, append(create, "--idempotency-key", "given-1")...)
	if r.code != ExitOK || r.stderr != "" {
		t.Errorf("a given key: exit %d, stderr %q, want nothing on stderr", r.code, r.stderr)
	}
	if rs := api.requests()[before:]; len(rs) != 1 || rs[0].key != "given-1" {
		t.Errorf("requests = %+v, want one with the key given-1", rs)
	}

	before = len(api.requests())
	r = runCLI(t, cfg, append(create, "--idempotency-key", " given-1")...)
	const want = "cohivela: invalid: client.CreateTask (field=idempotency_key rule=leading_or_trailing_space)\n"
	if r.code != ExitUsage || r.stderr != want || r.stdout != "" || len(api.requests()) != before {
		t.Errorf("a key with a leading space: exit %d, stdout %q, stderr %q, %d requests; want exit %d, %q and nothing sent", r.code, r.stdout, r.stderr, len(api.requests())-before, ExitUsage, want)
	}
}

// TestRemoteModePrintsTheServersErrorAsItsOwn: the code, the message and the details
// of an error the server wrote are the server's. On stderr the message is escaped
// like a short field and cut at 1,024 characters; with --json the document has the
// server's code, message and details as it sent them. A 500 stays "internal:
// unexpected error". The exit code is that of the kind (09 §9.6, Answers and errors).
func TestRemoteModePrintsTheServersErrorAsItsOwn(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 1500)
	hostile := "a\nb\tc\x1b[2J\u202E<d>&"
	forbiddenMessage := "httpapi.requireStepUp (actor_kind=agent rule=kind_not_allowed)"
	tests := []struct {
		name       string
		status     int
		code       string
		message    string
		details    map[string]string
		wantExit   int
		wantStderr string
		wantJSON   bool // --json writes the server's document
	}{
		{"a 401 is exit 6", 401, "unauthenticated", "authentication failed", nil, ExitUnauthenticated, "cohivela: unauthenticated: authentication failed\n", true},
		{"a stale login is exit 6 with its rule", 401, "unauthenticated", "recent login required", map[string]string{"rule": "recent_login_required"},
			ExitUnauthenticated, "cohivela: unauthenticated: recent login required\n", true},
		{"a 403 is exit 4 with the server's own operation", 403, "forbidden", forbiddenMessage, map[string]string{"actor_kind": "agent", "rule": "kind_not_allowed"},
			ExitForbidden, "cohivela: forbidden: " + forbiddenMessage + "\n", true},
		{"a 404 is exit 5", 404, "not_found", "task.Get", nil, ExitNotFound, "cohivela: not_found: task.Get\n", true},
		{"a revision conflict is exit 3", 409, "revision_conflict", "task.Transition (current_revision=4)", map[string]string{"current_revision": "4"},
			ExitConflict, "cohivela: revision_conflict: task.Transition (current_revision=4)\n", true},
		{"an idempotency conflict is exit 3", 409, "idempotency_conflict", "idempotency.Do", nil, ExitConflict, "cohivela: idempotency_conflict: idempotency.Do\n", true},
		{"a conflict is exit 3", 409, "conflict", "tenancy.AddPrincipal", nil, ExitConflict, "cohivela: conflict: tenancy.AddPrincipal\n", true},
		{"a 400 is exit 2", 400, "invalid", "httpapi.body (field=body rule=malformed)", map[string]string{"field": "body", "rule": "malformed"},
			ExitUsage, "cohivela: invalid: httpapi.body (field=body rule=malformed)\n", true},
		{"a 429 is exit 1", 429, "unavailable", "httpapi.rateLimit (rule=rate_limited)", map[string]string{"rule": "rate_limited"},
			ExitFailure, "cohivela: unavailable: httpapi.rateLimit (rule=rate_limited)\n", true},
		{"a 503 is exit 1 with its fixed text", 503, "unavailable", "service unavailable", map[string]string{"rule": "schema_behind"},
			ExitFailure, "cohivela: unavailable: service unavailable\n", true},
		{"a message is escaped on stderr and left alone in the document", 403, "forbidden", hostile, nil,
			ExitForbidden, "cohivela: forbidden: a␤b␉c?[2J?<d>&\n", true},
		{"a long message is cut at 1,024 characters on stderr", 404, "not_found", long, nil,
			ExitNotFound, "cohivela: not_found: " + strings.Repeat("é", 1024) + "\n", true},
		{"a 500 is internal whatever it says", 500, "internal", "boom: SELECT secret FROM somewhere", map[string]string{"sqlstate": "42P01"},
			ExitFailure, "cohivela: internal: unexpected error\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := errorBody(t, tt.code, tt.message, tt.details)
			api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) { reply(w, tt.status, body) })
			cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}

			r := runCLI(t, cfg, "whoami")
			if r.code != tt.wantExit || r.stderr != tt.wantStderr || r.stdout != "" {
				t.Errorf("text: exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, tt.wantExit, tt.wantStderr)
			}

			r = runCLI(t, cfg, "whoami", "--json")
			if r.code != tt.wantExit || r.stderr != tt.wantStderr {
				t.Errorf("--json: exit %d, stderr %q; want exit %d and %q", r.code, r.stderr, tt.wantExit, tt.wantStderr)
			}
			got := errorDocument(t, r.stdout)
			want := wire.NewError(tt.code, tt.message, tt.details)
			if !tt.wantJSON {
				want = wire.NewError("internal", "unexpected error", nil)
			}
			if got.Error.Code != want.Error.Code || got.Error.Message != want.Error.Message || len(got.Error.Details) != len(want.Error.Details) {
				t.Errorf("--json: document = %+v, want %+v", got, want)
			}
			for k, v := range want.Error.Details {
				if got.Error.Details[k] != v {
					t.Errorf("--json: details[%s] = %q, want %q", k, got.Error.Details[k], v)
				}
			}
			if tt.name == "a long message is cut at 1,024 characters on stderr" {
				if n := utf8.RuneCountInString(got.Error.Message); n != 1500 {
					t.Errorf("--json: the message has %d characters, want the server's 1500", n)
				}
			}
		})
	}
}

// TestRemoteModeNeverTakesAnAnswerThatIsNotTheServersForOne: a page of a proxy, a
// status of the table with another body, an unknown code, a success that breaks a
// rule: unavailable with rule unexpected_response and the status, exit 1, and never
// forbidden or unauthenticated (09 §9.6).
func TestRemoteModeNeverTakesAnAnswerThatIsNotTheServersForOne(t *testing.T) {
	t.Parallel()
	page := func(status int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "<html>canary-page-text</html>")
		}
	}
	tests := []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		status string
	}{
		{"a proxy's 502", page(502), "502"},
		{"a proxy's 401 page", page(401), "401"},
		{"a proxy's 403 page", page(403), "403"},
		{"a proxy's 407", page(407), "407"},
		{"a 200 page", page(200), "200"},
		{"a 403 JSON that is not an error document", func(w http.ResponseWriter, _ *http.Request) { reply(w, 403, `{"error":"nope"}`) }, "403"},
		{"a code that does not belong to the status", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 404, `{"schema":"cohivela.error.v1","error":{"code":"forbidden","message":"x","details":{}}}`)
		}, "404"},
		{"a code that is unknown", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 400, `{"schema":"cohivela.error.v1","error":{"code":"teapot","message":"x","details":{}}}`)
		}, "400"},
		{"a success with another schema", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 200, `{"schema":"cohivela.task.v1"}`)
		}, "200"},
		{"a success that is not JSON", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, `not json`) }, "200"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			api := newFakeAPI(t, tt.answer)
			cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
			r := runCLI(t, cfg, "whoami")
			want := "cohivela: unavailable: client.Me (rule=unexpected_response status=" + tt.status + ")\n"
			if r.code != ExitFailure || r.stderr != want || r.stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, ExitFailure, want)
			}
			if strings.Contains(r.stderr, "canary-page-text") {
				t.Errorf("stderr shows the page: %q", r.stderr)
			}
		})
	}
}

// TestRemoteModeFollowsNoRedirect: a 3xx is an answer the CLI does not understand,
// and the Location is never requested, so the token goes to the configured server only.
func TestRemoteModeFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	elsewhere := newFakeAPI(t, anyAnswer)
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.srv.URL+"/v1/workspaces/ws/me", http.StatusTemporaryRedirect)
	})
	cfg := config.Config{ServerURL: api.srv.URL, Token: testToken, Workspace: "ws"}
	r := runCLI(t, cfg, "whoami")
	const want = "cohivela: unavailable: client.Me (rule=unexpected_response status=307)\n"
	if r.code != ExitFailure || r.stderr != want || r.stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit %d, nothing and %q", r.code, r.stdout, r.stderr, ExitFailure, want)
	}
	if n := len(elsewhere.requests()); n != 0 {
		t.Errorf("requests at the Location = %d, want 0", n)
	}
	if strings.Contains(r.stderr, elsewhere.srv.URL) {
		t.Errorf("stderr shows the Location: %q", r.stderr)
	}
}

// TestRemoteModeSaysWhyThereWasNoAnswerWithoutShowingTheAddressOrTheToken: no
// connection, a server that does not speak TLS, an answer over its limit and a
// command that was cancelled are each `unavailable` with a rule of their own, exit 1,
// in text and with --json (09 §9.6, Answers and errors). The 45 seconds are a client
// test (adapter/client).
func TestRemoteModeSaysWhyThereWasNoAnswerWithoutShowingTheAddressOrTheToken(t *testing.T) {
	t.Parallel()
	plain := newFakeAPI(t, anyAnswer) // a server that speaks plain HTTP, reached over https
	tooLarge := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusForbidden, strings.Repeat("x", 64<<10+1)) // one byte over the limit of an error answer
	})
	closed := postgrestest.ClosedAddr(t)
	tests := []struct {
		name     string
		canceled bool
		server   string
		address  string // what must not be shown
		want     string
	}{
		{"no connection", false, "http://" + closed + "/", closed, "cohivela: unavailable: client.Me (rule=unreachable)\n"},
		{"a server that does not speak TLS", false, "https://" + strings.TrimPrefix(plain.srv.URL, "http://"), plain.srv.URL, "cohivela: unavailable: client.Me (rule=tls)\n"},
		{"an error answer over its limit", false, tooLarge.srv.URL, tooLarge.srv.URL, "cohivela: unavailable: client.Me (rule=response_too_large status=403)\n"},
		{"a command that was cancelled", true, plain.srv.URL, plain.srv.URL, "cohivela: unavailable: client.Me (rule=canceled)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{ServerURL: tt.server, Token: testToken, Workspace: "ws"}
			ctx, cancel := context.WithCancel(postgrestest.Context(t)) // made here: see the workspace tests
			defer cancel()
			if tt.canceled {
				cancel()
			}
			for _, asJSON := range []bool{false, true} {
				args := []string{"whoami"}
				if asJSON {
					args = append(args, "--json")
				}
				var stdout, stderr bytes.Buffer
				code := Run(ctx, cfg, args, &stdout, &stderr)
				if code != ExitFailure || stderr.String() != tt.want {
					t.Errorf("json=%t: exit %d, stderr %q; want exit %d and %q", asJSON, code, stderr.String(), ExitFailure, tt.want)
				}
				if asJSON {
					if doc := errorDocument(t, stdout.String()); doc.Error.Code != "unavailable" || doc.Error.Details["rule"] == "" {
						t.Errorf("json=true: document %+v, want unavailable with a rule", doc)
					}
				} else if stdout.Len() != 0 {
					t.Errorf("stdout = %q, want nothing", stdout.String())
				}
				for _, secret := range []string{tt.address, testToken, strings.TrimPrefix(tt.address, "http://")} {
					if strings.Contains(stderr.String()+stdout.String(), secret) {
						t.Errorf("json=%t: the output shows %q: %q %q", asJSON, secret, stdout.String(), stderr.String())
					}
				}
			}
		})
	}
}
