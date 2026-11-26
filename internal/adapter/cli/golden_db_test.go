package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The scenario of the golden transcripts that needs the database: every command
// that reaches it, in the order a team would use them, with the successes, the
// replays of a key and the refusals of each kind (see golden_test.go). It runs
// twice, in text and with --json, each in a workspace of its own.

// dbPassword stands for a secret in a connection URL; it must reach no output.
const dbPassword = "canary-golden-pw-31"

// scenario is one run of the golden commands.
type scenario struct {
	t      *testing.T
	cfg    config.Config
	asJSON bool
	slug   string
	n      *normalizer
	blocks []string
}

// do runs a command line as it is and records its transcript.
func (s *scenario) do(name string, cfg config.Config, args ...string) cliResult {
	s.t.Helper()
	if s.asJSON {
		args = append(args, "--json")
	}
	r := runCLI(s.t, cfg, args...)
	s.blocks = append(s.blocks, s.n.block(name, args, r))
	return r
}

// as runs a command of the scenario's workspace as handle.
func (s *scenario) as(name, handle string, args ...string) cliResult {
	s.t.Helper()
	return s.do(name, s.cfg, append([]string{"--workspace", s.slug, "--as", handle}, args...)...)
}

// first returns the first match of re in the stdout of r.
func (s *scenario) first(r cliResult, re *regexp.Regexp, what string) string {
	s.t.Helper()
	m := re.FindString(r.stdout)
	if m == "" {
		s.t.Fatalf("no %s in the output of the last command: %q (exit %d, stderr %q)", what, r.stdout, r.code, r.stderr)
	}
	return m
}

// wantTime asserts, with --json, that the document in the stdout of r holds field as
// the instant want. The goldens replace every time by a word, so they cannot tell a
// time that was honored from one that was not; this can.
func (s *scenario) wantTime(r cliResult, field string, want time.Time) {
	s.t.Helper()
	if !s.asJSON {
		return
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		s.t.Fatalf("stdout %q is no JSON document: %v", r.stdout, err)
	}
	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(strings.Trim(jsonString(doc[field]), `"`)))
	if err != nil || !got.Equal(want) {
		s.t.Errorf("%s = %v (%v), want %v", field, doc[field], err, want)
	}
}

// wantLifetime asserts, with --json, that a token document expires lifetime after it
// was created, give or take a minute.
func (s *scenario) wantLifetime(r cliResult, lifetime time.Duration) {
	s.t.Helper()
	if !s.asJSON {
		return
	}
	var doc struct {
		CreatedAt time.Time `json:"created_at"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		s.t.Fatalf("stdout %q is no JSON document: %v", r.stdout, err)
	}
	if d := doc.ExpiresAt.Sub(doc.CreatedAt) - lifetime; d < -time.Minute || d > time.Minute {
		s.t.Errorf("token lives %v, want %v", doc.ExpiresAt.Sub(doc.CreatedAt), lifetime)
	}
}

func jsonString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func (s *scenario) id(r cliResult) string   { s.t.Helper(); return s.first(r, reUUID, "ID") }
func (s *scenario) hash(r cliResult) string { s.t.Helper(); return s.first(r, reHash, "hash") }

// hostile text: a CSI sequence, a newline and a tab, characters that reorder or hide
// text, markup characters and non-ASCII text.
const (
	hostileTitle   = "Hostile \x1b[31mred\x1b[0m <b>&amp;</b>\tTab \u202Egnp.exe é 日本"
	hostileLong    = "Line one\nLine two​ with a zero-width space\r\nforged: [by human 00000000-0000-0000-0000-000000000000]"
	hostileSummary = "Summary \u2066isolate\u2069 <script>&"
)

func (s *scenario) run() {
	t := s.t
	dir := t.TempDir()
	s.n = newNormalizer(dir)
	s.slug = uuid.NewString()
	other := uuid.NewString()
	subject := "sub-" + uuid.NewString()
	version2 := filepath.Join(dir, "contract-v2.txt")
	if err := os.WriteFile(version2, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The workspace and its first human.
	s.do("workspace create with an identity", s.cfg, "workspace", "create", s.slug, "--name", "Golden <Workspace> & Co", "--first-human", "alice",
		"--first-human-name", "Alice <A&B>", "--first-human-issuer", goldenIssuer, "--first-human-subject", subject)
	s.do("workspace create again is a conflict", s.cfg, "workspace", "create", s.slug, "--name", "Again", "--first-human", "alice")
	s.do("workspace create without an identity", s.cfg, "workspace", "create", other, "--name", "Plain", "--first-human", "zed")
	s.do("workspace create with a slug that is not allowed", s.cfg, "workspace", "create", "Bad Slug", "--name", "N", "--first-human", "zed")
	s.do("workspace create with a handle that is not allowed", s.cfg, "workspace", "create", uuid.NewString(), "--name", "N", "--first-human", "Bad Handle")

	// Principals.
	s.as("principal add an agent with a generated key", "alice", "principal", "add", "bot", "--kind", "agent", "--name", "Build Bot <b>", "--idempotency-key", "k-add-bot")
	s.as("principal add replayed with its key", "alice", "principal", "add", "bot", "--kind", "agent", "--name", "Build Bot <b>", "--idempotency-key", "k-add-bot")
	s.as("principal add with its key and another kind", "alice", "principal", "add", "bot", "--kind", "service", "--idempotency-key", "k-add-bot")
	s.as("principal add of a taken handle", "alice", "principal", "add", "bot", "--kind", "agent")
	s.as("principal add a service", "alice", "principal", "add", "svc", "--kind", "service")
	s.as("principal add a human", "alice", "principal", "add", "bob", "--kind", "human", "--name", "Bob")
	s.as("principal add another human", "alice", "principal", "add", "carol", "--kind", "human")
	s.as("principal add with a handle that is not allowed", "alice", "principal", "add", "Bad Handle", "--kind", "agent")
	s.as("principal add with a kind that does not exist", "alice", "principal", "add", "robot", "--kind", "robot")
	s.as("principal add by an agent is forbidden", "bot", "principal", "add", "evil", "--kind", "agent")
	s.as("an actor that does not exist", "ghost", "principal", "list")
	s.do("a workspace that does not exist", s.cfg, "--workspace", "nope-"+uuid.NewString(), "--as", "alice", "principal", "list")
	s.as("principal list by a human", "alice", "principal", "list")
	s.as("principal disable", "alice", "principal", "disable", "bob", "--reason", "left <the> team", "--idempotency-key", "k-disable-bob")
	s.as("principal disable replayed", "alice", "principal", "disable", "bob", "--reason", "left <the> team", "--idempotency-key", "k-disable-bob")
	s.as("principal disable of a principal that does not exist", "alice", "principal", "disable", "ghost", "--reason", "r")
	s.as("principal disable by an agent is forbidden", "bot", "principal", "disable", "carol", "--reason", "r")
	s.as("a disabled actor", "bob", "principal", "list")
	s.as("principal list shows who is disabled", "bot", "principal", "list")

	// Identities.
	carolSub := "carol-" + uuid.NewString()
	s.as("identity link", "alice", "identity", "link", "carol", "--issuer", goldenIssuer, "--subject", carolSub, "--idempotency-key", "k-link-carol")
	s.as("identity link replayed", "alice", "identity", "link", "carol", "--issuer", goldenIssuer, "--subject", carolSub, "--idempotency-key", "k-link-carol")
	s.as("identity link of an identity that is taken", "alice", "identity", "link", "alice", "--issuer", goldenIssuer, "--subject", carolSub)
	s.as("identity link of an identity to a disabled principal", "alice", "identity", "link", "bob", "--issuer", goldenIssuer, "--subject", "bob-"+uuid.NewString())
	s.as("identity link of a principal that does not exist", "alice", "identity", "link", "ghost", "--issuer", goldenIssuer, "--subject", "x")
	s.as("identity link with an issuer that is not a URL", "alice", "identity", "link", "carol", "--issuer", "not a url", "--subject", "x")
	s.as("identity link by an agent is forbidden", "bot", "identity", "link", "carol", "--issuer", goldenIssuer, "--subject", "y")

	// Tokens.
	issued := s.as("token issue", "alice", "token", "issue", "bot", "--label", "ci <token> & more", "--expires-in", "30d", "--idempotency-key", "k-token-1")
	botToken := s.id(issued)
	s.wantLifetime(issued, 30*24*time.Hour)
	s.wantLifetime(s.as("token issue replayed, the secret is not shown again", "alice", "token", "issue", "bot", "--label", "ci <token> & more", "--expires-in", "30d", "--idempotency-key", "k-token-1"), 30*24*time.Hour)
	s.wantLifetime(s.as("token issue for a service with the default lifetime", "alice", "token", "issue", "svc", "--label", "svc-token"), 90*24*time.Hour)
	s.wantLifetime(s.as("token issue with a lifetime in hours", "alice", "token", "issue", "svc", "--label", "short", "--expires-in", "720h"), 30*24*time.Hour)
	s.as("token issue with a lifetime below a day", "alice", "token", "issue", "svc", "--label", "tiny", "--expires-in", "1h")
	s.wantLifetime(s.as("token issue with an empty lifetime", "alice", "token", "issue", "svc", "--label", "empty", "--expires-in", ""), 90*24*time.Hour)
	s.as("token issue for a human", "alice", "token", "issue", "carol", "--label", "human")
	s.as("token issue for a principal that does not exist", "alice", "token", "issue", "ghost", "--label", "l")
	s.as("token issue by an agent is forbidden", "bot", "token", "issue", "svc", "--label", "l")
	s.as("token list", "alice", "token", "list")
	s.as("token list by an agent", "bot", "token", "list")
	s.as("token revoke", "alice", "token", "revoke", botToken)
	s.as("token revoke again", "alice", "token", "revoke", botToken)
	s.as("token revoke of a token that does not exist", "alice", "token", "revoke", uuid.NewString())
	s.as("token revoke by an agent is forbidden", "bot", "token", "revoke", botToken)
	s.as("token list shows the revocation", "alice", "token", "list")

	// Tasks.
	task1 := s.id(s.as("task create", "bot", "task", "create", "--title", "Reserve IPs", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1"))
	s.as("task create replayed", "bot", "task", "create", "--title", "Reserve IPs", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1")
	s.as("task create with another body for the same key", "bot", "task", "create", "--title", "Other", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1")
	taskHostile := s.id(s.as("task create with hostile text", "alice", "task", "create", "--title", hostileTitle, "--objective", hostileLong,
		"--owner", "alice", "--assignee", "carol", "--kind", "research", "--idempotency-key", "task-hostile"))
	s.as("task create with a generated key", "alice", "task", "create", "--title", "Generated", "--objective", "o", "--owner", "alice", "--kind", "operations")
	s.as("task create with a kind that does not exist", "alice", "task", "create", "--title", "t", "--objective", "o", "--owner", "alice", "--kind", "bogus")
	s.as("task create with an empty kind", "alice", "task", "create", "--title", "t", "--objective", "o", "--owner", "alice", "--kind", "")
	s.as("task create with an owner that does not exist", "alice", "task", "create", "--title", "t", "--objective", "o", "--owner", "ghost")
	s.as("task create with an assignee that does not exist", "alice", "task", "create", "--title", "t", "--objective", "o", "--owner", "alice", "--assignee", "ghost")
	s.as("task show", "bot", "task", "show", task1)
	s.as("task show with hostile text", "bot", "task", "show", taskHostile)
	s.as("task show of a task that does not exist", "bot", "task", "show", uuid.NewString())
	s.as("task move", "bot", "task", "move", task1, "ready", "--expected-revision", "1")
	s.as("task move with a stale revision", "bot", "task", "move", task1, "in_progress", "--expected-revision", "1")
	s.as("task move to a state that does not exist", "bot", "task", "move", task1, "limbo", "--expected-revision", "2")
	s.as("task move along an edge that does not exist", "alice", "task", "move", task1, "done", "--expected-revision", "2")
	s.as("task move along an edge that does not exist by an agent", "bot", "task", "move", task1, "done", "--expected-revision", "2")
	s.as("task move to in progress", "bot", "task", "move", task1, "in_progress", "--expected-revision", "2")
	s.as("task move to in review", "bot", "task", "move", task1, "in_review", "--expected-revision", "3")
	s.as("task move to done by an agent is forbidden", "bot", "task", "move", task1, "done", "--expected-revision", "4")
	s.as("task move to blocked without a reason", "bot", "task", "move", taskHostile, "blocked", "--expected-revision", "1")
	s.as("task move of the hostile task to ready", "alice", "task", "move", taskHostile, "ready", "--expected-revision", "1")
	s.as("task move to blocked with a hostile reason", "alice", "task", "move", taskHostile, "blocked", "--expected-revision", "2", "--reason", hostileLong)
	s.as("task move of a task that does not exist", "alice", "task", "move", uuid.NewString(), "ready", "--expected-revision", "1")
	s.as("task move with a revision of zero", "alice", "task", "move", taskHostile, "blocked", "--expected-revision", "0", "--reason", "r")
	s.as("task show after the moves", "bot", "task", "show", task1)

	// Decisions: a subject that is accepted, then proposed again.
	proposeCache := []string{"decision", "propose", "cache/engine", "--title", "Cache engine", "--context", "Which cache? <fast> & cheap",
		"--choose", "redis:Use Redis: fast & <simple>", "--rationale", "Latency & simplicity", "--alt", "memcached:Use Memcached:no persistence: restarts lose data",
		"--alt", "none:No cache:too slow", "--ref", "Bench=https://example.com/bench?a=b&c=d", "--expected-latest-revision", "0", "--owner", "alice",
		"--idempotency-key", "propose-1"}
	p1 := s.as("decision propose", "bot", proposeCache...)
	hashCache1 := s.hash(p1)
	s.as("decision propose replayed", "bot", proposeCache...)
	s.as("decision propose with a stale expected revision", "bot", "decision", "propose", "cache/engine", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice")
	s.as("decision propose with another body for the same key", "bot", "decision", "propose", "cache/engine", "--title", "Changed", "--context", "C",
		"--choose", "x:X", "--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", "propose-1")
	s.as("decision propose with an owner that does not exist", "bot", "decision", "propose", "other/subject", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "ghost")
	s.as("decision propose by an actor that does not exist", "ghost", "decision", "propose", "other/subject", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0")
	s.as("decision propose of a first revision without an owner", "bot", "decision", "propose", "other/subject", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0")
	s.as("decision propose with a subject that is not allowed", "bot", "decision", "propose", "Bad Subject", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice")
	s.as("decision propose with an option key that is not allowed", "bot", "decision", "propose", "other/subject", "--title", "T", "--context", "C", "--choose", "!!!:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice")
	s.as("decision propose with a reconsideration and no change", "bot", "decision", "propose", "other/subject", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice", "--reconsider")
	s.as("decision show", "bot", "decision", "show", "cache/engine")
	s.as("decision show of one revision", "bot", "decision", "show", "cache/engine", "--revision", "1")
	s.as("decision show of a revision that does not exist", "bot", "decision", "show", "cache/engine", "--revision", "7")
	s.as("decision show of a negative revision", "bot", "decision", "show", "cache/engine", "--revision", "-1")
	s.as("decision show of a huge revision", "bot", "decision", "show", "cache/engine", "--revision", "9999999999")
	s.as("decision show of a subject that does not exist", "bot", "decision", "show", "nothing/here")
	s.as("decision accept by an agent is forbidden", "bot", "decision", "accept", "cache/engine", "--revision", "1", "--hash", hashCache1)
	s.as("decision accept with another hash", "alice", "decision", "accept", "cache/engine", "--revision", "1", "--hash", hash64)
	s.as("decision accept of a revision that does not exist", "alice", "decision", "accept", "cache/engine", "--revision", "9", "--hash", hashCache1)
	s.as("decision accept of a subject that does not exist", "alice", "decision", "accept", "nothing/here", "--revision", "1", "--hash", hashCache1)
	s.as("decision accept with an upper case hash", "alice", "decision", "accept", "cache/engine", "--revision", "1", "--hash", strings.ToUpper(hashCache1),
		"--reason", "Agreed <with> the benchmark", "--idempotency-key", "accept-1")
	s.as("decision accept replayed", "alice", "decision", "accept", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--reason", "Agreed <with> the benchmark", "--idempotency-key", "accept-1")
	s.as("decision accept again", "alice", "decision", "accept", "cache/engine", "--revision", "1", "--hash", hashCache1)
	s.as("decision reject of an accepted revision", "alice", "decision", "reject", "cache/engine", "--revision", "1", "--hash", hashCache1, "--reason", "r")

	// A rejected option is proposed again, without and with acknowledging it.
	s.as("decision propose of a rejected option", "bot", "decision", "propose", "cache/engine", "--title", "Cache engine, again", "--context", "Again",
		"--choose", "memcached:Memcached after all", "--rationale", "Cheaper", "--expected-latest-revision", "1", "--idempotency-key", "propose-2")
	hashCache2 := s.hash(s.as("decision show of the flagged revision", "bot", "decision", "show", "cache/engine", "--revision", "2"))
	s.as("decision reject of the flagged revision", "alice", "decision", "reject", "cache/engine", "--revision", "2", "--hash", hashCache2,
		"--reason", "No: restarts lose data <still>", "--idempotency-key", "reject-2")
	s.as("decision reject replayed", "alice", "decision", "reject", "cache/engine", "--revision", "2", "--hash", hashCache2,
		"--reason", "No: restarts lose data <still>", "--idempotency-key", "reject-2")
	s.as("decision reject by an agent is forbidden", "bot", "decision", "reject", "cache/engine", "--revision", "2", "--hash", hashCache2, "--reason", "r")
	s.as("decision propose of a rejected option with a reconsideration", "bot", "decision", "propose", "cache/engine", "--title", "Cache engine, reconsidered",
		"--context", "Reconsidered", "--choose", "memcached:Memcached with persistence", "--rationale", "Now persistent", "--expected-latest-revision", "2",
		"--reconsider", "--what-changed", "A persistent build exists", "--idempotency-key", "propose-3")
	s.as("decision show of the whole history", "bot", "decision", "show", "cache/engine")
	s.as("decision show of the reconsidering revision", "alice", "decision", "show", "cache/engine", "--revision", "3")

	// A second subject, accepted, with a flagged revision pending.
	proposeQueue := []string{"decision", "propose", "queue/broker", "--title", "Queue broker", "--context", "Which broker?", "--choose", "nats:NATS",
		"--rationale", "Small", "--alt", "sqs:SQS:vendor lock-in", "--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", "propose-q1"}
	hashQueue1 := s.hash(s.as("decision propose of a second subject", "bot", proposeQueue...))
	s.as("decision accept of the second subject", "alice", "decision", "accept", "queue/broker", "--revision", "1", "--hash", hashQueue1)
	s.as("decision propose of the second subject, flagged", "bot", "decision", "propose", "queue/broker", "--title", "Queue broker, again", "--context", "Again",
		"--choose", "sqs:SQS", "--rationale", "Managed", "--expected-latest-revision", "1", "--idempotency-key", "propose-q2")

	// A subject whose text is hostile.
	proposeHostile := []string{"decision", "propose", "hostile/subject", "--title", hostileTitle, "--context", hostileLong, "--choose", "evil:" + hostileSummary,
		"--rationale", hostileLong, "--alt", "other:" + hostileSummary + ":" + hostileLong, "--ref", "Label \x1b[2J=https://example.com/?q=<x>&y=\u202E",
		"--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", "propose-h1"}
	hashHostile := s.hash(s.as("decision propose with hostile text", "bot", proposeHostile...))
	s.as("decision accept with a hostile reason", "alice", "decision", "accept", "hostile/subject", "--revision", "1", "--hash", hashHostile, "--reason", hostileLong)
	s.as("decision show with hostile text", "alice", "decision", "show", "hostile/subject")

	// Task subjects.
	s.as("task subject add", "bot", "task", "subject", "add", task1, "cache/engine", "--idempotency-key", "sub-1")
	s.as("task subject add replayed", "bot", "task", "subject", "add", task1, "cache/engine", "--idempotency-key", "sub-1")
	s.as("task subject add with a generated key", "bot", "task", "subject", "add", task1, "queue/broker")
	s.as("task subject add of a subject without a record", "bot", "task", "subject", "add", task1, "no/record")
	s.as("task subject add with a subject that is not allowed", "bot", "task", "subject", "add", task1, "Bad Subject")
	s.as("task subject add to a task that does not exist", "bot", "task", "subject", "add", uuid.NewString(), "cache/engine")
	s.as("task subject add with hostile text", "bot", "task", "subject", "add", taskHostile, "hostile/subject")

	// Dependencies and validations.
	s.as("dependency declare", "alice", "dependency", "declare", "cache/engine", "contract:cache-api", "--idempotency-key", "dep-1")
	s.as("dependency declare replayed", "alice", "dependency", "declare", "cache/engine", "contract:cache-api", "--idempotency-key", "dep-1")
	s.as("dependency declare on a subject that does not exist", "alice", "dependency", "declare", "nothing/here", "contract:cache-api")
	s.as("dependency declare with a key that is not allowed", "alice", "dependency", "declare", "cache/engine", "Bad Key")
	s.as("dependency declare by an agent is forbidden", "bot", "dependency", "declare", "cache/engine", "contract:other")
	s.as("dependency record", "svc", "dependency", "record", "contract:cache-api", "--label", "v1 <first>", "--hash", hash64, "--idempotency-key", "ver-1")
	s.as("dependency record replayed", "svc", "dependency", "record", "contract:cache-api", "--label", "v1 <first>", "--hash", hash64, "--idempotency-key", "ver-1")
	s.as("dependency record with a source that is not allowed", "svc", "dependency", "record", "contract:cache-api", "--label", "v", "--hash", hash64, "--source", "bogus")
	s.as("validation record of a revision that is not accepted", "alice", "validation", "record", "cache/engine", "--revision", "3", "--hash", hashCache1,
		"--result", "supported", "--checked", "contract:cache-api=1", "--rationale", "r")
	s.as("validation record with another hash", "alice", "validation", "record", "cache/engine", "--revision", "1", "--hash", hash64,
		"--result", "supported", "--checked", "contract:cache-api=1", "--rationale", "r")
	s.as("validation record without the declared dependency", "alice", "validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--result", "supported", "--rationale", "r")
	s.as("validation record of a version that does not exist", "alice", "validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--result", "supported", "--checked", "contract:cache-api=5", "--rationale", "r")
	s.as("validation record with a result that does not exist", "alice", "validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--result", "maybe", "--checked", "contract:cache-api=1", "--rationale", "r")
	s.as("validation record by an agent is forbidden", "bot", "validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--result", "supported", "--checked", "contract:cache-api=1", "--rationale", "r")
	validate := []string{"validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1, "--result", "supported",
		"--checked", "contract:cache-api=1", "--rationale", "Checked <against> v1", "--idempotency-key", "val-1"}
	s.as("validation record", "alice", validate...)
	s.as("validation record replayed", "alice", validate...)
	s.as("brief with a supported dependency", "bot", "brief", task1)
	s.as("dependency record with an observed time in the future", "svc", "dependency", "record", "contract:cache-api", "--label", "v4", "--hash", strings.Repeat("ef", 32),
		"--observed-at", "2999-01-01T00:00:00Z")
	s.as("dependency record with a blank label", "svc", "dependency", "record", "contract:cache-api", "--label", " ", "--hash", strings.Repeat("12", 32))
	s.as("dependency record from a file", "svc", "dependency", "record", "contract:cache-api", "--label", "v2", "--content-file", version2, "--source", "fixture")
	s.wantTime(s.as("dependency record with an observed time", "svc", "dependency", "record", "contract:cache-api", "--label", "v3", "--hash", strings.Repeat("cd", 32),
		"--observed-at", "2026-01-02T03:04:05.123456+07:00"), "observed_at", time.Date(2026, 1, 1, 20, 4, 5, 123456000, time.UTC))
	s.as("revalidation list before a scan", "alice", "revalidation", "list")
	s.as("revalidation scan", "svc", "revalidation", "scan")
	s.as("revalidation scan again", "alice", "revalidation", "scan")
	s.as("revalidation list", "alice", "revalidation", "list")
	s.as("revalidation list of open items", "alice", "revalidation", "list", "--state", "open")
	s.as("revalidation list of resolved items", "alice", "revalidation", "list", "--state", "resolved")
	s.as("revalidation list with an empty state", "alice", "revalidation", "list", "--state", "")
	s.as("revalidation list with a state that does not exist", "alice", "revalidation", "list", "--state", "bogus")
	s.as("brief with a dependency that needs revalidation", "bot", "brief", task1)
	s.as("validation record of the latest versions", "alice", "validation", "record", "cache/engine", "--revision", "1", "--hash", hashCache1,
		"--result", "uncertain", "--checked", "contract:cache-api=5", "--rationale", "Checked again", "--idempotency-key", "val-2")
	s.as("revalidation scan resolves the item", "alice", "revalidation", "scan")
	s.as("revalidation list of resolved items after the scan", "alice", "revalidation", "list", "--state", "resolved")

	// Briefs.
	s.as("brief", "bot", "brief", task1)
	s.as("brief by a human", "alice", "brief", task1)
	s.as("brief with hostile text", "bot", "brief", taskHostile)
	s.as("brief of a task that does not exist", "bot", "brief", uuid.NewString())

	// The operator's commands.
	s.do("doctor", s.cfg, "doctor")
	s.do("migrate up", config.Config{MigrateDatabaseURL: postgrestest.OwnerURL(t)}, "migrate", "up")
	s.migrateStatus(config.Config{MigrateDatabaseURL: postgrestest.OwnerURL(t)})

	// A database that cannot be reached, and a URL that cannot be read; the password is in neither answer.
	closed := "postgres://cohivela_app:" + dbPassword + "@" + postgrestest.ClosedAddr(t) + "/cohivela?sslmode=disable"
	for _, c := range []struct {
		name string
		cfg  config.Config
		args []string
	}{
		{"doctor with a database that is not there", config.Config{DatabaseURL: closed}, []string{"doctor"}},
		{"a command with a database that is not there", config.Config{DatabaseURL: closed}, []string{"--workspace", s.slug, "--as", "alice", "principal", "list"}},
		{"a keyed command with a database that is not there", config.Config{DatabaseURL: closed}, []string{"--workspace", s.slug, "--as", "alice", "principal", "add", "x", "--kind", "agent"}},
		{"migrate up with a database that is not there", config.Config{MigrateDatabaseURL: closed}, []string{"migrate", "up"}},
		{"migrate status with a database that is not there", config.Config{MigrateDatabaseURL: closed}, []string{"migrate", "status"}},
		{"workspace create with a database that is not there", config.Config{DatabaseURL: closed}, []string{"workspace", "create", "x", "--name", "N", "--first-human", "h"}},
		{"doctor with a URL that cannot be read", config.Config{DatabaseURL: "postgres://u:" + dbPassword + "@host:notaport/db"}, []string{"doctor"}},
		{"a command with a URL that cannot be read", config.Config{DatabaseURL: "postgres://u:" + dbPassword + "@host:notaport/db"}, []string{"--workspace", "w", "--as", "a", "task", "show", uuidLike}},
	} {
		r := s.do(c.name, c.cfg, c.args...)
		if strings.Contains(r.stdout, dbPassword) || strings.Contains(r.stderr, dbPassword) {
			t.Errorf("%s: the password of the URL is in the output: %q %q", c.name, r.stdout, r.stderr)
		}
	}
}

// migrateStatus records `migrate status` with the names and times of the
// migrations replaced and equal lines collapsed, so that a new migration does not
// change the golden.
func (s *scenario) migrateStatus(cfg config.Config) {
	s.t.Helper()
	args := []string{"migrate", "status"}
	if s.asJSON {
		args = append(args, "--json")
	}
	r := runCLI(s.t, cfg, args...)
	var lines []string
	for _, l := range strings.SplitAfter(r.stdout, "\n") {
		l = regexp.MustCompile(`^(applied|pending)  \S+`).ReplaceAllString(l, "$1  <migration>")
		if len(lines) == 0 || lines[len(lines)-1] != l {
			lines = append(lines, l)
		}
	}
	r.stdout = strings.Join(lines, "")
	s.blocks = append(s.blocks, s.n.block("migrate status, migrations collapsed", args, r))
}

func TestIntegrationGoldenScenario(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct {
		file   string
		asJSON bool
	}{{"scenario.text.golden", false}, {"scenario.json.golden", true}} {
		t.Run(mode.file, func(t *testing.T) {
			t.Parallel()
			s := &scenario{t: t, cfg: config.Config{DatabaseURL: postgrestest.URL(t), OIDCIssuer: goldenIssuer}, asJSON: mode.asJSON}
			s.run()
			checkGolden(t, mode.file, s.blocks)
		})
	}
}
