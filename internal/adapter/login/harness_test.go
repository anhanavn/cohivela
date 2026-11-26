package login

// The harness of the login tests: a fake issuer, a deterministic source of
// randomness (so that a test knows the nonce an ID token must carry), a store
// that records what it is given, and a browser that requests the printed URL
// and the callback it redirects to (TEST-E2E-11).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// testBound limits every call a test makes (TEST-GEN-09).
const testBound = 10 * time.Second

// epoch is the instant of the fixture's clock and of its issuer's.
var epoch = time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// blockRandom is a source of randomness whose n-th 32 bytes are all the byte n
// (n from 1), so the state of a login is block 1, its nonce block 2 and its
// PKCE verifier block 3, whatever the order a test reads in.
type blockRandom struct {
	mu   sync.Mutex
	next byte
	used int
}

func (r *blockRandom) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next == 0 {
		r.next = 1
	}
	for i := range p {
		p[i] = r.next
		if r.used++; r.used == secretBytes {
			r.next, r.used = r.next+1, 0
		}
	}
	return len(p), nil
}

func blockText(n byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{n}, secretBytes))
}

var (
	wantState    = blockText(1)
	wantNonce    = blockText(2)
	wantVerifier = blockText(3)
)

// memStore is a Saver that keeps what it is given.
type memStore struct {
	mu    sync.Mutex
	saved []Login
	err   error // returned by Save, which then keeps nothing
}

func (s *memStore) Save(_ context.Context, l Login) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.saved = append(s.saved, l)
	return nil
}

func (s *memStore) logins() []Login {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.saved)
}

// prompt is the standard error stream of a login: it keeps what is written and
// tells when the URL, the second line, is complete.
type prompt struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	ready chan struct{}
	once  sync.Once
}

func newPrompt() *prompt { return &prompt{ready: make(chan struct{})} }

func (p *prompt) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := p.buf.Write(b)
	if bytes.Count(p.buf.Bytes(), []byte("\n")) >= 2 {
		p.once.Do(func() { close(p.ready) })
	}
	return n, err
}

func (p *prompt) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// authURL waits for the URL and returns it.
func (p *prompt) authURL(ctx context.Context) (string, error) {
	select {
	case <-p.ready:
	case <-ctx.Done():
		return "", fmt.Errorf("no URL was printed: %w", ctx.Err())
	}
	lines := strings.Split(p.String(), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Open this URL") {
		return "", fmt.Errorf("the prompt is %q, want an invitation and the URL", lines)
	}
	return lines[1], nil
}

// recordingTransport records every request the login makes.
type recordingTransport struct {
	rt   http.RoundTripper
	mu   sync.Mutex
	reqs []string // "METHOD host path"
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req.Method+" "+req.URL.Host+req.URL.Path)
	r.mu.Unlock()
	return r.rt.RoundTrip(req)
}

func (r *recordingTransport) CloseIdleConnections() { closeIdle(r.rt) }

func (r *recordingTransport) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// hosts is the set of hosts the login contacted.
func (r *recordingTransport) hosts() []string {
	var hosts []string
	for _, req := range r.requests() {
		host := strings.Fields(req)[1]
		host, _, _ = strings.Cut(host, "/")
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return hosts
}

// fixture is one login against one fake issuer.
type fixture struct {
	t      testing.TB
	iss    *httpapitest.Issuer
	store  *memStore
	prompt *prompt
	rec    *recordingTransport
	cfg    Config
	deps   Deps
}

// newFixture returns a fixture whose issuer and login share the clock epoch and
// whose randomness is blockRandom.
func newFixture(t testing.TB) *fixture {
	t.Helper()
	return newFixtureClock(t, fixedClock{epoch})
}

// newFixtureClock is newFixture with the clock clk, which the issuer and the
// login share: a test of a renewal moves it between the login and the renewal.
func newFixtureClock(t testing.TB, clk clock.Clock) *fixture {
	t.Helper()
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(clk))
	f := &fixture{
		t: t, iss: iss, store: &memStore{}, prompt: newPrompt(),
		rec: &recordingTransport{rt: iss.Transport()},
		cfg: Config{Issuer: iss.URL(), ClientID: iss.ClientID, ServerURL: "https://cohivela.example"},
	}
	f.deps = Deps{Clock: clk, Random: &blockRandom{}, Transport: f.rec, Store: f.store, Prompt: f.prompt}
	return f
}

// outcome is what Run returned.
type outcome struct {
	res Result
	err error
}

// start runs the login in a goroutine and returns the channel of its outcome.
// The test must receive from it (wait does), so that no goroutine outlives it.
func (f *fixture) start(ctx context.Context) <-chan outcome {
	ch := make(chan outcome, 1)
	go func() {
		res, err := Run(ctx, f.cfg, f.deps)
		ch <- outcome{res, err}
	}()
	return ch
}

// wait returns the outcome of a login that has to end soon.
func (f *fixture) wait(ch <-chan outcome) outcome {
	f.t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(testBound):
		f.t.Fatal("the login did not end")
		return outcome{}
	}
}

func boundedContext(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testBound)
	t.Cleanup(cancel)
	return ctx
}

// browse plays the person: it waits for the printed URL, requests it at the
// fake issuer and returns the callback URL of the redirect. rewrite, when it is
// not nil, changes the printed URL first (for an authorization endpoint that
// is not at the issuer's address).
func (f *fixture) browse(ctx context.Context, rewrite func(u *url.URL)) *url.URL {
	f.t.Helper()
	printed, err := f.prompt.authURL(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	u, err := url.Parse(printed)
	if err != nil {
		f.t.Fatalf("the printed URL %q cannot be parsed: %v", printed, err)
	}
	if rewrite != nil {
		rewrite(u)
	}
	loc, err := f.iss.Authorize(ctx, u.String())
	if err != nil {
		f.t.Fatalf("Authorize: %v", err)
	}
	cb, err := url.Parse(loc)
	if err != nil {
		f.t.Fatalf("the redirect %q cannot be parsed: %v", loc, err)
	}
	return cb
}

// page is the answer of the callback listener.
type page struct {
	status int
	header http.Header
	body   string
	closed bool // the connection was closed after the answer
}

// get requests rawURL at the listener with a client of its own, as a browser
// does. host, when it is not empty, is the Host header.
func get(ctx context.Context, method, rawURL, host string) (page, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return page{}, err
	}
	if host != "" {
		req.Host = host
	}
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return page{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return page{resp.StatusCode, resp.Header, string(body), resp.Close}, err
}

// call requests the callback URL u, which the test may have edited.
func (f *fixture) call(ctx context.Context, method string, u *url.URL, host string) page {
	f.t.Helper()
	p, err := get(ctx, method, u.String(), host)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, u.Redacted(), err)
	}
	return p
}

// complete plays a whole login: the browser, then the callback as it is.
func (f *fixture) complete() outcome {
	f.t.Helper()
	ctx := boundedContext(f.t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	f.call(ctx, http.MethodGet, cb, "")
	return f.wait(ch)
}

// withQuery returns u with its query changed by edit.
func withQuery(u *url.URL, edit func(q url.Values)) *url.URL {
	c := *u
	q := c.Query()
	edit(q)
	c.RawQuery = q.Encode()
	return &c
}

// kindRule returns the kind and the rule of a login error, and fails the test
// when err is not an *errs.Error.
func kindRule(t testing.TB, err error) (errs.Kind, string) {
	t.Helper()
	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		t.Fatalf("error %v is not an *errs.Error", err)
	}
	return e.Kind, e.Detail["rule"]
}

// wantError checks that err is an errs.Error of the kind and rule, from the
// operation login.Run, with no detail but the rule and, when given, the variable.
func wantError(t testing.TB, err error, kind errs.Kind, rule string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Run succeeded, want %s with rule %s", kind, rule)
	}
	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		t.Fatalf("error %v is not an *errs.Error", err)
	}
	if e.Kind != kind || e.Detail["rule"] != rule || e.Op != opRun {
		t.Errorf("error = %s %s (rule %q), want %s %s (rule %q)", e.Op, e.Kind, e.Detail["rule"], opRun, kind, rule)
	}
	for k := range e.Detail {
		if k != "rule" && k != "variable" {
			t.Errorf("the error has the detail %q: only rule and variable are allowed", k)
		}
	}
}

// texts is every way an error prints, and the text of every error in its chain.
func texts(err error) []string {
	if err == nil {
		return nil
	}
	out := []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), fmt.Sprintf("%s", err)}
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		out = append(out, e.Error())
	}
	if e, ok := errors.AsType[*errs.Error](err); ok {
		out = append(out, e.Op, e.Message())
		for _, v := range e.Detail {
			out = append(out, v)
		}
	}
	return out
}

// requireNoSecret checks that none of the secrets is in the error or in the
// other texts: the prompt, a result printed with every verb (TEST-NEG-07).
func requireNoSecret(t testing.TB, err error, others []string, secrets ...string) {
	t.Helper()
	all := append(texts(err), others...)
	for _, secret := range secrets {
		if secret == "" {
			t.Fatal("an empty secret matches everything: the test is wrong")
		}
		for _, text := range all {
			if strings.Contains(text, secret) {
				t.Errorf("a text of the login repeats the secret %q...: %q", secret[:min(8, len(secret))], text)
			}
		}
	}
}

// claimOf returns the claim of a compact token's payload, as encoding/json
// reads it.
func claimOf(t testing.TB, token, name string) any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d segments, want 3", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("the payload of the token cannot be decoded: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("the payload of the token cannot be read: %v", err)
	}
	return claims[name]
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

// requireCallbackClosed checks that the listener of the callback URL cb is gone.
func requireCallbackClosed(t testing.TB, cb *url.URL) {
	t.Helper()
	if !closedPort(cb.Host) {
		t.Errorf("something still listens at the callback address %s", cb.Host)
	}
}
