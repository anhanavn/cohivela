//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/adapter/login"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The M1 scenario (architecture/05-flows.md §5.1) with every step a person takes
// through the CLI too (architecture/09-server-mode.md §9.6): people log in with
// `cohivela login` at the fake issuer, and agents and services use COHIVELA_TOKEN as
// in remote_scenario_test.go. Every command is cli.RunWith in remote mode, against
// the HTTP server on a real listener on 127.0.0.1 in the wrapper `serve` runs its
// handler in, over the real database; no step goes over raw HTTP. The person's
// settings name a database that nothing listens on, which the remote mode must
// ignore, and each person has a configuration directory of their own
// (TEST-E2E-01).
//
// One clock, which the test moves, drives the server, the issuer and the CLI, so
// the step-up window, the lifetime of an ID token and the rate limits are decided by
// the test and no step waits. The test plays the browser (TEST-E2E-11): when a
// command prints an authorization URL it requests it at the issuer and then the
// callback the issuer redirects to.

// carolSubject is the sub claim of the second person, whom the first adds, and
// later disables.
const carolSubject = "carol-subject"

// seenRequest is a request that reached the server and the status it was answered
// with.
type seenRequest struct {
	method, path, key, authorization string
	status                           int
}

// requestLog is what reached the server, in order. A request is noted when its
// status is written, before the client can read it, so a test that has the answer
// has the request too.
type requestLog struct {
	mu   sync.Mutex
	seen []seenRequest
}

func (l *requestLog) add(r seenRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, r)
}

func (l *requestLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// since returns the requests after the first n.
func (l *requestLog) since(n int) []seenRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen[n:])
}

// wrap notes each request next serves.
func (l *requestLog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, log: l, req: seenRequest{
			method: r.Method, path: r.URL.EscapedPath(), key: r.Header.Get("Idempotency-Key"), authorization: r.Header.Get("Authorization")}}
		next.ServeHTTP(sw, r)
		sw.note(http.StatusOK)
	})
}

// statusWriter notes the status of the answer, once.
type statusWriter struct {
	http.ResponseWriter
	log  *requestLog
	req  seenRequest
	done bool
}

func (s *statusWriter) note(status int) {
	if s.done {
		return
	}
	s.done = true
	s.req.status = status
	s.log.add(s.req)
}

func (s *statusWriter) WriteHeader(status int) {
	s.note(status)
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.note(http.StatusOK)
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// watchedStderr is the standard error stream of a command that the test reads while
// it runs: it keeps what is written and says when the authorization URL, a line that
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

// outcome is what a command of a person did: its streams and exit code, and whether
// it printed an authorization URL, which the test then opened.
type outcome struct {
	result
	browsed bool
}

// person is a human on a machine of their own: a configuration directory that holds
// the stored login, and the settings a person's environment has, COHIVELA_SERVER_URL,
// the issuer and the client, with no token. The settings name a closed port as the
// database.
type person struct {
	t        *testing.T
	w        *httpWorld
	name     string
	subject  string // the sub the person has at the provider
	dir      string
	cfg      config.Config
	loggedIn bool
	printed  []printed
	secrets  []string // every token and code of the person that no stream or log may hold
}

func newPerson(t *testing.T, w *httpWorld, name, subject, noDB string) *person {
	t.Helper()
	return &person{t: t, w: w, name: name, subject: subject, dir: t.TempDir(),
		cfg: config.Config{ServerURL: w.base, OIDCIssuer: w.iss.URL(), OIDCClientID: w.iss.ClientID, Workspace: w.slug, DatabaseURL: noDB}}
}

func (p *person) deps() cli.Deps {
	return cli.Deps{
		Clock: p.w.clk, IssuerTransport: p.w.iss.Transport(), Terminal: func() bool { return true },
		ConfigDir: func() (string, error) { return p.dir, nil },
	}
}

func (p *person) mask() *strings.Replacer {
	var pairs []string
	for _, s := range p.secrets {
		pairs = append(pairs, s, "<secret of "+p.name+">")
	}
	return strings.NewReplacer(pairs...)
}

func (p *person) errorf(format string, a ...any) {
	p.t.Helper()
	p.t.Errorf("%s", p.mask().Replace(fmt.Sprintf(format, a...)))
}

func (p *person) fatalf(format string, a ...any) {
	p.t.Helper()
	p.t.Fatalf("%s", p.mask().Replace(fmt.Sprintf(format, a...)))
}

func (p *person) addSecrets(values ...string) {
	for _, v := range values {
		if v != "" && !slices.Contains(p.secrets, v) {
			p.secrets = append(p.secrets, v)
		}
	}
}

// signature is the last part of an ID token, which no stream may show in part either.
func signature(idToken string) string { return idToken[strings.LastIndex(idToken, ".")+1:] }

// stored reads the stored login the way the CLI does.
func (p *person) stored() login.Login {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store, err := login.Open(p.dir)
	if err != nil {
		p.fatalf("login.Open: %v", err)
	}
	l, err := store.Load(ctx, login.Key{ServerURL: p.w.base, Issuer: p.w.iss.URL(), ClientID: p.w.iss.ClientID})
	if err != nil {
		p.fatalf("the stored login of %s: %v", p.name, err)
	}
	return l
}

// run runs one command line as the person, one second after the last so that the
// rate limits of the server refill on its clock. The person is the one at the
// provider. When the command prints an authorization URL, the test is the browser.
func (p *person) run(args ...string) outcome {
	p.t.Helper()
	p.w.clk.advance(time.Second)
	p.w.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = p.subject })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stdout bytes.Buffer
	stderr := newWatchedStderr(p.w.iss.URL())
	done := make(chan int, 1)
	// The command ends when the callback has been requested, or with ctx.
	go func() { done <- cli.RunWith(ctx, p.cfg, args, &stdout, stderr, p.deps()) }()
	var out outcome
	select {
	case authURL := <-stderr.url:
		p.browse(ctx, authURL)
		out.browsed = true
		select {
		case out.code = <-done:
		case <-ctx.Done():
			p.fatalf("%v: the command did not end after the login", args)
		}
	case out.code = <-done:
	case <-ctx.Done():
		p.fatalf("%v: the command printed no authorization URL and did not end", args)
	}
	out.stdout, out.stderr = stdout.String(), stderr.String()
	p.printed = append(p.printed, printed{command: strings.Join(args, " "), stdout: out.stdout, stderr: out.stderr})
	p.remember()
	return out
}

// browse plays the person at the provider: it requests the authorization URL, then
// the callback of the redirect.
func (p *person) browse(ctx context.Context, authURL string) {
	p.t.Helper()
	loc, err := p.w.iss.Authorize(ctx, authURL)
	if err != nil {
		p.fatalf("the provider: %v", err)
	}
	if u, err := url.Parse(loc); err == nil {
		p.addSecrets(u.Query().Get("code"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		p.fatalf("the callback request: %v", err)
	}
	tr := &http.Transport{} // loopback: no proxy
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		p.fatalf("the callback of the login: %v", err)
	}
	_ = resp.Body.Close()
}

// remember keeps the tokens of the stored login as secrets: each one that the
// person ever held is checked against every stream and the server's log at the end.
func (p *person) remember() {
	if !p.loggedIn {
		return
	}
	l := p.stored()
	p.addSecrets(l.IDToken, signature(l.IDToken), l.RefreshToken)
}

func (p *person) decode(args []string, stdout string) map[string]any {
	p.t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(&m); err != nil || dec.More() {
		p.fatalf("%v: stdout %q is not one JSON document: %v", args, stdout, err)
	}
	return m
}

// doc runs a command with --json that must succeed with no login and with nothing on
// stderr (it is given its key), and returns stdout and the one document in it,
// whose schema it checks (TEST-E2E-02, TEST-E2E-04).
func (p *person) doc(schema string, args ...string) (string, map[string]any) {
	p.t.Helper()
	out := p.run(slices.Concat(args, []string{"--json"})...)
	if out.code != cli.ExitOK || out.stderr != "" || out.browsed {
		p.fatalf("%v: exit %d, stderr %q, a login %t; want 0, nothing on stderr and no login", args, out.code, out.stderr, out.browsed)
	}
	m := p.decode(args, out.stdout)
	if m["schema"] != schema {
		p.fatalf("%v: schema = %v, want %s", args, m["schema"], schema)
	}
	return out.stdout, m
}

// text runs a command in text mode that must succeed with no login and nothing on
// stderr, and returns its stdout.
func (p *person) text(args ...string) string {
	p.t.Helper()
	out := p.run(args...)
	if out.code != cli.ExitOK || out.stderr != "" || out.stdout == "" || out.browsed {
		p.fatalf("%v: exit %d, stdout %q, stderr %q, a login %t; want 0, a result, nothing on stderr and no login", args, out.code, out.stdout, out.stderr, out.browsed)
	}
	return out.stdout
}

// fails runs a command that must be refused, with no login, in text and with
// --json, and checks both (TEST-E2E-02, TEST-E2E-03, TEST-E2E-04): the exit code, the
// one line "cohivela: <code>: <message>" on stderr and nothing on stdout in text
// mode, and with --json the same line, the same exit code and the error document,
// whose code and details it asserts. It returns the document.
func (p *person) fails(exit int, code string, details map[string]string, args ...string) errorDoc {
	p.t.Helper()
	asText := p.run(args...)
	asJSON := p.run(slices.Concat(args, []string{"--json"})...)
	var doc errorDoc
	if err := json.Unmarshal([]byte(asJSON.stdout), &doc); err != nil {
		p.fatalf("%v --json: stdout %q is not an error document: %v (exit %d, stderr %q)", args, asJSON.stdout, err, asJSON.code, asJSON.stderr)
	}
	line := "cohivela: " + code + ": " + doc.Error.Message + "\n"
	if asJSON.code != exit || asJSON.stderr != line || doc.Schema != "cohivela.error.v1" || doc.Error.Code != code {
		p.errorf("%v --json: exit %d, stderr %q, document %+v; want exit %d, stderr %q and the error %s", args, asJSON.code, asJSON.stderr, doc, exit, line, code)
	}
	if asText.code != exit || asText.stdout != "" || asText.stderr != line {
		p.errorf("%v: exit %d, stdout %q, stderr %q; want exit %d, nothing on stdout and stderr %q", args, asText.code, asText.stdout, asText.stderr, exit, line)
	}
	if asText.browsed || asJSON.browsed {
		p.errorf("%v: the command started a login, want none", args)
	}
	for k, v := range details {
		if doc.Error.Details[k] != v {
			p.errorf("%v: details[%s] = %q in %+v, want %q", args, k, doc.Error.Details[k], doc.Error, v)
		}
	}
	return doc
}

// login runs `cohivela login --json`: the person opens the printed URL at the
// provider, and the command prints and stores the login. It returns the document.
func (p *person) login() map[string]any {
	p.t.Helper()
	out := p.run("login", "--json")
	if out.code != cli.ExitOK || !out.browsed || !p.onlyTheInvitation(out.stderr, "") {
		p.fatalf("login: exit %d, stdout %q, stderr %q, a login %t; want 0 after the person opened the URL, which is all that is on stderr", out.code, out.stdout, out.stderr, out.browsed)
	}
	doc := p.decode([]string{"login"}, out.stdout)
	p.loggedIn = true
	p.remember()
	expires, _ := doc["expires_at"].(string)
	at, err := time.Parse(time.RFC3339, expires)
	if doc["schema"] != "cohivela.login.v1" || doc["server_url"] != p.w.base || doc["issuer"] != p.w.iss.URL() || doc["subject"] != p.subject ||
		doc["refreshable"] != true || err != nil || !at.Equal(p.w.clk.Now().Add(time.Hour)) {
		p.fatalf("login: document = %v, want the server, the issuer and the subject %s, refreshable, valid for an hour from %s", doc, p.subject, p.w.clk.Now().Format(time.RFC3339))
	}
	return doc
}

// onlyTheInvitation reports whether stderr is notice, then the line that invites the
// person to open the URL (the words are the contract of 09 §9.6, written out here)
// and the authorization URL, a line of its own that starts with the issuer's address.
// notice is "" for a login and the lines before the invitation for a step-up.
func (p *person) onlyTheInvitation(stderr, notice string) bool {
	invitation := "Open this URL in a browser to log in:\n"
	if notice != "" {
		invitation = "Open this URL in a browser to log in again:\n"
	}
	rest, ok := strings.CutPrefix(stderr, notice+invitation)
	return ok && strings.HasPrefix(rest, p.w.iss.URL()+"/") && strings.Count(rest, "\n") == 1 && strings.HasSuffix(rest, "\n")
}

// stepUp runs command (and --json, and key when it is not empty) that the server
// refuses as too old a login, which makes the CLI name the command on stderr, send
// the person to the provider to log in again (the test is the browser), and send the
// same request once more. It checks stderr, which holds the key the command made, the
// notice and the URL, and nothing else, and returns the document.
func (p *person) stepUp(schema string, command []string, key string) (string, map[string]any) {
	p.t.Helper()
	args := slices.Concat(command, []string{"--json"})
	if key != "" {
		args = append(args, "--idempotency-key", key)
	}
	out := p.run(args...)
	if out.code != cli.ExitOK || !out.browsed {
		p.fatalf("%v: exit %d, stdout %q, stderr %q, a login %t; want 0 after a step-up", command, out.code, out.stdout, out.stderr, out.browsed)
	}
	doc := p.decode(command, out.stdout)
	used, _ := doc["idempotency_key"].(string)
	if doc["schema"] != schema || used == "" || (key != "" && used != key) {
		p.fatalf("%v: document = %v, want schema %s and the key of the command", command, doc, schema)
	}
	want := "recent login required for: " + strings.Join(command, " ") + "\n"
	if key == "" { // the CLI made the key, and reports it when the request is first sent
		want = "idempotency key: " + used + "\n" + want
	}
	if !p.onlyTheInvitation(out.stderr, want) {
		p.errorf("%v: stderr = %q, want %q and then the invitation to log in again and the authorization URL alone", command, out.stderr, want)
	}
	return out.stdout, doc
}

// enroll has the person add a principal and issue it a token through the CLI, as the
// first step of §5.1 does for each agent, and returns the secret that was shown once.
func (p *person) enroll(handle, kind string) enrolled {
	p.t.Helper()
	_, pr := p.doc("cohivela.principal.v1", "principal", "add", handle, "--kind", kind, "--idempotency-key", "add-"+handle)
	_, tok := p.doc("cohivela.token.v1", "token", "issue", handle, "--label", "token of "+handle, "--expires-in", "30d", "--idempotency-key", "issue-"+handle)
	secret, _ := tok["secret"].(string)
	if !strings.HasPrefix(secret, "chv_") || tok["secret_shown"] != true || tok["holder_kind"] != kind || tok["principal_id"] != pr["id"] {
		p.fatalf("issue a token to %s: document = %v, want an %s token with its secret shown once", handle, redact(tok), kind)
	}
	return enrolled{handle: handle, kind: kind, principalID: pr["id"].(string), tokenID: tok["id"].(string), token: secret}
}

// idTokenTime is a time claim of an ID token, read from the payload of a token the
// test's own issuer signed.
func idTokenTime(t testing.TB, idToken, claim string) time.Time {
	t.Helper()
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		t.Fatalf("an ID token has three parts, this one has %d", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("the payload of an ID token: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("the claims of an ID token: %v", err)
	}
	secs, ok := claims[claim].(float64)
	if !ok {
		t.Fatalf("the claim %s of an ID token is %v, want a number", claim, claims[claim])
	}
	return time.Unix(int64(secs), 0).UTC()
}

// grants counts the token requests of the grant g that the issuer answered.
func grants(iss *httpapitest.Issuer, g httpapitest.Grant) int {
	n := 0
	for _, r := range iss.TokenRequests() {
		if r.Grant == g && r.Outcome == "ok" {
			n++
		}
	}
	return n
}

// idempotencyRows counts the rows of the idempotency keys of workspace ws for key,
// with an assertion-only SELECT (TEST-DB-08).
func idempotencyRows(t testing.TB, w *httpWorld, ws, key string) int {
	t.Helper()
	var n int
	err := postgrestest.In(w.pool, ws).QueryRow(postgrestest.Context(t),
		`SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1 AND key = $2`, ws, key).Scan(&n)
	if err != nil {
		t.Fatalf("count the idempotency keys: %v", err)
	}
	return n
}

// requireSent requires that got is the requests of one command that was sent as many
// times as statuses say, in that order, each a method request to a path that ends
// with suffix and carries key.
func requireSent(t testing.TB, name string, got []seenRequest, method, suffix, key string, statuses ...int) {
	t.Helper()
	if len(got) != len(statuses) {
		t.Fatalf("%s: the server received %d requests, want %d", name, len(got), len(statuses))
	}
	for i, r := range got {
		if r.method != method || !strings.HasSuffix(r.path, suffix) || r.key != key || r.status != statuses[i] {
			t.Errorf("%s: request %d = %s %s (key %q) answered %d, want %s …%s (key %q) answered %d",
				name, i, r.method, r.path, r.key, r.status, method, suffix, key, statuses[i])
		}
	}
}

// requireNoSecretLeaked requires that no token or code of a person, and no token of
// an agent or a service, is in a stream of any command or in the server's log, in
// whole or in part. The one place an agent's token is shown is the stdout of the
// command that issued it.
func requireNoSecretLeaked(t *testing.T, w *httpWorld, rc *remoteCLI, holders []enrolled, people ...*person) {
	t.Helper()
	type stream struct {
		command, stdout, stderr string
		issuing                 bool
	}
	var streams []stream
	for _, p := range people {
		for _, pr := range p.printed {
			streams = append(streams, stream{pr.command, pr.stdout, pr.stderr, strings.HasPrefix(pr.command, "token issue ")})
		}
	}
	rc.mu.Lock()
	for _, pr := range rc.printed {
		streams = append(streams, stream{pr.command, pr.stdout, pr.stderr, false})
	}
	rc.mu.Unlock()
	logs := w.logs.String()
	check := func(what, secret string, shownOnce bool) {
		t.Helper()
		if secret == "" {
			t.Fatalf("%s is empty, which matches everything: the test is wrong", what)
		}
		if strings.Contains(logs, secret) {
			t.Errorf("the server's log holds %s", what)
		}
		for _, s := range streams {
			if strings.Contains(s.stderr, secret) || (strings.Contains(s.stdout, secret) && !(shownOnce && s.issuing)) {
				t.Errorf("the output of %q holds %s", s.command, what)
			}
		}
	}
	for _, p := range people {
		if len(p.secrets) < 4 { // the ID token, its signature, the refresh token and the code, at least
			t.Errorf("%s: %d secrets kept, want at least 4: the check would prove nothing", p.name, len(p.secrets))
		}
		for i, s := range p.secrets {
			check(fmt.Sprintf("a token or a code of %s's logins (number %d)", p.name, i), s, false)
		}
	}
	for _, h := range holders {
		check("the token of "+h.handle, h.token, true)
		check("the secret of the token of "+h.handle, h.token[strings.LastIndex(h.token, "_")+1:], true)
	}
}

func TestIntegrationScenarioM1InRemoteModeWithPeopleLoggedIn(t *testing.T) {
	t.Parallel()
	reqs := &requestLog{}
	w := newWorld(t, func(t *testing.T, h http.Handler, logger *slog.Logger) (string, *http.Client) {
		return onLoopback(t, reqs.wrap(h), logger)
	})
	const (
		subject    = "contract:reserve-ip"
		dependency = "contract:reserve-ip-api"
		reason     = "callers time out under load"
	)
	denied := map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"}
	noDB := "postgres://nobody@" + postgrestest.ClosedAddr(t) + "/none"

	// Bootstrap: the workspace through the database as the operator makes it, with
	// alice, whose identity at the provider is her first human's.
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	alice := newPerson(t, w, "alice", aliceSubject, noDB)
	carol := newPerson(t, w, "carol", carolSubject, noDB)

	// Alice has no login: nothing is sent. `cohivela login` goes to the provider, with
	// the test as her browser, and never to the server.
	n := reqs.count()
	alice.fails(cli.ExitUnauthenticated, "unauthenticated", map[string]string{"rule": "not_logged_in"}, "whoami")
	alice.login()
	if got := reqs.count(); got != n {
		t.Errorf("the server received %d requests before alice was logged in and while she logged in, want none", got-n)
	}
	_, me := alice.doc("cohivela.me.v1", "whoami")
	if field(t, me, "workspace_id") != wsID || field(t, me, "workspace") != w.slug || field(t, me, "principal", "handle") != "alice" || field(t, me, "principal", "kind") != "human" {
		t.Fatalf("whoami = %v, want alice, a human of the new workspace", me)
	}
	aliceID := field(t, me, "principal", "id").(string)
	if got, want := alice.text("whoami"), "alice (human) in workspace "+w.slug+"\n"; got != want {
		t.Errorf("whoami = %q, want %q", got, want)
	}

	// Alice adds the agents, a service and carol, a second person who logs in later,
	// and issues the tokens, each secret shown once.
	agentA := alice.enroll("agent-a", "agent")
	agentB := alice.enroll("agent-b", "agent")
	importer := alice.enroll("importer", "service")
	holders := []enrolled{agentA, agentB, importer}
	alice.doc("cohivela.principal.v1", "principal", "add", "carol", "--kind", "human", "--idempotency-key", "add-carol")
	alice.doc("cohivela.identity.v1", "identity", "link", "carol", "--issuer", w.iss.URL(), "--subject", carolSubject, "--idempotency-key", "link-carol")
	rc := newRemoteCLI(t, w, holders...)

	// Agent A creates T1, names its subject and starts it.
	_, t1Doc := rc.doc(agentA.token, "cohivela.task.v1", "task", "create", "--title", "Reserve IPs", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1")
	if t1Doc["owner_id"] != aliceID || t1Doc["state"] != "backlog" || t1Doc["created_by"] != agentA.principalID {
		t.Fatalf("task create = %v, want alice's task in backlog, created by agent A", t1Doc)
	}
	t1 := t1Doc["id"].(string)
	rc.doc(agentA.token, "cohivela.done.v1", "task", "subject", "add", t1, subject, "--idempotency-key", "sub-1")
	for i, to := range []string{"ready", "in_progress"} {
		if moved := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "move", t1, to, "--expected-revision", strconv.Itoa(i+1))); moved["state"] != to || moved["revision"] != float64(i+2) {
			t.Errorf("task move to %s = %v, want that state at revision %d", to, moved, i+2)
		}
	}

	// 1. Agent A proposes v2-async over v1-sync. The same key again returns the same
	// document and no second revision.
	rawP1, p1 := rc.doc(agentA.token, "cohivela.decision.proposed.v1", proposalArgs(subject, "propose-1")...)
	hash1 := field(t, p1, "content_hash").(string)
	if p1["revision_no"] != float64(1) || p1["idempotency_key"] != "propose-1" || p1["reproposal"] != nil {
		t.Fatalf("proposal = %v, want revision 1 with its key and no flag", p1)
	}
	if again, _ := rc.doc(agentA.token, "cohivela.decision.proposed.v1", proposalArgs(subject, "propose-1")...); again != rawP1 {
		t.Errorf("the same key again returned %s, want the first document %s", again, rawP1)
	}

	// 2. Only a human accepts, bound to the hash that decision show prints. An agent is
	// refused and nothing is decided; alice reads the record, and her login, which is
	// older than the window of the step-up now, still reads.
	for _, args := range [][]string{
		{"decision", "accept", subject, "--revision", "1", "--hash", hash1, "--idempotency-key", "accept-agent"},
		{"decision", "reject", subject, "--revision", "1", "--hash", hash1, "--reason", "no", "--idempotency-key", "reject-agent"},
	} {
		if refused := rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, args...); refused.Error.Message != stepUpRefusal("agent") {
			t.Errorf("%s by an agent: message = %q, want the adapter's step-up refusal %q", args[1], refused.Error.Message, stepUpRefusal("agent"))
		}
	}
	w.clk.advance(11 * time.Minute)
	if _, view := alice.doc("cohivela.decision.v1", "decision", "show", subject); view["accepted_revision_no"] != nil || w.count(t, wsID, "human_decisions") != 0 ||
		view["revisions"].([]any)[0].(map[string]any)["status"] != "proposed" {
		t.Fatalf("before the accept: record %v, %d human decisions, want revision 1 proposed and none decided", view, w.count(t, wsID, "human_decisions"))
	}

	// Alice accepts with a login the server calls too old: the server refuses, the CLI
	// names the command and sends her to the provider, where she logs in again (the
	// test is her browser), and the same request, with the key the command made, is
	// sent once more. One effect.
	oldLogin := alice.stored()
	n, authorizes, codes := reqs.count(), len(w.iss.AuthorizeRequests()), grants(w.iss, httpapitest.GrantCode)
	rawAccept, decided := alice.stepUp("cohivela.decision.decided.v1", []string{"decision", "accept", subject, "--revision", "1", "--hash", hash1}, "")
	acceptKey := decided["idempotency_key"].(string)
	if field(t, decided, "decision", "outcome") != "accept" || field(t, decided, "decision", "revision_no") != float64(1) ||
		field(t, decided, "decision", "decided_by") != aliceID || field(t, decided, "decision", "content_hash") != hash1 {
		t.Errorf("accept = %v, want alice's accept of revision 1 bound to its hash", decided)
	}
	newLogin := alice.stored()
	got := reqs.since(n)
	requireSent(t, "alice's accept", got, http.MethodPost, decidePath(subject, 1), acceptKey, http.StatusUnauthorized, http.StatusOK)
	if len(got) == 2 && (got[0].authorization != "Bearer "+oldLogin.IDToken || got[1].authorization != "Bearer "+newLogin.IDToken || newLogin.IDToken == oldLogin.IDToken) {
		t.Errorf("the refused request must carry the old login and the one sent again the new one")
	}
	if rows := idempotencyRows(t, w, wsID, acceptKey); rows != 1 {
		t.Errorf("idempotency rows for the key of the accept = %d, want 1", rows)
	}
	if got := w.count(t, wsID, "human_decisions"); got != 1 {
		t.Errorf("human decisions = %d, want 1: one effect", got)
	}
	reauth := w.iss.AuthorizeRequests()
	if len(reauth) != authorizes+1 || reauth[authorizes].Query.Get("prompt") != "login" || reauth[authorizes].Query.Get("max_age") != "0" || grants(w.iss, httpapitest.GrantCode) != codes+1 {
		t.Errorf("the provider saw %d authorization requests (the last %v) and %d code grants since, want one request with prompt=login and max_age=0, and one grant",
			len(reauth)-authorizes, reauth[len(reauth)-1].Query, grants(w.iss, httpapitest.GrantCode)-codes)
	}
	// With a fresh login the key is safe to repeat: the same document, and no new row.
	if replay, _ := alice.doc("cohivela.decision.decided.v1", "decision", "accept", subject, "--revision", "1", "--hash", hash1, "--idempotency-key", acceptKey); replay != rawAccept {
		t.Errorf("the key of the accept again returned %s, want the first document %s", replay, rawAccept)
	}
	if rows := idempotencyRows(t, w, wsID, acceptKey); rows != 1 || w.count(t, wsID, "human_decisions") != 1 {
		t.Errorf("after the replay: %d idempotency rows and %d human decisions, want 1 and 1", rows, w.count(t, wsID, "human_decisions"))
	}
	if show := rc.text(agentA.token, "decision", "show", subject); !strings.Contains(show, hash1) || !strings.Contains(show, "[accepted]") {
		t.Errorf("decision show by an agent after the accept = %q, want revision 1 accepted with its hash", show)
	}

	// 3. Alice declares the contract; a service records version 1 from a file through
	// the CLI, which sends the file's SHA-256 and nothing else of it; alice validates.
	// An agent can do none of the three.
	contract := filepath.Join(t.TempDir(), "reserve-ip.yaml")
	if err := os.WriteFile(contract, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := func(label, key string) []string {
		return []string{"dependency", "record", dependency, "--label", label, "--content-file", contract, "--idempotency-key", key}
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, "dependency", "declare", subject, dependency, "--idempotency-key", "declare-agent")
	if _, dec := alice.doc("cohivela.dependency.declared.v1", "dependency", "declare", subject, dependency, "--idempotency-key", "declare-1"); dec["dependency_key"] != dependency || dec["declared_by"] != aliceID {
		t.Errorf("declare = %v, want %s declared by alice", dec, dependency)
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, record("v1", "ver-agent")...)
	// The golden vector of sha256sum for "version: 1\n" (TEST-UNIT-04).
	if _, v1 := rc.doc(importer.token, "cohivela.dependency.version.v1", record("v1", "ver-1")...); v1["seq"] != float64(1) ||
		v1["content_hash"] != "09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847" || v1["recorded_by"] != importer.principalID {
		t.Errorf("version 1 = %v, want seq 1 of the golden hash, recorded by the service", v1)
	}
	validateArgs := func(key string) []string {
		return []string{"validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "supported",
			"--checked", dependency + "=1", "--rationale", "Checked against v1", "--idempotency-key", key}
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, validateArgs("val-agent")...)
	if _, val := alice.doc("cohivela.validation.v1", validateArgs("val-1")...); val["result"] != "supported" || val["validated_by"] != aliceID {
		t.Errorf("validation = %v, want supported by alice", val)
	}

	// 4. Version 2 is recorded by the service; the scan routes one item to the owner,
	// and a second scan opens no duplicate. Alice lists it.
	if err := os.WriteFile(contract, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, v2 := rc.doc(importer.token, "cohivela.dependency.version.v1", record("v2", "ver-2")...); v2["seq"] != float64(2) {
		t.Errorf("version 2 = %v, want seq 2", v2)
	}
	if _, scan := rc.doc(importer.token, "cohivela.revalidation.scan.v1", "revalidation", "scan"); scan["created"] != float64(1) {
		t.Errorf("scan = %v, want one item opened", scan)
	}
	if _, again := rc.doc(importer.token, "cohivela.revalidation.scan.v1", "revalidation", "scan"); again["created"] != float64(0) {
		t.Errorf("second scan = %v, want no duplicate", again)
	}
	_, listed := alice.doc("cohivela.revalidation.items.v1", "revalidation", "list", "--state", "open")
	items := listed["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("open items = %v, want 1", items)
	}
	if item := items[0].(map[string]any); item["owner_id"] != aliceID || item["dependency_key"] != dependency || item["validated_seq"] != float64(1) || item["latest_seq"] != float64(2) {
		t.Errorf("open item = %v, want the item of alice for %s, validated at 1 with 2 the latest", item, dependency)
	}

	// 5. Agent B creates T2 on the same subject and reads the brief: the decision, the
	// rejected v1-sync with its reason, and needs_revalidation.
	_, t2Doc := rc.doc(agentB.token, "cohivela.task.v1", "task", "create", "--title", "Release IPs", "--objective", "Implement release", "--owner", "alice", "--idempotency-key", "task-2")
	t2 := t2Doc["id"].(string)
	rc.doc(agentB.token, "cohivela.done.v1", "task", "subject", "add", t2, subject, "--idempotency-key", "sub-2")
	rc.doc(agentB.token, "cohivela.done.v1", "task", "subject", "add", t2, "storage:leases", "--idempotency-key", "sub-3")
	_, b := rc.doc(agentB.token, "cohivela.brief.v1", "brief", t2)
	subjects := b["subjects"].([]any)
	if len(subjects) != 1 {
		t.Fatalf("brief subjects = %v, want the reservation decision", subjects)
	}
	sec := subjects[0].(map[string]any)
	if field(t, sec, "accepted", "chosen", "key") != "v2-async" || field(t, sec, "validity", "state") != "needs_revalidation" ||
		len(sec["open_items"].([]any)) != 1 || field(t, sec, "latest_revision") != float64(1) {
		t.Errorf("brief section = %v, want v2-async accepted, needs_revalidation, one open item", sec)
	}
	rejected := sec["rejected_options"].([]any)[0].(map[string]any)
	if rejected["option_key"] != "v1-sync" || rejected["reason"] != reason || field(t, rejected, "reason_by", "kind") != "agent" {
		t.Errorf("rejected option = %v, want v1-sync with its reason, written by an agent", rejected)
	}
	if om := b["omissions"].([]any); len(om) != 1 || field(t, om[0].(map[string]any), "reason") != "no_decision_record" {
		t.Errorf("omissions = %v, want storage:leases without a record", om)
	}
	if text := rc.text(agentB.token, "brief", t2); !strings.Contains(text, "rejected: v1-sync") || !strings.Contains(text, "needs_revalidation") {
		t.Errorf("brief text = %q", text)
	}

	// 6. Agent B proposes v1-sync without acknowledging the earlier rejection: the
	// revision is stored and flagged, and alice sees the flag and the reason.
	_, p2 := rc.doc(agentB.token, "cohivela.decision.proposed.v1", "decision", "propose", subject, "--title", "Back to sync", "--context", "Simpler",
		"--choose", "v1-sync:Synchronous reservation", "--rationale", "Simpler to operate", "--expected-latest-revision", "1", "--idempotency-key", "propose-2")
	if p2["revision_no"] != float64(2) || field(t, p2, "reproposal", "acknowledged") != false || field(t, p2, "reproposal", "matched_revision_no") != float64(1) ||
		field(t, p2, "reproposal", "option_key") != "v1-sync" {
		t.Errorf("revision 2 = %v, want flagged not acknowledged against revision 1", p2)
	}
	if show := alice.text("decision", "show", subject, "--revision", "2"); !strings.Contains(show, "FLAG (not acknowledged): v1-sync") ||
		!strings.Contains(show, "earlier reason:") || !strings.Contains(show, "| "+reason) {
		t.Errorf("decision show of revision 2 by alice = %q, want the flag and the earlier reason", show)
	}

	// 7. Agent B proposes again as a reconsideration, stating what changed. A proposal
	// on a stale revision is refused first. It waits for a person; revision 1 stays
	// accepted.
	reconsider := func(expected int, key string) []string {
		return []string{"decision", "propose", subject, "--title", "Sync with timeouts", "--context", "Callers retry",
			"--choose", "v1-sync:Synchronous reservation", "--rationale", "Timeouts are bounded now", "--expected-latest-revision", strconv.Itoa(expected),
			"--reconsider", "--what-changed", "callers now use a 30 s timeout and retry with backoff", "--idempotency-key", key}
	}
	rc.fails(agentB.token, cli.ExitConflict, "revision_conflict", map[string]string{"expected_latest_revision": "1", "latest_revision": "2"}, reconsider(1, "propose-3")...)
	_, p3 := rc.doc(agentB.token, "cohivela.decision.proposed.v1", reconsider(2, "propose-3")...)
	if p3["revision_no"] != float64(3) || field(t, p3, "reproposal", "acknowledged") != true || field(t, p3, "reproposal", "matched_revision_no") != float64(1) {
		t.Errorf("revision 3 = %v, want an acknowledged reconsideration linked to the rejection in revision 1", p3)
	}
	_, view := alice.doc("cohivela.decision.v1", "decision", "show", subject)
	var statuses []string
	for _, rev := range view["revisions"].([]any) {
		statuses = append(statuses, rev.(map[string]any)["status"].(string))
	}
	if !slices.Equal(statuses, []string{"accepted", "bypassed", "proposed"}) || view["accepted_revision_no"] != float64(1) {
		t.Errorf("statuses = %v (accepted %v), want revision 1 still accepted and 3 waiting for a person", statuses, view["accepted_revision_no"])
	}
	_, final := rc.doc(agentB.token, "cohivela.brief.v1", "brief", t2)
	pending := field(t, final["subjects"].([]any)[0].(map[string]any), "pending").(map[string]any)
	if pending["revision_no"] != float64(3) || field(t, pending, "reproposal", "acknowledged") != true ||
		pending["what_changed"] != "callers now use a 30 s timeout and retry with backoff" || field(t, pending, "earlier_rejection", "reason") != reason {
		t.Errorf("pending revision in the final brief = %v, want the reconsideration linked to the earlier rejection and its reason", pending)
	}
	if got, want := w.count(t, wsID, "decision_revisions"), 3; got != want {
		t.Errorf("decision revisions = %d, want %d", got, want)
	}

	// Agent A finishes T1: review is its own, done is a person's. Alice moves it and
	// the agent sees it done.
	if moved := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "move", t1, "in_review", "--expected-revision", "3")); moved["state"] != "in_review" || moved["revision"] != float64(4) {
		t.Errorf("task move to in_review = %v, want that state at revision 4", moved)
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, "task", "move", t1, "done", "--expected-revision", "4")
	if _, moved := alice.doc("cohivela.task.v1", "task", "move", t1, "done", "--expected-revision", "4"); moved["state"] != "done" || moved["revision"] != float64(5) {
		t.Errorf("alice's task move to done = %v, want that state at revision 5", moved)
	}
	if shown := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "show", t1)); shown["state"] != "done" || shown["revision"] != float64(5) {
		t.Errorf("task show = %v, want T1 done at revision 5", shown)
	}

	// An hour later alice's ID token is about to expire: the CLI renews it with her
	// refresh token, once, before it sends the command, and the provider rotates the
	// refresh token. The login at the provider is no newer, so the renewed ID token
	// carries the old auth_time.
	w.clk.advance(idTokenTime(t, alice.stored().IDToken, "exp").Sub(w.clk.Now()) - 30*time.Second)
	before := alice.stored()
	n, refreshes, codes := reqs.count(), grants(w.iss, httpapitest.GrantRefresh), grants(w.iss, httpapitest.GrantCode)
	alice.doc("cohivela.decision.v1", "decision", "show", subject)
	renewed := alice.stored()
	if got := grants(w.iss, httpapitest.GrantRefresh) - refreshes; got != 1 {
		t.Errorf("refresh grants for the renewal = %d, want 1", got)
	}
	if got := grants(w.iss, httpapitest.GrantCode) - codes; got != 0 {
		t.Errorf("code grants for the renewal = %d, want none: a renewal starts no login", got)
	}
	if renewed.IDToken == before.IDToken || renewed.RefreshToken == before.RefreshToken ||
		w.iss.RefreshTokenState(before.RefreshToken) != httpapitest.TokenSpent || w.iss.RefreshTokenState(renewed.RefreshToken) != httpapitest.TokenCurrent {
		t.Errorf("the renewal must replace the ID token and rotate the refresh token: the old one spent, the new one current")
	}
	if got := reqs.since(n); len(got) != 1 || got[0].status != http.StatusOK || got[0].authorization != "Bearer "+renewed.IDToken {
		t.Errorf("the server received %d requests for the command after the renewal, want one, answered 200, with the renewed ID token", len(got))
	}
	if exp, authTime := idTokenTime(t, renewed.IDToken, "exp"), idTokenTime(t, renewed.IDToken, "auth_time"); !exp.Equal(w.clk.Now().Add(time.Hour)) ||
		!authTime.Equal(idTokenTime(t, before.IDToken, "auth_time")) || w.clk.Now().Sub(authTime) <= 10*time.Minute {
		t.Errorf("the renewed ID token expires %s and has auth_time %s, want an hour from now and the time of the step-up of an hour ago", exp, authTime)
	}

	// Carol logs in and is a person like alice. Alice disables her: alice's login,
	// renewed and still an hour old at the provider, is too old for it, so the step-up
	// logs her in again and the same request goes out once more with the same key.
	carol.login()
	if got, want := carol.text("whoami"), "carol (human) in workspace "+w.slug+"\n"; got != want {
		t.Errorf("whoami of carol = %q, want %q", got, want)
	}
	n = reqs.count()
	alice.stepUp("cohivela.principal.v1", []string{"principal", "disable", "carol", "--reason", "offboarded"}, "disable-carol")
	requireSent(t, "alice's disable of carol", reqs.since(n), http.MethodPost, "/principals/carol/disable", "disable-carol", http.StatusUnauthorized, http.StatusOK)
	if rows := idempotencyRows(t, w, wsID, "disable-carol"); rows != 1 {
		t.Errorf("idempotency rows for the key of the disable = %d, want 1", rows)
	}

	// A disabled person is unauthenticated, with the server's fixed text and no more
	// than the one request each, though the ID token is valid: nothing is retried and
	// no login starts, and a write changes nothing.
	carolToken, tasks := carol.stored().IDToken, w.count(t, wsID, "tasks")
	n = reqs.count()
	gone := carol.fails(cli.ExitUnauthenticated, "unauthenticated", nil, "whoami")
	if gone.Error.Message != "authentication failed" || len(gone.Error.Details) != 0 {
		t.Errorf("whoami of the disabled carol: error %+v, want the fixed text and no details", gone.Error)
	}
	if got := reqs.since(n); len(got) != 2 || got[0].method != http.MethodGet || got[1].method != http.MethodGet ||
		got[0].status != http.StatusUnauthorized || got[1].status != http.StatusUnauthorized ||
		got[0].authorization != "Bearer "+carolToken || got[1].authorization != "Bearer "+carolToken {
		t.Errorf("the server received %d requests for the two runs of whoami by carol, want two GETs with her ID token, both answered 401", len(got))
	}
	carol.fails(cli.ExitUnauthenticated, "unauthenticated", nil, "task", "create", "--title", "Never", "--objective", "Refused", "--owner", "alice", "--idempotency-key", "task-carol")
	if got := w.count(t, wsID, "tasks"); got != tasks {
		t.Errorf("tasks after the refused write of carol = %d, want %d", got, tasks)
	}

	// Credentials are a person's to list: an agent is refused. A token alice revokes
	// stops at once, as the fixed 401 (exit 6), and its refused write changes nothing;
	// the other agents are not affected.
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, "token", "list")
	alice.doc("cohivela.token.revocation.v1", "token", "revoke", agentB.tokenID)
	tasks = w.count(t, wsID, "tasks")
	if revoked := rc.fails(agentB.token, cli.ExitUnauthenticated, "unauthenticated", nil, "whoami"); revoked.Error.Message != "authentication failed" {
		t.Errorf("whoami with the revoked token: message = %q, want the fixed text", revoked.Error.Message)
	}
	rc.fails(agentB.token, cli.ExitUnauthenticated, "unauthenticated", nil, "task", "create", "--title", "Never", "--objective", "Refused", "--owner", "alice", "--idempotency-key", "task-revoked")
	if got := w.count(t, wsID, "tasks"); got != tasks {
		t.Errorf("tasks after the refused write = %d, want %d", got, tasks)
	}
	rc.text(agentA.token, "whoami")

	// No token, code or secret of a person or an agent reached a stream or the log.
	requireNoSecretLeaked(t, w, rc, holders, alice, carol)
}
