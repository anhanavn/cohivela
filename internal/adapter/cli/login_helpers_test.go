//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

// A person's machine for the tests of login, logout, the stored login in use and
// step-up (TEST-E2E-10, TEST-E2E-11): a fake issuer, a clock the test moves, a
// configuration directory of the test's own (TEST-NEG-10), a server of the test that
// counts what reaches it, and a browser that requests the printed URL and the
// callback it redirects to. Nothing here reads the real configuration directory.

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/adapter/login"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// worldEpoch is the instant the clock of a world starts at.
var worldEpoch = time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

// requestLog is the transport to the issuer: it records every request and passes
// it on.
type requestLog struct {
	rt   http.RoundTripper
	mu   sync.Mutex
	reqs []string // "METHOD host path"
}

func (l *requestLog) RoundTrip(req *http.Request) (*http.Response, error) {
	l.mu.Lock()
	l.reqs = append(l.reqs, req.Method+" "+req.URL.Host+req.URL.Path)
	l.mu.Unlock()
	return l.rt.RoundTrip(req)
}

func (l *requestLog) CloseIdleConnections() {
	if c, ok := l.rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func (l *requestLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.reqs)
}

// watchedStderr is the standard error stream of a command that a test reads while it
// runs: it keeps what is written and says when the authorization URL, a line that
// starts with the issuer's address, is complete.
type watchedStderr struct {
	prefix string
	mu     sync.Mutex
	buf    bytes.Buffer
	url    chan string
	once   sync.Once
}

func newWatchedStderr(issuer string) *watchedStderr {
	return &watchedStderr{prefix: issuer, url: make(chan string, 1)}
}

func (s *watchedStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.buf.Write(p)
	lines := strings.Split(s.buf.String(), "\n")
	for _, line := range lines[:len(lines)-1] { // the last element is a line still being written
		if strings.HasPrefix(line, s.prefix) {
			s.once.Do(func() { s.url <- line })
		}
	}
	return n, err
}

func (s *watchedStderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// loginWorld is one person's machine and the server they talk to.
type loginWorld struct {
	t           *testing.T
	iss         *httpapitest.Issuer
	clk         *movingClock
	dir         string // the configuration directory of the test
	api         *fakeAPI
	issuerLog   *requestLog
	configCalls atomic.Int64 // how often a command asked where the configuration directory is
	terminal    atomic.Bool  // whether stderr is a terminal
	cfg         config.Config
}

// newLoginWorld starts a fake issuer, and a server that answers with answer. The
// configuration has the server, the issuer and the client of both, and a workspace.
func newLoginWorld(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *loginWorld {
	t.Helper()
	clk := &movingClock{t: worldEpoch}
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(clk))
	w := &loginWorld{t: t, iss: iss, clk: clk, dir: t.TempDir(), issuerLog: &requestLog{rt: iss.Transport()}, api: newFakeAPI(t, answer)}
	w.cfg = config.Config{ServerURL: w.api.srv.URL, OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, Workspace: "ws-login"}
	return w
}

func (w *loginWorld) deps() Deps {
	return Deps{
		Clock: w.clk, IssuerTransport: w.issuerLog, Terminal: w.terminal.Load,
		ConfigDir: func() (string, error) { w.configCalls.Add(1); return w.dir, nil },
	}
}

// run runs one command line that needs no browser.
func (w *loginWorld) run(cfg config.Config, args ...string) cliResult {
	w.t.Helper()
	var stdout, stderr bytes.Buffer
	code := RunWith(postgrestest.Context(w.t), cfg, args, &stdout, &stderr, w.deps())
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// runBrowsing runs one command line that may print an authorization URL: the person
// opens it when it is printed, which is the browser of TEST-E2E-11. during, when it is
// not nil, runs after the provider has answered and before the callback is requested.
// A command that ends before it prints the URL is the result.
func (w *loginWorld) runBrowsing(cfg config.Config, during func(), args ...string) cliResult {
	w.t.Helper()
	ctx := postgrestest.Context(w.t)
	var stdout bytes.Buffer
	stderr := newWatchedStderr(w.iss.URL())
	done := make(chan int, 1)
	go func() { done <- RunWith(ctx, cfg, args, &stdout, stderr, w.deps()) }()
	var code int
	select {
	case authURL := <-stderr.url:
		w.browse(ctx, authURL, during)
		select {
		case code = <-done:
		case <-time.After(10 * time.Second):
			w.t.Fatal("the command did not end after the login")
		}
	case code = <-done: // the command ended without printing a URL
	case <-time.After(10 * time.Second):
		w.t.Fatal("the command printed no authorization URL and did not end")
	}
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// browse plays the person at the provider: it requests the authorization URL, then
// the callback of the redirect.
func (w *loginWorld) browse(ctx context.Context, authURL string, during func()) {
	w.t.Helper()
	loc, err := w.iss.Authorize(ctx, authURL)
	if err != nil {
		w.t.Fatalf("Authorize: %v", err)
	}
	if during != nil {
		during()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		w.t.Fatalf("callback request: %v", err)
	}
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		w.t.Fatalf("the callback of the login: %v", err)
	}
	_ = resp.Body.Close()
}

// login logs the person in through the CLI and fails the test when that does not
// work.
func (w *loginWorld) login(args ...string) cliResult {
	w.t.Helper()
	r := w.runBrowsing(w.cfg, nil, append([]string{"login"}, args...)...)
	if r.code != ExitOK {
		w.t.Fatalf("login: exit %d, stderr %q", r.code, r.stderr)
	}
	return r
}

// key is the key of the stored login of this world.
func (w *loginWorld) key() login.Key {
	return login.Key{ServerURL: w.api.srv.URL, Issuer: w.iss.URL(), ClientID: w.iss.ClientID}
}

// stored reads the stored login the way the CLI does.
func (w *loginWorld) stored() login.Login {
	w.t.Helper()
	store, err := login.Open(w.dir)
	if err != nil {
		w.t.Fatalf("login.Open: %v", err)
	}
	l, err := store.Load(postgrestest.Context(w.t), w.key())
	if err != nil {
		w.t.Fatalf("the stored login: %v", err)
	}
	return l
}

// save stores l, as a login of another time would.
func (w *loginWorld) save(l login.Login) {
	w.t.Helper()
	store, err := login.Open(w.dir)
	if err != nil {
		w.t.Fatalf("login.Open: %v", err)
	}
	if err := store.Save(postgrestest.Context(w.t), l); err != nil {
		w.t.Fatalf("Save: %v", err)
	}
}

// file is the path of the login file of this world.
func (w *loginWorld) file() string { return filepath.Join(w.dir, "cohivela", "login.json") }

// fileBytes is the login file as it is on disk, or "" when there is none.
func (w *loginWorld) fileBytes() string {
	w.t.Helper()
	b, err := os.ReadFile(w.file())
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		w.t.Fatalf("read the login file: %v", err)
	}
	return string(b)
}

// secrets are the tokens of the stored login, and what the provider and the server
// hold that no output of a command may repeat.
func (w *loginWorld) secrets(extra ...string) []string {
	w.t.Helper()
	l := w.stored()
	all := append([]string{l.IDToken, l.RefreshToken}, extra...)
	var out []string
	for _, s := range all {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// requireNoSecret fails when the output of a command shows one of secrets.
func requireNoSecret(t testing.TB, r cliResult, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s == "" {
			t.Fatal("an empty secret matches everything: the test is wrong")
		}
		if strings.Contains(r.stdout, s) || strings.Contains(r.stderr, s) {
			t.Errorf("the output shows a secret (%q...): stdout %q, stderr %q", s[:min(8, len(s))], r.stdout, r.stderr)
		}
	}
}
