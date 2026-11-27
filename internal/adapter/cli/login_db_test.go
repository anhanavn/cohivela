//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

// A person's commands in remote mode (09 §9.6, Stored login, Step-up in the CLI,
// Answers and errors) against the whole handler of adapter/httpapi and the test
// database, with a person who logged in through `cohivela login` at the fake issuer
// (TEST-E2E-10, TEST-E2E-11). The server, the issuer and the CLI share one clock the
// test moves, so the step-up window, the lifetime of an ID token and the rate limits
// are decided by the test and not by a wait.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The subject of the fake issuer's person: the first human of the workspace is linked
// to it.
const personSubject = "test-subject"

// answered is a request the server received, and what it answered.
type answered struct {
	method, path, key, authorization string
	status                           int
}

// statusRecorder keeps the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// personWorld is a workspace whose first human, alice, is the fake issuer's person,
// the server in front of it, and the person's machine.
type personWorld struct {
	*loginWorld
	slug  string
	wsID  uuid.UUID
	pool  *pgxpool.Pool
	local config.Config // the operator's, for the commands that run in local mode
	mu    sync.Mutex
	seen  []answered
}

func newPersonWorld(t *testing.T) *personWorld {
	t.Helper()
	var handler atomic.Pointer[http.Handler]
	pw := &personWorld{}
	pw.loginWorld = newLoginWorld(t, func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		(*handler.Load()).ServeHTTP(rec, r)
		pw.mu.Lock()
		defer pw.mu.Unlock()
		pw.seen = append(pw.seen, answered{r.Method, r.URL.EscapedPath(), r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), rec.status})
	})
	dbCfg := config.Config{DatabaseURL: postgrestest.URL(t), OIDCIssuer: pw.iss.URL(), OIDCClientID: pw.iss.ClientID}
	settings, err := httpapi.ParseSettings(dbCfg)
	if err != nil {
		t.Fatalf("ParseSettings: %v", err)
	}
	svc, err := app.NewServer(postgrestest.Context(t), dbCfg)
	if err != nil {
		t.Fatalf("app.NewServer: %v", err)
	}
	t.Cleanup(svc.Close)
	api := httpapi.New(t.Context(), httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), Clock: pw.clk, IDs: ids.UUIDv7{},
		OIDCIssuer: settings.OIDCIssuer, OIDCClientID: settings.OIDCClientID, OIDCTransport: pw.iss.Transport(), StepUpMaxAge: settings.StepUpMaxAge,
	})
	ctx := postgrestest.Context(t)
	if err := api.DiscoverIssuer(ctx); err != nil {
		t.Fatalf("DiscoverIssuer: %v", err)
	}
	h := api.Handler()
	handler.Store(&h)

	pw.slug = uuid.NewString()
	pw.cfg.Workspace = pw.slug
	pw.local = config.Config{DatabaseURL: dbCfg.DatabaseURL, OIDCIssuer: pw.iss.URL()}
	created := runCLI(t, pw.local, "workspace", "create", pw.slug, "--name", "Person", "--first-human", "alice",
		"--first-human-issuer", pw.iss.URL(), "--first-human-subject", personSubject, "--json")
	var ws wire.WorkspaceCreated
	if created.code != ExitOK {
		t.Fatalf("workspace create: exit %d, stderr %q", created.code, created.stderr)
	}
	if err := decodeLenient(created.stdout, &ws); err != nil {
		t.Fatalf("workspace create document: %v", err)
	}
	pw.wsID = ws.ID
	pw.pool = postgrestest.Pool(t, dbCfg.DatabaseURL)
	pw.login()
	pw.api.reset() // the login contacts no server; the count starts here
	pw.seen = nil
	return pw
}

// cmd runs a command line as the person in remote mode, one second after the last, so
// that the rate limits of the server refill on its clock.
func (pw *personWorld) cmd(args ...string) cliResult {
	pw.t.Helper()
	pw.clk.advance(time.Second)
	cfg := pw.cfg
	cfg.Workspace = ""
	return pw.runBrowsing(cfg, nil, append([]string{"--workspace", pw.slug}, args...)...)
}

// mustCmd is cmd, and fails the test when the command fails.
func (pw *personWorld) mustCmd(args ...string) cliResult {
	pw.t.Helper()
	r := pw.cmd(args...)
	if r.code != ExitOK {
		pw.t.Fatalf("%s: exit %d, stderr %q", strings.Join(args, " "), r.code, r.stderr)
	}
	return r
}

// relogin is the person logging in again at the provider, with a password this time and
// not its session, and then running `cohivela login`: the login is fresh. A plain login
// reuses the provider's session, as a real provider does, so its auth_time stays old.
func (pw *personWorld) relogin() {
	pw.t.Helper()
	pw.iss.SetLoginTime(pw.clk.Now())
	pw.login()
}

// operator runs a command line in local mode as the first human, through the database.
func (pw *personWorld) operator(args ...string) cliResult {
	pw.t.Helper()
	return runCLI(pw.t, pw.local, append([]string{"--workspace", pw.slug, "--as", "alice"}, args...)...)
}

// posts returns what the server answered to the POSTs of path, in order.
func (pw *personWorld) posts(path string) []answered {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	var out []answered
	for _, a := range pw.seen {
		if a.method == http.MethodPost && a.path == path {
			out = append(out, a)
		}
	}
	return out
}

func (pw *personWorld) requestCount() int {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return len(pw.seen)
}

// keyRows is how many idempotency keys the workspace holds for key.
func (pw *personWorld) keyRows(key string) int {
	pw.t.Helper()
	var n int
	err := postgrestest.In(pw.pool, pw.wsID).QueryRow(postgrestest.Context(pw.t),
		`SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1 AND key = $2`, pw.wsID, key).Scan(&n)
	if err != nil {
		pw.t.Fatalf("count the idempotency keys: %v", err)
	}
	return n
}

// propose makes the person propose a revision of subject and returns its content hash.
func (pw *personWorld) propose(subject string, expectedLatest int, option string) string {
	pw.t.Helper()
	args := []string{"decision", "propose", subject, "--title", "Limits " + option, "--context", "Why", "--choose", option + ":Option " + option,
		"--rationale", "Because " + option, "--expected-latest-revision", itoa(expectedLatest), "--json"}
	if expectedLatest == 0 {
		args = append(args, "--owner", "alice") // the owner is for the first revision, and only for it
	}
	r := pw.mustCmd(args...)
	var doc wire.Proposed
	if err := decodeLenient(r.stdout, &doc); err != nil {
		pw.t.Fatalf("propose document: %v", err)
	}
	return doc.ContentHash
}

// show reads the record of subject.
func (pw *personWorld) show(subject string) wire.Decision {
	pw.t.Helper()
	r := pw.mustCmd("decision", "show", subject, "--json")
	var doc wire.Decision
	strictDecode(pw.t, r.stdout, &doc)
	return doc
}

func itoa(n int) string { return strconv.Itoa(n) }

// decodeLenient reads a document the way a client does: fields it does not know are fine.
func decodeLenient(s string, v any) error { return json.Unmarshal([]byte(s), v) }

// decisionPath is the path of the route that decides revision n of subject.
func decisionPath(pw *personWorld, subject string, n int) string {
	return "/v1/workspaces/" + pw.slug + "/decisions/" + strings.ReplaceAll(subject, "/", "%2F") + "/revisions/" + itoa(n) + "/decision"
}

func TestAPersonAcceptsAndRejectsARevisionThroughAStepUpWithOneEffectEach(t *testing.T) {
	t.Parallel()
	pw := newPersonWorld(t)
	pw.terminal.Store(true)
	const subject = "billing/limits"
	for _, tt := range []struct {
		name     string
		revision int
		option   string
		verb     string
		extra    []string
		status   string
		accepted *int // the accepted revision after the command
	}{
		{"accept", 1, "a", "accept", nil, "accepted", ptr(1)},
		{"reject", 2, "b", "reject", []string{"--reason", "not now"}, "rejected", ptr(1)},
	} {
		// Not parallel: the two share one login, one clock and one record.
		hash := pw.propose(subject, tt.revision-1, tt.option)

		// The login is older than the window: the server refuses, the CLI logs the
		// person in again and sends the same request once more, with the same key.
		pw.clk.advance(11 * time.Minute)
		old := pw.stored().IDToken
		args := append([]string{"decision", tt.verb, subject, "--revision", itoa(tt.revision), "--hash", hash}, tt.extra...)
		r := pw.cmd(append(append([]string{}, args...), "--json")...)
		if r.code != ExitOK {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", tt.name, r.code, r.stdout, r.stderr)
		}
		var doc wire.Decided
		strictDecode(t, r.stdout, &doc)
		if doc.Schema != "cohivela.decision.decided.v1" || doc.Decision.Outcome != tt.verb || doc.Decision.RevisionNo != tt.revision || doc.IdempotencyKey == "" {
			t.Errorf("%s: document = %+v", tt.name, doc)
		}
		if strings.Count(r.stderr, "idempotency key: "+doc.IdempotencyKey+"\n") != 1 || !strings.Contains(r.stderr, "recent login required for: decision "+tt.verb) {
			t.Errorf("%s: stderr = %q, want the key once and the command named", tt.name, r.stderr)
		}

		// The server saw the refusal and then the same request, with the same key and
		// the new login.
		got := pw.posts(decisionPath(pw, subject, tt.revision))
		fresh := pw.stored().IDToken
		if len(got) != 2 || got[0].status != http.StatusUnauthorized || got[1].status != http.StatusOK {
			t.Fatalf("%s: answers = %+v, want 401 then 200", tt.name, got)
		}
		if got[0].key != doc.IdempotencyKey || got[1].key != doc.IdempotencyKey {
			t.Errorf("%s: keys = %q, %q; want both the key %q of the command", tt.name, got[0].key, got[1].key, doc.IdempotencyKey)
		}
		if got[0].authorization != "Bearer "+old || got[1].authorization != "Bearer "+fresh || fresh == old {
			t.Errorf("%s: the retry must carry the new login, the first request the old one", tt.name)
		}

		// One effect: one idempotency row for the key, and the record shows one decision.
		if n := pw.keyRows(doc.IdempotencyKey); n != 1 {
			t.Errorf("%s: idempotency rows for the key = %d, want 1", tt.name, n)
		}
		rec := pw.show(subject)
		if got := rec.Revisions[tt.revision-1].Status; got != tt.status || rec.AcceptedRevisionNo == nil || *rec.AcceptedRevisionNo != *tt.accepted {
			t.Errorf("%s: revision %d is %q and the accepted revision %v; want %q and %d", tt.name, tt.revision, got, rec.AcceptedRevisionNo, tt.status, *tt.accepted)
		}
		requireNoSecret(t, r, old, fresh, pw.stored().RefreshToken)

		// The key is safe to repeat: the login is fresh now, the replay is the same
		// decision and adds no row.
		again := pw.cmd(append(append([]string{}, args...), "--idempotency-key", doc.IdempotencyKey, "--json")...)
		var replay wire.Decided
		strictDecode(t, again.stdout, &replay)
		if again.code != ExitOK || replay.DecisionID != doc.DecisionID || pw.keyRows(doc.IdempotencyKey) != 1 {
			t.Errorf("%s: replay: exit %d, decision %v (was %v), rows %d; want the same decision and one row",
				tt.name, again.code, replay.DecisionID, doc.DecisionID, pw.keyRows(doc.IdempotencyKey))
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestAStepUpOfAnotherAccountIsRefusedAndNothingIsDecided(t *testing.T) {
	t.Parallel()
	pw := newPersonWorld(t)
	pw.terminal.Store(true)
	const subject = "billing/limits"
	hash := pw.propose(subject, 0, "a")
	pw.clk.advance(11 * time.Minute)
	pw.iss.Configure(func(b *httpapitest.Behavior) { b.Subject = "mallory" }) // another person signs in at the provider
	file := pw.fileBytes()
	secrets := pw.secrets("mallory")

	r := pw.cmd("decision", "accept", subject, "--revision", "1", "--hash", hash, "--idempotency-key", "k-mallory")
	if r.code != ExitUnauthenticated || !strings.HasSuffix(r.stderr, "cohivela: unauthenticated: login.StepUp (rule=another_account)\n") || r.stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 6 and another_account", r.code, r.stdout, r.stderr)
	}
	got := pw.posts(decisionPath(pw, subject, 1))
	if len(got) != 1 || got[0].status != http.StatusUnauthorized {
		t.Errorf("answers = %+v, want the one refusal and no retry", got)
	}
	if pw.fileBytes() != file {
		t.Error("the stored login changed")
	}
	if n := pw.keyRows("k-mallory"); n != 0 {
		t.Errorf("idempotency rows = %d, want 0", n)
	}
	if rec := pw.show(subject); rec.AcceptedRevisionNo != nil || rec.Revisions[0].Status != "proposed" {
		t.Errorf("the record is %+v, want the revision still proposed", rec)
	}
	requireNoSecret(t, r, secrets...)
}

func TestAScriptThatGetsRecentLoginRequiredLogsInAgainAndRepeatsTheKeyWithOneEffect(t *testing.T) {
	t.Parallel()
	pw := newPersonWorld(t)
	pw.terminal.Store(false)
	const subject = "billing/limits"
	hash := pw.propose(subject, 0, "a")
	pw.clk.advance(11 * time.Minute)
	args := []string{"decision", "accept", subject, "--revision", "1", "--hash", hash, "--idempotency-key", "k-script"}

	r := pw.cmd(append(args, "--json")...)
	if r.code != ExitUnauthenticated {
		t.Fatalf("exit %d, stderr %q; want 6", r.code, r.stderr)
	}
	if doc := errorDocument(t, r.stdout); doc.Error.Code != "unauthenticated" || doc.Error.Details["rule"] != "recent_login_required" {
		t.Errorf("document %+v, want the server's recent_login_required", doc.Error)
	}
	if strings.Contains(r.stderr, "Open this URL") || pw.keyRows("k-script") != 0 || pw.show(subject).AcceptedRevisionNo != nil {
		t.Error("a refused script started a login or changed something")
	}

	pw.relogin() // the person logs in, and then repeats the command with its key
	r = pw.cmd(append(args, "--json")...)
	if r.code != ExitOK {
		t.Fatalf("after a fresh login: exit %d, stderr %q", r.code, r.stderr)
	}
	if got := pw.posts(decisionPath(pw, subject, 1)); len(got) != 2 || got[1].status != http.StatusOK || got[1].key != "k-script" {
		t.Errorf("answers = %+v, want the refusal and then one success with the key", got)
	}
	if n := pw.keyRows("k-script"); n != 1 {
		t.Errorf("idempotency rows = %d, want 1", n)
	}
}

// TestTheRowsOfTheTableOfDifferencesOnlyAPersonReaches runs the three rows of 09 §9.6
// that an agent's or a service's credential cannot reach (TEST-E2E-10), and asserts both
// sides: the local mode with --as, and the remote mode with the person's stored login.
func TestTheRowsOfTheTableOfDifferencesOnlyAPersonReaches(t *testing.T) {
	t.Parallel()
	pw := newPersonWorld(t)
	pw.terminal.Store(false)
	const subject = "billing/limits"
	hash := pw.propose(subject, 0, "a")
	rule := func(r cliResult) (string, string) {
		t.Helper()
		doc := errorDocument(t, r.stdout)
		return doc.Error.Code, doc.Error.Details["rule"]
	}

	t.Run("a person's step-up operation needs a recent login in remote mode only", func(t *testing.T) {
		pw.clk.advance(11 * time.Minute)
		remote := pw.cmd("decision", "accept", subject, "--revision", "1", "--hash", hash, "--json")
		if code, ruleName := rule(remote); remote.code != ExitUnauthenticated || code != "unauthenticated" || ruleName != "recent_login_required" {
			t.Errorf("remote: exit %d, %s rule %q; want exit 6, unauthenticated, recent_login_required", remote.code, code, ruleName)
		}
		local := pw.operator("decision", "accept", subject, "--revision", "1", "--hash", hash, "--json")
		var doc wire.Decided
		strictDecode(t, local.stdout, &doc)
		if local.code != ExitOK || doc.Decision.Outcome != "accept" {
			t.Errorf("local: exit %d, stderr %q; want the accept with no login", local.code, local.stderr)
		}
	})

	pw.relogin() // a fresh login for the rows below
	pw.mustCmd("principal", "add", "carol", "--kind", "human")

	t.Run("identity link with another issuer than the configured one", func(t *testing.T) {
		const other = "https://other-issuer.example"
		remote := pw.cmd("identity", "link", "carol", "--issuer", other, "--subject", "carol-sub", "--json")
		if code, ruleName := rule(remote); remote.code != ExitUsage || code != "invalid" || ruleName != "issuer_mismatch" {
			t.Errorf("remote: exit %d, %s rule %q; want exit 2, invalid, issuer_mismatch", remote.code, code, ruleName)
		}
		local := pw.operator("identity", "link", "carol", "--issuer", other, "--subject", "carol-sub", "--json")
		var doc wire.Identity
		strictDecode(t, local.stdout, &doc)
		if local.code != ExitOK || doc.Issuer != other {
			t.Errorf("local: exit %d, stderr %q; want the link allowed", local.code, local.stderr)
		}
	})

	t.Run("a negative revision of accept and reject", func(t *testing.T) {
		for _, verb := range []string{"accept", "reject"} {
			args := []string{"decision", verb, subject, "--revision", "-1", "--hash", hash, "--reason", "r", "--json"}
			remote := pw.cmd(args...)
			if code, ruleName := rule(remote); remote.code != ExitUsage || code != "invalid" || ruleName != "integer" {
				t.Errorf("remote %s: exit %d, %s rule %q; want exit 2, invalid, integer", verb, remote.code, code, ruleName)
			}
			local := pw.operator(args...)
			if code, ruleName := rule(local); local.code != ExitUsage || code != "invalid" || ruleName != "min_1" {
				t.Errorf("local %s: exit %d, %s rule %q; want exit 2, invalid, min_1", verb, local.code, code, ruleName)
			}
		}
	})

	t.Run("whoami names the person", func(t *testing.T) {
		r := pw.mustCmd("whoami")
		if r.stdout != "alice (human) in workspace "+pw.slug+"\n" {
			t.Errorf("stdout = %q", r.stdout)
		}
	})
}
