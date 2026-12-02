package cli

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The two modes side by side (TEST-E2E-10): every command of the CLI runs in local
// mode, against the database, and in remote mode, through the whole handler of
// adapter/httpapi over HTTP against the same kind of database, as the same kind of
// principal. What they print is the same after IDs, times, hashes and tokens are
// replaced, except where the table of differences of 09 §9.6 says otherwise, and each
// of those is written out below with the lines of both modes: a difference that is not
// listed fails the test, and so does a listed one that is not there.
//
// These parity tests use one credential, COHIVELA_TOKEN, which is an agent's or a
// service's. So the commands that only a person may run are run as an agent in both
// modes, and meet the refusal of each mode. The person's side of the table (a step-up
// operation, identity link, a negative revision of a decision) is tested with a stored
// login in login_db_test.go.

// parityServer is the whole handler of adapter/httpapi over the test database, on a
// loopback address, with a clock the test moves: the rate limits of §9.7 run on it,
// so that no wait decides a test and a burst is a burst. It counts the requests that
// reach it.
type parityServer struct {
	srv      *httptest.Server
	clk      *movingClock
	requests atomic.Int64
}

func startParityServer(t *testing.T) *parityServer {
	t.Helper()
	ctx := postgrestest.Context(t)
	svc, err := app.New(ctx, config.Config{DatabaseURL: postgrestest.URL(t)})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	p := &parityServer{clk: &movingClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}
	handler := httpapi.NewHandler(t.Context(), httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), Clock: p.clk, IDs: ids.UUIDv7{},
	})
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// recordedStep is one compared command of a world, as it printed, normalized.
type recordedStep struct {
	name string
	diff *difference
	got  outcome
	sent int64 // requests that reached the server while the command ran
}

// outcome is the exit code and the two streams of a command.
type outcome struct {
	code           int
	stdout, stderr string
}

// side is what one mode prints for a documented difference: the exit code, and the
// stderr line of an error or of a success (the key reported on stderr).
type side struct {
	code   int
	stderr string
}

// difference is a row of the table of 09 §9.6 at work: what each mode must print.
type difference struct {
	row           string
	local, remote side
	notSent       bool // the remote mode refuses the command before it sends anything
}

// parityWorld is one workspace in the test database run in one mode and one output
// format. Its people and its agents are made through the local CLI as the first human,
// who in this version of the CLI cannot act remotely. Its compared steps are run as
// an agent or a service: through the database with --as in a local world, through the
// server with that principal's token in a remote one.
type parityWorld struct {
	t       *testing.T
	server  *parityServer
	remote  bool
	asJSON  bool
	slug    string
	local   config.Config
	db      *countingDB // the database of a remote world's configuration, which must stay unused
	tokens  map[string]string
	n       *normalizer
	steps   []recordedStep
	tempDir string
}

func newParityWorld(t *testing.T, server *parityServer, remote, asJSON bool) *parityWorld {
	t.Helper()
	w := &parityWorld{t: t, server: server, remote: remote, asJSON: asJSON, slug: uuid.NewString(), tokens: map[string]string{},
		local: config.Config{DatabaseURL: postgrestest.URL(t)}, tempDir: t.TempDir()}
	w.n = newNormalizer(w.tempDir)
	if remote {
		w.db = newCountingDB(t)
	}
	w.setup("workspace create", "workspace", "create", w.slug, "--name", "Parity", "--first-human", "alice")
	for _, p := range []struct{ handle, kind string }{{"bot", "agent"}, {"svc", "service"}, {"carol", "human"}} {
		w.setup("principal add", "principal", "add", p.handle, "--kind", p.kind)
	}
	for _, handle := range []string{"bot", "svc"} {
		issued := w.setup("token issue", "token", "issue", handle, "--label", "parity")
		w.tokens[handle] = w.first(issued, reSecret, "token secret")
	}
	return w
}

// setup runs a command as the first human, through the database, in every world, and
// stops the test when it fails. It is not compared: it is how the two worlds come to
// the same state.
func (w *parityWorld) setup(name string, args ...string) cliResult {
	w.t.Helper()
	if args[0] == "workspace" {
		r := runCLI(w.t, w.local, args...)
		w.mustSucceed(name, r)
		return r
	}
	r := runCLI(w.t, w.local, append([]string{"--workspace", w.slug, "--as", "alice"}, args...)...)
	w.mustSucceed(name, r)
	return r
}

func (w *parityWorld) mustSucceed(name string, r cliResult) {
	w.t.Helper()
	if r.code != ExitOK {
		w.t.Fatalf("setup %s: exit %d, stderr %q", name, r.code, r.stderr)
	}
}

// as runs one compared command as handle and records what it printed. diff is the row
// of the table that explains a difference between the modes, or nil when the modes
// must print the same.
func (w *parityWorld) as(name, handle string, diff *difference, args ...string) cliResult {
	w.t.Helper()
	cfg, full := w.local, append([]string{"--workspace", w.slug, "--as", handle}, args...)
	if w.remote {
		// A burst never decides a test: the limits of §9.7 refill on this clock.
		w.server.clk.advance(time.Second)
		cfg = config.Config{ServerURL: w.server.srv.URL, Token: w.tokens[handle], Workspace: w.slug, DatabaseURL: w.db.url}
		full = append([]string(nil), args...)
	}
	if w.asJSON {
		full = append(full, "--json")
	}
	before := w.server.requests.Load()
	r := runCLI(w.t, cfg, full...)
	sent := w.server.requests.Load() - before
	// IDs and hashes are numbered in order of appearance. A command that the table lists
	// as different may print an ID or a hash in one mode only, which would shift every
	// number after it, so it gets numbers of its own.
	n := w.n
	if diff != nil {
		n = newNormalizer(w.tempDir)
	}
	w.steps = append(w.steps, recordedStep{name: name, diff: diff, got: outcome{r.code, n.apply(r.stdout), n.apply(r.stderr)}, sent: sent})
	return r
}

func (w *parityWorld) first(r cliResult, re *regexp.Regexp, what string) string {
	w.t.Helper()
	m := re.FindString(r.stdout)
	if m == "" {
		w.t.Fatalf("no %s in the output of the last command: %q (exit %d, stderr %q)", what, r.stdout, r.code, r.stderr)
	}
	return m
}

func (w *parityWorld) id(r cliResult) string   { w.t.Helper(); return w.first(r, reUUID, "ID") }
func (w *parityWorld) hash(r cliResult) string { w.t.Helper(); return w.first(r, reHash, "hash") }

// The rows of the table of 09 §9.6 that these tests can reach with an agent's token,
// by the words of its first column.
const (
	rowField    = "field of an error the server found"
	rowMessage  = "message of an error"
	rowOrder    = "order of checks"
	rowRequired = "an empty argument that is a path parameter or a required request field"
	rowUTF8     = "text that is not valid UTF-8"
	rowKeySpace = "an idempotency key with a space at an end"
	rowTooLarge = "a request over 1 MiB"
	rowKeyLine  = "the idempotency key on stderr"
)

const agentDenied = " (actor_kind=agent rule=kind_not_allowed)"

// line is the stderr of an error: cohivela: <kind>: <message>.
func line(kind, message string) string { return "cohivela: " + kind + ": " + message + "\n" }

// stepUpRefusal is the difference of every step-up route: both modes refuse an agent
// with forbidden and the same details, and name their own operation, the service's
// in local mode and the adapter's over HTTP (09 §9.4: the adapter refuses before it
// calls the service).
func stepUpRefusal(op string) *difference {
	return &difference{row: rowMessage,
		local:  side{ExitForbidden, line("forbidden", op+agentDenied)},
		remote: side{ExitForbidden, line("forbidden", "httpapi.requireStepUp"+agentDenied)}}
}

// differ is a difference of one row: the two modes exit with the code of their
// kind and print the two lines.
func differ(row string, local, remote side) *difference {
	return &difference{row: row, local: local, remote: remote}
}

// fieldRenamed is the difference of an error whose kind, rule and operation are the
// same in both modes and whose field the adapter renames to the request's.
func fieldRenamed(code int, kind, op, localField, remoteField, rule string) *difference {
	detail := func(field string) string { return op + " (field=" + field + " rule=" + rule + ")" }
	return differ(rowField, side{code, line(kind, detail(localField))}, side{code, line(kind, detail(remoteField))})
}

// scenario is the list of compared commands. Each is run as an agent or a service,
// in text or with --json, in the world's mode. Every command that takes a key is
// given one, so that a key made for the caller does not show on stderr, except where
// the test is about that.
func (w *parityWorld) scenario() {
	const (
		subject    = "cache/engine"
		dependency = "contract:cache-api"
		issuer     = "https://issuer.example"
	)
	file := w.tempDir + "/contract-v2.txt"
	if err := writeFile(file, "version: 2\n"); err != nil {
		w.t.Fatal(err)
	}

	// People and credentials: reads, and what an agent may not do.
	w.as("principal list", "bot", nil, "principal", "list")
	w.as("token list by an agent", "bot", nil, "token", "list")
	w.as("principal add by an agent", "bot", stepUpRefusal("tenancy.AddPrincipal"), "principal", "add", "evil", "--kind", "agent", "--idempotency-key", "k-add")
	w.as("principal disable by an agent", "bot", stepUpRefusal("tenancy.DisablePrincipal"), "principal", "disable", "carol", "--reason", "r", "--idempotency-key", "k-disable")
	w.as("identity link by an agent", "bot", stepUpRefusal("tenancy.LinkIdentity"), "identity", "link", "carol", "--issuer", issuer, "--subject", "s", "--idempotency-key", "k-link")
	w.as("token issue by an agent", "bot", stepUpRefusal("tenancy.IssueToken"), "token", "issue", "svc", "--label", "l", "--idempotency-key", "k-issue")
	w.as("token revoke by an agent", "bot", stepUpRefusal("tenancy.RevokeToken"), "token", "revoke", uuidLike)

	// Tasks.
	create := []string{"task", "create", "--title", "Reserve IPs <&>", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1"}
	task := w.id(w.as("task create", "bot", nil, create...))
	w.as("task create replayed", "bot", nil, create...)
	w.as("task create with another body for the same key", "bot", nil, "task", "create", "--title", "Other", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1")
	w.as("task create with an owner that is not a human", "bot",
		fieldRenamed(ExitUsage, "invalid", "task.Create", "owner_id", "owner", "human_principal_in_workspace"),
		"task", "create", "--title", "t", "--objective", "o", "--owner", "bot", "--idempotency-key", "k-owner-bot")
	w.as("task create with an owner that does not exist", "bot",
		fieldRenamed(ExitNotFound, "not_found", "tenancy.PrincipalByHandle", "handle", "owner", "no_such_principal"),
		"task", "create", "--title", "t", "--objective", "o", "--owner", "ghost", "--idempotency-key", "k-owner-ghost")
	w.as("task create with a kind that does not exist", "bot", nil, "task", "create", "--title", "t", "--objective", "o", "--owner", "alice", "--kind", "bogus", "--idempotency-key", "k-kind")
	w.as("task show", "bot", nil, "task", "show", task)
	w.as("task show of a task that does not exist", "bot", nil, "task", "show", uuidLike)
	w.as("task move", "bot", nil, "task", "move", task, "ready", "--expected-revision", "1")
	w.as("task move with a stale revision", "bot", nil, "task", "move", task, "in_progress", "--expected-revision", "1")
	w.as("task move to a state that does not exist", "bot",
		fieldRenamed(ExitUsage, "invalid", "task.Transition", "to", "state", "unknown_state"),
		"task", "move", task, "limbo", "--expected-revision", "2")
	w.as("task move to done by an agent", "bot", nil, "task", "move", task, "done", "--expected-revision", "2")
	w.as("task move to in progress", "bot", nil, "task", "move", task, "in_progress", "--expected-revision", "2")
	w.as("task show after the moves", "bot", nil, "task", "show", task)

	// A decision proposed by an agent, and what an agent may not do to it.
	propose := []string{"decision", "propose", subject, "--title", "Cache engine", "--context", "Which cache? <fast> & cheap",
		"--choose", "redis:Use Redis: fast & <simple>", "--rationale", "Latency & simplicity", "--alt", "memcached:Use Memcached:no persistence: restarts lose data",
		"--alt", "none:No cache:too slow", "--ref", "Bench=https://example.com/bench?a=b&c=d", "--expected-latest-revision", "0", "--owner", "alice",
		"--idempotency-key", "propose-1"}
	hash1 := w.hash(w.as("decision propose", "bot", nil, propose...))
	w.as("decision propose replayed", "bot", nil, propose...)
	other := func(extra ...string) []string {
		return append([]string{"decision", "propose", "other/subject", "--title", "T", "--context", "C", "--rationale", "R", "--expected-latest-revision", "0",
			"--idempotency-key", "k-other"}, extra...)
	}
	w.as("decision propose with a stale expected revision", "bot", nil, "decision", "propose", subject, "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", "k-stale")
	w.as("decision propose with an owner that does not exist", "bot",
		fieldRenamed(ExitNotFound, "not_found", "tenancy.PrincipalByHandle", "handle", "owner", "no_such_principal"),
		other("--choose", "x:X", "--owner", "ghost")...)
	w.as("decision propose of a first revision without an owner", "bot",
		fieldRenamed(ExitUsage, "invalid", "decision.Propose", "owner_id", "owner", "required_for_first_proposal"),
		other("--choose", "x:X")...)
	w.as("decision propose with an option key that is not allowed", "bot", nil, other("--choose", "!!!:X", "--owner", "alice")...)
	// An empty alternative key is option_key in both modes; only the chosen option's is required over HTTP.
	w.as("decision propose with an empty alternative key", "bot", nil, other("--choose", "x:X", "--alt", ":S:R", "--owner", "alice")...)

	// Commands that meet a different check in each mode.
	w.as("decision propose with an empty chosen key", "bot",
		differ(rowRequired, side{ExitUsage, line("invalid", "decision.Propose (field=chosen.key rule=option_key)")},
			side{ExitUsage, line("invalid", "httpapi.proposeRevision (field=chosen.key rule=required)")}),
		other("--choose", ":X", "--owner", "alice")...)
	w.as("decision propose with an empty subject", "bot",
		&difference{row: rowRequired, notSent: true,
			local:  side{ExitUsage, line("invalid", "decision.Propose (field=subject_key rule=format)")},
			remote: side{ExitUsage, line("invalid", "client.ProposeRevision (field=subject_key rule=required)")}},
		"decision", "propose", "", "--title", "T", "--context", "C", "--choose", "x:X", "--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice",
		"--idempotency-key", "k-empty-subject")
	w.as("decision propose with an option key that is not UTF-8", "bot",
		&difference{row: rowUTF8, notSent: true,
			local:  side{ExitOK, ""},
			remote: side{ExitUsage, line("invalid", "client.ProposeRevision (field=chosen.key rule=utf8_without_nul)")}},
		"decision", "propose", "other/bytes", "--title", "T", "--context", "C", "--choose", "a\xff:X", "--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice",
		"--idempotency-key", "k-bytes")

	w.as("decision show", "bot", nil, "decision", "show", subject)
	w.as("decision show of one revision", "bot", nil, "decision", "show", subject, "--revision", "1")
	// A revision that is in the range of the server is answered by the server, with its own operation.
	noSuchRevision := func(op string) side { return side{ExitNotFound, line("not_found", op+" (rule=no_such_revision)")} }
	w.as("decision show of a revision that does not exist", "bot", differ(rowMessage, noSuchRevision("cli.decision"), noSuchRevision("httpapi.showDecision")),
		"decision", "show", subject, "--revision", "7")
	w.as("decision show of the largest revision", "bot", differ(rowMessage, noSuchRevision("cli.decision"), noSuchRevision("httpapi.showDecision")),
		"decision", "show", subject, "--revision", "2147483647")
	// A number the server cannot take is chosen by the CLI as in local mode, so both print the same.
	w.as("decision show of a negative revision", "bot", nil, "decision", "show", subject, "--revision", "-1")
	w.as("decision show of a huge revision", "bot", nil, "decision", "show", subject, "--revision", "9999999999")
	w.as("decision show of a revision of zero", "bot", nil, "decision", "show", subject, "--revision", "0")
	w.as("decision show of a subject that does not exist", "bot", nil, "decision", "show", "nothing/here")
	w.as("decision accept by an agent", "bot", stepUpRefusal("decision.Decide"), "decision", "accept", subject, "--revision", "1", "--hash", hash1, "--idempotency-key", "k-accept")
	w.as("decision reject by an agent", "bot", stepUpRefusal("decision.Decide"), "decision", "reject", subject, "--revision", "1", "--hash", hash1, "--reason", "r", "--idempotency-key", "k-reject")
	w.as("decision accept by an agent with a negative revision", "bot",
		differ(rowOrder, side{ExitUsage, line("invalid", "decision.Decide (field=revision_no rule=min_1)")},
			side{ExitForbidden, line("forbidden", "httpapi.requireStepUp"+agentDenied)}),
		"decision", "accept", subject, "--revision", "-1", "--hash", hash1, "--idempotency-key", "k-accept-neg")

	// What an agent may not do to a dependency or a validation.
	w.setup("decision accept", "decision", "accept", subject, "--revision", "1", "--hash", hash1)
	w.as("dependency declare by an agent", "bot", stepUpRefusal("validity.Declare"), "dependency", "declare", subject, dependency, "--idempotency-key", "k-declare")
	w.setup("dependency declare", "dependency", "declare", subject, dependency)
	validate := []string{"validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "supported", "--checked", dependency + "=1", "--rationale", "r",
		"--idempotency-key", "k-validate"}
	w.as("validation record by an agent", "bot", stepUpRefusal("validity.Validate"), validate...)
	w.as("validation record by an agent with a result that does not exist", "bot",
		differ(rowOrder, side{ExitUsage, line("invalid", "validity.Validate (field=result rule=supported_uncertain_or_unsupported)")},
			side{ExitForbidden, line("forbidden", "httpapi.requireStepUp"+agentDenied)}),
		"validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "maybe", "--checked", dependency+"=1", "--rationale", "r", "--idempotency-key", "k-validate-maybe")

	// Versions of the dependency, recorded by a service.
	w.as("dependency record", "svc", nil, "dependency", "record", dependency, "--label", "v1 <first>", "--hash", hash64, "--idempotency-key", "ver-1")
	w.as("dependency record replayed", "svc", nil, "dependency", "record", dependency, "--label", "v1 <first>", "--hash", hash64, "--idempotency-key", "ver-1")
	w.as("dependency record with a source that is not allowed", "svc", nil, "dependency", "record", dependency, "--label", "v", "--hash", hash64, "--source", "bogus", "--idempotency-key", "k-source")
	w.as("dependency record with an empty key", "svc",
		&difference{row: rowRequired, notSent: true,
			local:  side{ExitUsage, line("invalid", "validity.RecordVersion (field=dependency_key rule=format)")},
			remote: side{ExitUsage, line("invalid", "client.RecordVersion (field=dependency_key rule=required)")}},
		"dependency", "record", "", "--label", "v", "--hash", hash64, "--idempotency-key", "k-empty-dependency")
	w.as("dependency record with a source that is not UTF-8", "svc",
		&difference{row: rowUTF8, notSent: true,
			local:  side{ExitUsage, line("invalid", "validity.RecordVersion (field=source rule=manual_or_fixture)")},
			remote: side{ExitUsage, line("invalid", "client.RecordVersion (field=source rule=utf8_without_nul)")}},
		"dependency", "record", dependency, "--label", "v", "--hash", hash64, "--source", "\xff", "--idempotency-key", "k-source-bytes")
	w.setup("validation record", "validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "supported",
		"--checked", dependency+"=1", "--rationale", "Checked <against> v1", "--idempotency-key", "val-1")
	w.as("brief with a supported dependency", "bot", nil, "brief", task)
	w.as("task subject add", "bot", nil, "task", "subject", "add", task, subject, "--idempotency-key", "sub-1")
	w.as("task subject add replayed", "bot", nil, "task", "subject", "add", task, subject, "--idempotency-key", "sub-1")
	w.as("task subject add of a subject without a record", "bot", nil, "task", "subject", "add", task, "no/record", "--idempotency-key", "sub-2")
	w.as("task subject add with an empty subject", "bot",
		differ(rowRequired, side{ExitUsage, line("invalid", "task.AddSubject (field=subject_key rule=format)")},
			side{ExitUsage, line("invalid", "httpapi.addTaskSubject (field=subject_key rule=required)")}),
		"task", "subject", "add", task, "", "--idempotency-key", "sub-3")
	w.as("brief", "bot", nil, "brief", task)
	w.as("brief of a task that does not exist", "bot", nil, "brief", uuidLike)
	w.as("dependency record from a file", "svc", nil, "dependency", "record", dependency, "--label", "v2", "--content-file", file, "--source", "fixture", "--idempotency-key", "ver-2")
	w.as("dependency record with an observed time", "svc", nil, "dependency", "record", dependency, "--label", "v3", "--hash", strings.Repeat("cd", 32),
		"--observed-at", "2026-01-02T03:04:05.123456+07:00", "--idempotency-key", "ver-3")
	w.as("dependency record with an observed time in the future", "svc", nil, "dependency", "record", dependency, "--label", "v4", "--hash", strings.Repeat("ef", 32),
		"--observed-at", "2999-01-01T00:00:00Z", "--idempotency-key", "ver-4")

	// Revalidation.
	w.as("revalidation list before a scan", "svc", nil, "revalidation", "list")
	w.as("revalidation scan", "svc", nil, "revalidation", "scan")
	w.as("revalidation scan again", "bot", nil, "revalidation", "scan")
	w.as("revalidation list", "svc", nil, "revalidation", "list")
	w.as("revalidation list of open items", "svc", nil, "revalidation", "list", "--state", "open")
	w.as("revalidation list of resolved items", "svc", nil, "revalidation", "list", "--state", "resolved")
	w.as("revalidation list with an empty state", "svc", nil, "revalidation", "list", "--state", "")
	w.as("revalidation list with a state that does not exist", "svc", nil, "revalidation", "list", "--state", "bogus")
	w.as("revalidation list with a state that is not UTF-8", "svc",
		&difference{row: rowUTF8, notSent: true,
			local:  side{ExitUsage, line("invalid", "validity.ListItems (field=state rule=open_resolved_or_obsolete)")},
			remote: side{ExitUsage, line("invalid", "client.ListRevalidationItems (field=state rule=utf8_without_nul)")}},
		"revalidation", "list", "--state", "\xff")
	w.as("brief with a dependency that needs revalidation", "bot", nil, "brief", task)
	// A person validates the latest versions and the scan resolves the item, so that
	// "every state", "open" and "resolved" are three different lists.
	w.setup("validation record of the latest versions", "validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "uncertain",
		"--checked", dependency+"=4", "--rationale", "Checked again", "--idempotency-key", "val-2")
	w.as("revalidation scan resolves the item", "svc", nil, "revalidation", "scan")
	w.as("revalidation list of open items after the scan", "svc", nil, "revalidation", "list", "--state", "open")
	w.as("revalidation list of resolved items after the scan", "svc", nil, "revalidation", "list", "--state", "resolved")
	w.as("revalidation list with an empty state after the scan", "svc", nil, "revalidation", "list", "--state", "")
	w.as("revalidation list after the scan", "bot", nil, "revalidation", "list")
	w.as("brief after the scan", "bot", nil, "brief", task)

	// Text, keys and sizes that only one mode can carry.
	w.as("task create with a key that has a space at an end", "bot",
		&difference{row: rowKeySpace, notSent: true,
			local:  side{ExitOK, ""},
			remote: side{ExitUsage, line("invalid", "client.CreateTask (field=idempotency_key rule=leading_or_trailing_space)")}},
		"task", "create", "--title", "Spaced", "--objective", "o", "--owner", "alice", "--idempotency-key", " k ")
	w.as("task create with a title that is not UTF-8", "bot",
		&difference{row: rowMessage, notSent: true,
			local:  side{ExitUsage, line("invalid", "task.Create (field=title rule=utf8_without_nul)")},
			remote: side{ExitUsage, line("invalid", "client.CreateTask (field=title rule=utf8_without_nul)")}},
		"task", "create", "--title", "a\xff", "--objective", "o", "--owner", "alice", "--idempotency-key", "bytes-1")
	w.as("task move to a state that is not UTF-8", "bot",
		&difference{row: rowUTF8, notSent: true,
			local:  side{ExitUsage, line("invalid", "task.Transition (field=to rule=unknown_state)")},
			remote: side{ExitUsage, line("invalid", "client.TransitionTask (field=state rule=utf8_without_nul)")}},
		"task", "move", task, "\xff", "--expected-revision", "3")
	w.as("task create with a kind that is not UTF-8", "bot",
		&difference{row: rowUTF8, notSent: true,
			local:  side{ExitUsage, line("invalid", "task.Create (field=kind rule=unknown_kind)")},
			remote: side{ExitUsage, line("invalid", "client.CreateTask (field=kind rule=utf8_without_nul)")}},
		"task", "create", "--title", "t", "--objective", "o", "--owner", "alice", "--kind", "\xff", "--idempotency-key", "bytes-2")
	w.as("task move to an empty state", "bot",
		differ(rowRequired, side{ExitUsage, line("invalid", "task.Transition (field=to rule=unknown_state)")},
			side{ExitUsage, line("invalid", "httpapi.transitionTask (field=state rule=required)")}),
		"task", "move", task, "", "--expected-revision", "3")
	w.as("task create with a generated key", "bot", nil, "task", "create", "--title", "Generated", "--objective", "o", "--owner", "alice", "--kind", "operations")
	// The key is reported before a request is sent, so also when the server then refuses it before it uses the key;
	// in local mode a handle that does not resolve fails before the key is needed.
	w.as("task create with a generated key and an owner that does not exist", "bot",
		&difference{row: rowKeyLine,
			local:  side{ExitNotFound, line("not_found", "tenancy.PrincipalByHandle (field=handle rule=no_such_principal)")},
			remote: side{ExitNotFound, "idempotency key: <id:1>\n" + line("not_found", "tenancy.PrincipalByHandle (field=owner rule=no_such_principal)")}},
		"task", "create", "--title", "t", "--objective", "o", "--owner", "ghost")
	w.as("decision propose at every limit, written as control characters", "bot",
		&difference{row: rowTooLarge, notSent: true,
			local:  side{ExitOK, ""},
			remote: side{ExitUsage, line("invalid", "client.ProposeRevision (field=body rule=too_large)")}},
		atEveryLimit("huge/limits", "k-huge")...)
}

// atEveryLimit is a proposal whose text is at the limit of every field that takes
// 8,192 bytes, in control characters, which JSON writes as six bytes each, with 20
// alternatives: in local mode the service accepts it, and as a request it is over the
// 1 MiB the server reads (09 §9.10).
func atEveryLimit(subject, key string) []string {
	text := strings.Repeat("\x01", 8192)
	args := []string{"decision", "propose", subject, "--title", "T", "--context", text, "--choose", "x:X", "--rationale", text,
		"--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", key}
	for i := range 20 {
		args = append(args, "--alt", "k"+strconv.Itoa(i)+":S:"+text)
	}
	return args
}

// compare checks every step of the two worlds: the same, or the documented difference.
func compareWorlds(t *testing.T, local, remote *parityWorld) {
	t.Helper()
	if len(local.steps) != len(remote.steps) {
		t.Fatalf("the worlds ran %d and %d steps", len(local.steps), len(remote.steps))
	}
	for i := range local.steps {
		l, r := local.steps[i], remote.steps[i]
		if l.name != r.name {
			t.Fatalf("step %d is %q in one world and %q in the other", i, l.name, r.name)
		}
		t.Run(l.name, func(t *testing.T) {
			checkStep(t, l.diff, l.got, r.got, local.asJSON)
			if want := int64(1); l.diff != nil && l.diff.notSent {
				if r.sent != 0 {
					t.Errorf("remote: requests that reached the server = %d, want 0: the CLI refuses before it sends", r.sent)
				}
			} else if r.sent != want {
				t.Errorf("remote: requests that reached the server = %d, want %d", r.sent, want)
			}
			if l.sent != 0 {
				t.Errorf("local: requests that reached the server = %d, want 0", l.sent)
			}
		})
	}
}

// checkStep: the modes print the same, or what the row says, and nothing else.
func checkStep(t *testing.T, d *difference, local, remote outcome, asJSON bool) {
	t.Helper()
	if d == nil {
		if local != remote {
			t.Errorf("the modes differ, and the design lists no difference here:\n local  exit %d\n stdout %q\n stderr %q\n remote exit %d\n stdout %q\n stderr %q",
				local.code, local.stdout, local.stderr, remote.code, remote.stdout, remote.stderr)
		}
		return
	}
	checkSide(t, "local", d.local, local, asJSON)
	checkSide(t, "remote", d.remote, remote, asJSON)
	if local == remote {
		t.Errorf("the row %q lists a difference here, and the modes print the same", d.row)
	}
}

func checkSide(t *testing.T, mode string, want side, got outcome, asJSON bool) {
	t.Helper()
	if got.code != want.code || got.stderr != want.stderr {
		t.Errorf("%s: exit %d, stderr %q; want exit %d, stderr %q", mode, got.code, got.stderr, want.code, want.stderr)
	}
	switch {
	case want.code == ExitOK && got.stdout == "":
		t.Errorf("%s: a success printed no result", mode)
	case want.code != ExitOK && asJSON:
		// The line of the error is the last of stderr: a key reported before the call stands above it.
		lines := strings.SplitAfter(want.stderr, "\n")
		errorLine := lines[len(lines)-2]
		var doc wire.Error
		if err := json.Unmarshal([]byte(got.stdout), &doc); err != nil || doc.Schema != "cohivela.error.v1" ||
			"cohivela: "+doc.Error.Code+": "+doc.Error.Message+"\n" != errorLine {
			t.Errorf("%s: stdout = %q (%v), want the error document of the line %q", mode, got.stdout, err, errorLine)
		}
	case want.code != ExitOK && got.stdout != "":
		t.Errorf("%s: stdout = %q, want nothing", mode, got.stdout)
	}
}

func TestIntegrationRemoteModePrintsWhatLocalModePrints(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct {
		name   string
		asJSON bool
	}{{"text", false}, {"json", true}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			server := startParityServer(t)
			local := newParityWorld(t, server, false, mode.asJSON)
			remote := newParityWorld(t, server, true, mode.asJSON)
			local.scenario()
			remote.scenario()
			compareWorlds(t, local, remote)
			if n := remote.db.conns.Load(); n != 0 {
				t.Errorf("connections made to the database by the remote world's commands = %d, want 0", n)
			}
		})
	}
}

// writeFile writes a small file with the owner's rights only.
func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

// remoteConfigOf is the configuration of a remote world's command line, for handle.
func (w *parityWorld) remoteConfigOf(handle string) config.Config {
	return config.Config{ServerURL: w.server.srv.URL, Token: w.tokens[handle], Workspace: w.slug, DatabaseURL: w.db.url}
}

// runBoth runs one command with cfg and checks it twice, in text and with --json,
// against the exit code and the stderr line; the document of --json must be that line.
// beforeEach, when it is not nil, runs before each of the two: a test that sends
// requests the server does not admit moves the clock there, since a refused request
// spends a token of the client address that is not given back (09 §9.7).
func runBoth(t *testing.T, cfg config.Config, want side, beforeEach func(), args ...string) {
	t.Helper()
	for _, asJSON := range []bool{false, true} {
		if beforeEach != nil {
			beforeEach()
		}
		a := args
		if asJSON {
			a = append(append([]string(nil), args...), "--json")
		}
		r := runCLI(t, cfg, a...)
		checkSide(t, "json="+strconv.FormatBool(asJSON), want, outcome{r.code, r.stdout, r.stderr}, asJSON)
	}
}

// TestIntegrationAnAgentTokenCannotAcceptADecisionAndTheRevisionStaysProposed: the
// server refuses the agent with forbidden, exit 4, and decides nothing; a person's
// accept, which can only be made in local mode in this version, is then seen through
// the token (invariant: only humans decide, 09 §9.1).
func TestIntegrationAnAgentTokenCannotAcceptADecisionAndTheRevisionStaysProposed(t *testing.T) {
	t.Parallel()
	w := newParityWorld(t, startParityServer(t), true, false)
	bot := w.remoteConfigOf("bot")
	const subject = "cache/engine"

	proposed := runCLI(t, bot, "decision", "propose", subject, "--title", "Cache", "--context", "Which cache", "--choose", "redis:Use Redis", "--rationale", "Fast",
		"--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", "k-propose", "--json")
	if proposed.code != ExitOK {
		t.Fatalf("decision propose over HTTP: exit %d, stderr %q", proposed.code, proposed.stderr)
	}
	var p wire.Proposed
	if err := json.Unmarshal([]byte(proposed.stdout), &p); err != nil || p.RevisionNo != 1 {
		t.Fatalf("decision propose: stdout %q (%v), want revision 1", proposed.stdout, err)
	}
	hash := p.ContentHash

	runBoth(t, bot, side{ExitForbidden, line("forbidden", "httpapi.requireStepUp"+agentDenied)}, nil,
		"decision", "accept", subject, "--revision", "1", "--hash", hash, "--idempotency-key", "k-accept")
	runBoth(t, bot, side{ExitForbidden, line("forbidden", "httpapi.requireStepUp"+agentDenied)}, nil,
		"decision", "reject", subject, "--revision", "1", "--hash", hash, "--reason", "no", "--idempotency-key", "k-reject")

	show := func() wire.Decision {
		t.Helper()
		r := runCLI(t, bot, "decision", "show", subject, "--json")
		var d wire.Decision
		if r.code != ExitOK || json.Unmarshal([]byte(r.stdout), &d) != nil || len(d.Revisions) != 1 {
			t.Fatalf("decision show: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
		}
		return d
	}
	if d := show(); d.Revisions[0].Status != "proposed" || d.Revisions[0].Decision != nil || d.AcceptedRevisionNo != nil {
		t.Errorf("after the agent's accept and reject: status %q, decision %+v, accepted %v; want proposed and no decision", d.Revisions[0].Status, d.Revisions[0].Decision, d.AcceptedRevisionNo)
	}

	w.setup("decision accept", "decision", "accept", subject, "--revision", "1", "--hash", hash)
	if d := show(); d.Revisions[0].Status != "accepted" || d.AcceptedRevisionNo == nil || *d.AcceptedRevisionNo != 1 {
		t.Errorf("after the person's accept: status %q, accepted %v; want accepted revision 1", d.Revisions[0].Status, d.AcceptedRevisionNo)
	}
}

// TestIntegrationEveryFaultOfTheCredentialOrTheWorkspaceIsTheFixed401: a revoked
// token, a token of a disabled principal, of another workspace, an unknown token, a
// wrong secret, an unknown or malformed workspace are all `unauthenticated`, exit 6,
// with the one message of the server and no hint of the cause. In local mode the
// workspace and the actor are what --workspace and --as name, and an unknown or
// disabled one is not_found (09 §9.6, Differences between the modes).
func TestIntegrationEveryFaultOfTheCredentialOrTheWorkspaceIsTheFixed401(t *testing.T) {
	t.Parallel()
	server := startParityServer(t)
	w := newParityWorld(t, server, true, false)
	other := newParityWorld(t, server, true, false)

	// A second token of bot that is then revoked, and a principal that is then disabled.
	second := w.setup("token issue", "token", "issue", "bot", "--label", "second", "--idempotency-key", "k-second")
	revoked := w.first(second, reSecret, "token secret")
	w.setup("token revoke", "token", "revoke", w.id(second))
	w.setup("principal add", "principal", "add", "old", "--kind", "agent", "--idempotency-key", "k-old")
	old := w.setup("token issue", "token", "issue", "old", "--label", "old", "--idempotency-key", "k-old-token")
	w.tokens["old"] = w.first(old, reSecret, "token secret")
	if r := runCLI(t, w.remoteConfigOf("old"), "whoami"); r.code != ExitOK {
		t.Fatalf("whoami of a principal that is not disabled yet: exit %d, stderr %q", r.code, r.stderr)
	}
	w.setup("principal disable", "principal", "disable", "old", "--reason", "left", "--idempotency-key", "k-disable")

	// A token that has the shape of one and that no one holds, and a real token with the wrong secret.
	idOfBot, _, _ := tenancyParse(t, w.tokens["bot"])
	unknown := tenancyFormat(uuid.New(), [32]byte{9})
	wrongSecret := tenancyFormat(idOfBot, [32]byte{8})

	const fixed = "cohivela: unauthenticated: authentication failed\n"
	denied := side{ExitUnauthenticated, fixed}
	with := func(token, workspace string) config.Config {
		cfg := w.remoteConfigOf("bot")
		cfg.Token, cfg.Workspace = token, workspace
		return cfg
	}
	for _, tt := range []struct {
		name string
		cfg  config.Config
	}{
		{"a token that was revoked", with(revoked, w.slug)},
		{"a token of a principal that was disabled", w.remoteConfigOf("old")},
		{"a token of another workspace", with(other.tokens["bot"], w.slug)},
		{"a token no one holds", with(unknown, w.slug)},
		{"a token with the wrong secret", with(wrongSecret, w.slug)},
		{"a workspace that does not exist", with(w.tokens["bot"], "nope-"+uuid.NewString())},
		{"a workspace slug that is not one", with(w.tokens["bot"], "Bad Slug")},
		{"a workspace slug that is not UTF-8", with(w.tokens["bot"], "bad\xff")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := server.requests.Load()
			runBoth(t, tt.cfg, denied, func() { server.clk.advance(time.Second) }, "whoami")
			if n := server.requests.Load() - before; n != 2 {
				t.Errorf("requests that reached the server = %d, want 2 (text and --json): the CLI sends, and the server alone says no", n)
			}
		})
	}

	// The local-mode side of the row: not_found for an unknown or disabled actor and
	// workspace, invalid for a handle or a slug that cannot exist.
	notFound := side{ExitNotFound, line("not_found", "tenancy.ResolveActor (rule=no_active_principal)")}
	for _, tt := range []struct {
		name string
		args []string
		want side
	}{
		{"an actor that does not exist", []string{"--workspace", w.slug, "--as", "ghost"}, notFound},
		{"an actor that is disabled", []string{"--workspace", w.slug, "--as", "old"}, notFound},
		{"a workspace that does not exist", []string{"--workspace", "nope-" + uuid.NewString(), "--as", "bot"}, notFound},
		{"an actor that is not a handle", []string{"--workspace", w.slug, "--as", "Bad Handle"}, side{ExitUsage, line("invalid", "tenancy.ResolveActor (field=handle rule=format)")}},
		{"a workspace that is not a slug", []string{"--workspace", "Bad Slug", "--as", "bot"}, side{ExitUsage, line("invalid", "tenancy.ResolveActor (field=slug rule=format)")}},
	} {
		t.Run("local mode with "+tt.name, func(t *testing.T) {
			r := runCLI(t, w.local, append(tt.args, "principal", "list")...)
			checkSide(t, "local", tt.want, outcome{r.code, r.stdout, r.stderr}, false)
		})
	}
}

func tenancyParse(t *testing.T, token string) (uuid.UUID, [32]byte, bool) {
	t.Helper()
	id, secret, ok := tenancy.ParseToken(token)
	if !ok {
		t.Fatalf("a token of the test does not parse")
	}
	return id, secret, ok
}

func tenancyFormat(id uuid.UUID, secret [32]byte) string { return tenancy.FormatToken(id, secret) }

// get reads path under the workspace of w as the holder of token, straight over
// HTTP, and returns the status and the body.
func (w *parityWorld) get(path, token string) (int, string) {
	w.t.Helper()
	w.server.clk.advance(time.Second)
	ctx := postgrestest.Context(w.t)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.server.srv.URL+"/v1/workspaces/"+w.slug+path, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := w.server.srv.Client().Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestIntegrationWhoamiNamesThePrincipalOfTheCredential: the text of 09 §9.6, and with
// --json the bytes GET /me sends, for an agent and for a service.
func TestIntegrationWhoamiNamesThePrincipalOfTheCredential(t *testing.T) {
	t.Parallel()
	w := newParityWorld(t, startParityServer(t), true, false)
	for _, p := range []struct{ handle, kind string }{{"bot", "agent"}, {"svc", "service"}} {
		t.Run(p.handle, func(t *testing.T) {
			cfg := w.remoteConfigOf(p.handle)
			w.server.clk.advance(time.Second)
			text := runCLI(t, cfg, "whoami")
			if want := p.handle + " (" + p.kind + ") in workspace " + w.slug + "\n"; text.code != ExitOK || text.stdout != want || text.stderr != "" {
				t.Errorf("whoami: exit %d, stdout %q, stderr %q; want %q", text.code, text.stdout, text.stderr, want)
			}
			status, body := w.get("/me", w.tokens[p.handle])
			w.server.clk.advance(time.Second)
			asJSON := runCLI(t, cfg, "whoami", "--json")
			if status != http.StatusOK || asJSON.code != ExitOK || asJSON.stdout != body || asJSON.stderr != "" {
				t.Errorf("whoami --json: exit %d, stdout %q, stderr %q; want the bytes GET /me sent (%d): %q", asJSON.code, asJSON.stdout, asJSON.stderr, status, body)
			}
			var me wire.Me
			if err := json.Unmarshal([]byte(asJSON.stdout), &me); err != nil || me.Schema != "cohivela.me.v1" || me.Workspace != w.slug ||
				me.Principal.Handle != p.handle || me.Principal.Kind != p.kind {
				t.Errorf("document = %+v (%v), want cohivela.me.v1 of %s (%s) in %s", me, err, p.handle, p.kind, w.slug)
			}
		})
	}
}

// TestIntegrationWithoutACredentialTheRemoteModeSendsNothing: no COHIVELA_TOKEN is no
// credential, and this version has no stored login, so the person is not logged in,
// exit 6, and no request reaches the server (09 §9.6, Mode and settings).
func TestIntegrationWithoutACredentialTheRemoteModeSendsNothing(t *testing.T) {
	t.Parallel()
	server := startParityServer(t)
	w := newParityWorld(t, server, true, false)
	cfg := w.remoteConfigOf("bot")
	cfg.Token = ""
	for _, args := range [][]string{{"whoami"}, {"principal", "list"}, {"task", "show", uuidLike}, {"decision", "show", "cache/engine"}, {"revalidation", "scan"}} {
		runBoth(t, cfg, side{ExitUnauthenticated, line("unauthenticated", "login.Load (rule=not_logged_in)")}, nil, args...)
	}
	if n := server.requests.Load(); n != 0 {
		t.Errorf("requests that reached the server = %d, want 0", n)
	}
	if n := w.db.conns.Load(); n != 0 {
		t.Errorf("connections made to the database = %d, want 0", n)
	}
}

// TestIntegrationRemoteModeReportsTheRateLimitOfTheServerAndGoesOnAfterIt: a principal
// has bursts of 40 requests (09 §9.7); the 41st in the same second is `unavailable`
// with the server's own rule, exit 1, where local mode has no limit. The clock of the
// server is the test's, so no wait is involved: the limit is lifted by moving it.
func TestIntegrationRemoteModeReportsTheRateLimitOfTheServerAndGoesOnAfterIt(t *testing.T) {
	t.Parallel()
	server := startParityServer(t)
	w := newParityWorld(t, server, true, false)
	cfg := w.remoteConfigOf("bot")
	for i := 1; i <= 40; i++ {
		if r := runCLI(t, cfg, "whoami"); r.code != ExitOK {
			t.Fatalf("request %d of the burst: exit %d, stderr %q, want it admitted", i, r.code, r.stderr)
		}
	}
	runBoth(t, cfg, side{ExitFailure, line("unavailable", "httpapi.limit (rule=rate_limited)")}, nil, "whoami")
	server.clk.advance(time.Second)
	if r := runCLI(t, cfg, "whoami"); r.code != ExitOK || r.stderr != "" {
		t.Errorf("whoami a second later: exit %d, stderr %q, want it admitted again", r.code, r.stderr)
	}
}
