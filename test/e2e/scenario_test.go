// Package e2e drives the M1 scenario (architecture/05-flows.md §5.1) through
// the CLI's Run function against real PostgreSQL, asserting output and exit
// codes (TEST-E2E-05). It skips like every database test when the test URL
// is unset.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

type session struct {
	t         *testing.T
	cfg       config.Config
	workspace string
}

type result struct {
	code           int
	stdout, stderr string
}

// run runs one command line with a deadline (TEST-GEN-09).
func run(cfg config.Config, args ...string) result {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	code := cli.Run(ctx, cfg, args, &out, &errOut)
	return result{code: code, stdout: out.String(), stderr: errOut.String()}
}

// as runs one command line as handle in the session's workspace.
func (s session) as(handle string, args ...string) result {
	s.t.Helper()
	return run(s.cfg, append([]string{"--workspace", s.workspace, "--as", handle}, args...)...)
}

// bootstrap creates the session's workspace with alice as its first human,
// checks all three streams (TEST-E2E-02) and returns the workspace ID.
func (s session) bootstrap() string {
	s.t.Helper()
	r := run(s.cfg, "workspace", "create", s.workspace, "--name", "Scenario", "--first-human", "alice", "--json")
	var doc map[string]any
	if r.code != 0 || r.stderr != "" || json.Unmarshal([]byte(r.stdout), &doc) != nil || doc["schema"] != "cohivela.workspace.v1" || doc["slug"] != s.workspace {
		s.t.Fatalf("workspace create: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	return doc["id"].(string)
}

// ok runs a command that must succeed and returns its stdout.
func (s session) ok(handle string, args ...string) string {
	s.t.Helper()
	r := s.as(handle, args...)
	if r.code != cli.ExitOK {
		s.t.Fatalf("%s %v: exit %d, stderr %q", handle, args, r.code, r.stderr)
	}
	// stderr is empty, or reports only the idempotency key the command generated (TEST-E2E-02).
	if r.stderr != "" && !keyLine.MatchString(r.stderr) {
		s.t.Errorf("%s %v: stderr = %q, want nothing but a generated key", handle, args, r.stderr)
	}
	if r.stdout == "" {
		s.t.Errorf("%s %v: empty stdout", handle, args)
	}
	return r.stdout
}

// doc runs a --json command that must succeed, decodes its one document and
// checks its schema (TEST-E2E-04).
func (s session) doc(schema, handle string, args ...string) map[string]any {
	s.t.Helper()
	var m map[string]any
	out := s.ok(handle, append(args, "--json")...)
	dec := json.NewDecoder(strings.NewReader(out))
	if err := dec.Decode(&m); err != nil || dec.More() {
		s.t.Fatalf("%v: stdout is not one JSON document: %v (%q)", args, err, out)
	}
	if m["schema"] != schema {
		s.t.Fatalf("%v: schema = %v, want %s", args, m["schema"], schema)
	}
	return m
}

var keyLine = regexp.MustCompile(`^idempotency key: [0-9a-f-]{36}\n$`)

// fails runs a command that must fail with exit code want: stderr carries
// the error line (after a generated key, if any), and stdout is empty
// without --json (TEST-E2E-02).
func (s session) fails(want int, handle string, args ...string) result {
	s.t.Helper()
	r := s.as(handle, args...)
	if r.code != want {
		s.t.Fatalf("%s %v: exit %d (stderr %q), want %d", handle, args, r.code, r.stderr, want)
	}
	if !strings.Contains(r.stderr, "cohivela: ") {
		s.t.Errorf("%s %v: stderr = %q, want an error line", handle, args, r.stderr)
	}
	if !slices.Contains(args, "--json") && r.stdout != "" {
		s.t.Errorf("%s %v: stdout = %q, want empty on error", handle, args, r.stdout)
	}
	return r
}

func field(t *testing.T, m map[string]any, path ...string) any {
	t.Helper()
	var v any = m
	for _, p := range path {
		obj, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %v is not an object", path, v)
		}
		v = obj[p]
	}
	return v
}

func TestIntegrationScenarioM1(t *testing.T) {
	t.Parallel()
	cfg := config.Config{DatabaseURL: postgrestest.URL(t)}
	s := session{t: t, cfg: cfg, workspace: uuid.NewString()}

	// Bootstrap: the workspace and its first human, then the agents and a service.
	wsID := s.bootstrap()
	for _, p := range [][2]string{{"agent-a", "agent"}, {"agent-b", "agent"}, {"importer", "service"}} {
		s.ok("alice", "principal", "add", p[0], "--kind", p[1])
	}
	t1 := field(t, s.doc("cohivela.task.v1", "agent-a", "task", "create", "--title", "Reserve IPs", "--objective", "Implement reservation", "--owner", "alice"), "id").(string)
	s.ok("agent-a", "task", "subject", "add", t1, "contract:reserve-ip")

	// 1. Agent A proposes v2-async over v1-sync.
	proposal := []string{"decision", "propose", "contract:reserve-ip", "--title", "Reservation call style", "--context", "Callers reserve IPs",
		"--choose", "v2-async:Asynchronous reservation", "--rationale", "Callers do not block",
		"--alt", "v1-sync:Synchronous reservation:callers time out under load", "--ref", "Load test=https://example.com/load",
		"--expected-latest-revision", "0", "--owner", "alice",
		"--idempotency-key", "propose-1"}
	p1 := s.doc("cohivela.decision.proposed.v1", "agent-a", proposal...)
	hash1 := field(t, p1, "content_hash").(string)
	if field(t, p1, "revision_no") != float64(1) || field(t, p1, "schema") != "cohivela.decision.proposed.v1" {
		t.Fatalf("proposal = %v, want revision 1", p1)
	}
	if again := s.doc("cohivela.decision.proposed.v1", "agent-a", proposal...); field(t, again, "content_hash") != hash1 {
		t.Errorf("retry with the same idempotency key = %v, want the same revision", again)
	}
	s.fails(cli.ExitConflict, "agent-a", "decision", "propose", "contract:reserve-ip", "--title", "T", "--context", "C", "--choose", "x:X",
		"--rationale", "R", "--expected-latest-revision", "0", "--owner", "alice")

	// 2. Only a human accepts, bound to the hash decision show prints.
	if show := s.ok("alice", "decision", "show", "contract:reserve-ip"); !strings.Contains(show, hash1) || !strings.Contains(show, "[proposed]") {
		t.Errorf("decision show = %q, want revision 1 proposed with its hash", show)
	}
	s.fails(cli.ExitForbidden, "agent-a", "decision", "accept", "contract:reserve-ip", "--revision", "1", "--hash", hash1)
	s.fails(cli.ExitConflict, "alice", "decision", "accept", "contract:reserve-ip", "--revision", "1", "--hash", strings.Repeat("0", 63)+"1")
	s.ok("alice", "decision", "accept", "contract:reserve-ip", "--revision", "1", "--hash", hash1)

	// 3. Declare the contract, record version 1 from a file, validate: supported.
	dir := t.TempDir()
	contract := filepath.Join(dir, "reserve-ip.yaml")
	if err := os.WriteFile(contract, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ok("alice", "dependency", "declare", "contract:reserve-ip", "contract:reserve-ip-api")
	// --content-file is the plain SHA-256 that sha256sum prints (golden vector, TEST-UNIT-04).
	if v1 := s.doc("cohivela.dependency.version.v1", "importer", "dependency", "record", "contract:reserve-ip-api", "--label", "v1", "--content-file", contract); v1["content_hash"] != "09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847" {
		t.Errorf("content hash of %q = %v, want sha256sum's value", "version: 1\n", v1["content_hash"])
	}
	s.fails(cli.ExitForbidden, "agent-a", "validation", "record", "contract:reserve-ip", "--revision", "1", "--hash", hash1, "--result", "supported",
		"--checked", "contract:reserve-ip-api=1", "--rationale", "Looks fine")
	s.ok("alice", "validation", "record", "contract:reserve-ip", "--revision", "1", "--hash", hash1, "--result", "supported",
		"--checked", "contract:reserve-ip-api=1", "--rationale", "Checked against v1")

	// 4. Version 2 is recorded; the scan routes one item to the owner.
	if err := os.WriteFile(contract, []byte("version: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ok("importer", "dependency", "record", "contract:reserve-ip-api", "--label", "v2", "--content-file", contract)
	if scan := s.doc("cohivela.revalidation.scan.v1", "importer", "revalidation", "scan"); field(t, scan, "created") != float64(1) {
		t.Errorf("scan = %v, want one item opened", scan)
	}
	if again := s.doc("cohivela.revalidation.scan.v1", "alice", "revalidation", "scan"); field(t, again, "created") != float64(0) {
		t.Errorf("second scan = %v, want no duplicate", again)
	}
	items := s.doc("cohivela.revalidation.items.v1", "alice", "revalidation", "list", "--state", "open")["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("open items = %v, want 1", items)
	}

	// 5. Agent B starts T2 on the same subject and reads the brief.
	t2 := field(t, s.doc("cohivela.task.v1", "agent-b", "task", "create", "--title", "Release IPs", "--objective", "Implement release", "--owner", "alice"), "id").(string)
	s.ok("agent-b", "task", "subject", "add", t2, "contract:reserve-ip")
	s.ok("agent-b", "task", "subject", "add", t2, "storage:leases")
	b := s.doc("cohivela.brief.v1", "agent-b", "brief", t2)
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
	if rejected["option_key"] != "v1-sync" || rejected["reason"] != "callers time out under load" || field(t, rejected, "reason_by", "kind") != "agent" {
		t.Errorf("rejected option = %v, want v1-sync with its reason, written by an agent", rejected)
	}
	if om := b["omissions"].([]any); len(om) != 1 || field(t, om[0].(map[string]any), "reason") != "no_decision_record" {
		t.Errorf("omissions = %v, want storage:leases without a record", om)
	}
	if text := s.ok("agent-b", "brief", t2); !strings.Contains(text, "rejected: v1-sync") || !strings.Contains(text, "needs_revalidation") {
		t.Errorf("brief text = %q", text)
	}

	// 6. Agent B re-proposes v1-sync without acknowledging: stored and flagged.
	p2 := s.doc("cohivela.decision.proposed.v1", "agent-b", "decision", "propose", "contract:reserve-ip", "--title", "Back to sync", "--context", "Simpler",
		"--choose", "v1-sync:Synchronous reservation", "--rationale", "Simpler to operate", "--expected-latest-revision", "1")
	if field(t, p2, "reproposal", "acknowledged") != false || field(t, p2, "reproposal", "matched_revision_no") != float64(1) {
		t.Errorf("revision 2 = %v, want flagged not acknowledged", p2)
	}
	if show := s.ok("alice", "decision", "show", "contract:reserve-ip", "--revision", "2"); !strings.Contains(show, "FLAG (not acknowledged): v1-sync") ||
		!strings.Contains(show, "earlier reason:") || !strings.Contains(show, "| callers time out under load") {
		t.Errorf("decision show for the human = %q, want the flag and the earlier reason", show)
	}

	// 7. Agent B proposes again as a reconsideration; it waits for a human.
	s.fails(cli.ExitConflict, "agent-b", "decision", "propose", "contract:reserve-ip", "--title", "Sync", "--context", "C",
		"--choose", "v1-sync:Sync", "--rationale", "R", "--expected-latest-revision", "1", "--reconsider", "--what-changed", "x")
	p3 := s.doc("cohivela.decision.proposed.v1", "agent-b", "decision", "propose", "contract:reserve-ip", "--title", "Sync with timeouts", "--context", "Callers retry",
		"--choose", "v1-sync:Synchronous reservation", "--rationale", "Timeouts are bounded now", "--expected-latest-revision", "2",
		"--reconsider", "--what-changed", "callers now use a 30 s timeout and retry with backoff")
	if field(t, p3, "reproposal", "acknowledged") != true {
		t.Errorf("revision 3 = %v, want an acknowledged reconsideration", p3)
	}
	view := s.doc("cohivela.decision.v1", "agent-b", "decision", "show", "contract:reserve-ip")
	revs := view["revisions"].([]any)
	statuses := []string{}
	for _, r := range revs {
		statuses = append(statuses, r.(map[string]any)["status"].(string))
	}
	if strings.Join(statuses, ",") != "accepted,bypassed,proposed" || field(t, view, "accepted_revision_no") != float64(1) {
		t.Errorf("statuses = %v (accepted %v), want revision 1 still accepted and 3 waiting", statuses, view["accepted_revision_no"])
	}

	// Credentials for server mode, managed in local mode: only a human issues,
	// links, revokes and disables.
	s.fails(cli.ExitForbidden, "agent-a", "token", "issue", "agent-a", "--label", "self-issued")
	issued := s.doc("cohivela.token.v1", "alice", "token", "issue", "agent-b", "--label", "CI agent", "--expires-in", "30d")
	if issued["secret_shown"] != true || !strings.HasPrefix(issued["secret"].(string), "chv_") || issued["holder_kind"] != "agent" {
		t.Errorf("issued token = %v, want an agent token with its secret shown once", issued)
	}
	if tokens := s.doc("cohivela.tokens.v1", "alice", "token", "list")["tokens"].([]any); len(tokens) != 1 || field(t, tokens[0].(map[string]any), "revocation") != nil {
		t.Errorf("tokens = %v, want the one active token", tokens)
	}
	s.doc("cohivela.identity.v1", "alice", "identity", "link", "alice", "--issuer", "https://idp.example.com", "--subject", "alice-sub")
	s.doc("cohivela.token.revocation.v1", "alice", "token", "revoke", issued["id"].(string))
	s.ok("alice", "principal", "add", "temp", "--kind", "agent")
	if p := s.doc("cohivela.principal.v1", "alice", "principal", "disable", "temp", "--reason", "One-off run"); p["disabled_at"] == nil {
		t.Errorf("disabled principal = %v, want disabled_at set", p)
	}
	s.fails(cli.ExitNotFound, "temp", "principal", "list")

	requireIsolation(t, uuid.MustParse(wsID))
}

// requireIsolation checks row-level security on the data the scenario wrote
// (architecture/09-server-mode.md §9.5): every tenant table has rows in the
// workspace; another workspace sees none of them; a transaction without the
// setting sees none, also on a connection reused after one with the setting;
// and a row for this workspace cannot be written from another.
func requireIsolation(t *testing.T, ws uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	conn, err := pool.Acquire(ctx) // one connection for every step, so the reuse case is real
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	count := func(setting *uuid.UUID, table string) (int, error) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback(ctx) }() // no-op after the commit
		if setting != nil {
			if err := postgres.SetWorkspace(ctx, tx, *setting); err != nil {
				return 0, err
			}
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
			return 0, err
		}
		// Commit, as the services do: a rollback would also undo a setting that leaked to the session.
		return n, tx.Commit(ctx)
	}
	other := uuid.Must(uuid.NewV7())
	// Every table with a workspace_id column, from the catalog, so a new tenant table is covered too.
	rows, err := conn.Query(ctx, `SELECT c.relname FROM pg_class c
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'workspace_id' AND NOT a.attisdropped
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' ORDER BY c.relname`)
	if err != nil {
		t.Fatalf("list tenant tables: %v", err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(tables) < 18 {
		t.Fatalf("tenant tables = %v (%v), want at least the 18 of today", tables, err)
	}
	for _, table := range tables {
		if n, err := count(&ws, table); err != nil || n == 0 {
			t.Errorf("%s in its own workspace = (%d, %v), want rows", table, n, err)
		}
		// Right after a transaction scoped to this very workspace, so a setting that
		// outlived its transaction would show the rows here.
		if n, err := count(nil, table); err != nil || n != 0 {
			t.Errorf("%s without a workspace on a reused connection = (%d, %v), want none and no error", table, n, err)
		}
		if n, err := count(&other, table); err != nil || n != 0 {
			t.Errorf("%s from another workspace = (%d, %v), want none", table, n, err)
		}
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // the insert must fail
	if err := postgres.SetWorkspace(ctx, tx, other); err != nil {
		t.Fatalf("set workspace: %v", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
		VALUES ($1, $2, 'human', 'intruder', 'Intruder', now())`, ws, uuid.Must(uuid.NewV7()))
	postgrestest.RequirePgError(t, err, postgrestest.CodeInsufficientPrivilege, "")
}

// TestIntegrationCLIErrors checks exit codes and the JSON error document.
func TestIntegrationCLIErrors(t *testing.T) {
	t.Parallel()
	cfg := config.Config{DatabaseURL: postgrestest.URL(t)}
	s := session{t: t, cfg: cfg, workspace: uuid.NewString()}
	s.bootstrap()
	r := s.fails(cli.ExitNotFound, "alice", "decision", "show", "storage:none", "--json")
	var doc map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc["schema"] != "cohivela.error.v1" || field(t, doc, "error", "code") != "not_found" {
		t.Errorf("error document = %q (%v), want cohivela.error.v1 not_found", r.stdout, err)
	}
	if !strings.HasPrefix(r.stderr, "cohivela: not_found: ") {
		t.Errorf("stderr = %q", r.stderr)
	}
	s.fails(cli.ExitNotFound, "nobody", "principal", "list")
	s.fails(cli.ExitUsage, "alice", "decision", "accept", "storage:none", "--revision", "1")
	s.fails(cli.ExitUsage, "alice", "decision", "accept", "storage:none", "--revision", "1", "--hash", "xyz")
	s.fails(cli.ExitUsage, "alice", "task", "show")
	if r := run(cfg, "--workspace", s.workspace, "principal", "list"); r.code != cli.ExitUsage || r.stdout != "" ||
		r.stderr != "cohivela: invalid: cli.actor (flag=--as rule=required variable=COHIVELA_ACTOR)\n" {
		t.Errorf("without --as: exit %d, stdout %q, stderr %q, want usage naming COHIVELA_ACTOR", r.code, r.stdout, r.stderr)
	}
	// A generated idempotency key is reported on stderr, before the result.
	if r := s.as("alice", "principal", "add", "agent-z", "--kind", "agent"); r.code != 0 || !keyLine.MatchString(r.stderr) ||
		!strings.HasPrefix(r.stdout, "principal agent-z (agent) added") {
		t.Errorf("principal add: exit %d, stdout %q, stderr %q, want the result and the generated key on stderr", r.code, r.stdout, r.stderr)
	}
	// With --json, an early usage error is an error document too.
	r = run(cfg, "--json", "--as")
	var usage map[string]any
	if r.code != cli.ExitUsage || json.Unmarshal([]byte(r.stdout), &usage) != nil || usage["schema"] != "cohivela.error.v1" || field(t, usage, "error", "code") != "usage" {
		t.Errorf("--json --as: exit %d, stdout %q, want a usage error document", r.code, r.stdout)
	}
}
