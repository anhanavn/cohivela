package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The M1 scenario (architecture/05-flows.md §5.1) in the CLI's remote mode
// (architecture/09-server-mode.md §9.6), with agent tokens. Every step an agent or
// a service takes runs through cli.Run with the three settings an agent's
// environment has, COHIVELA_SERVER_URL, COHIVELA_TOKEN and COHIVELA_WORKSPACE, against
// the HTTP server on a real TCP listener on 127.0.0.1, in the wrapper `serve` runs
// its handler in (httpapi.Server: its timeouts, its header cap, its shutdown), over
// the real database. In this test the steps only a person may take go straight over
// HTTP, with ID tokens of the fake issuer: the accept of a revision, the declaration
// of a dependency, the validation, and the setup of agents and their tokens. The
// scenario in which people take those steps through the CLI, logged in with
// `cohivela login`, is in remote_people_scenario_test.go.
//
// The tests enforce, of TEST-E2E-10, that a command with a remote mode (brief)
// prints the same text and the same --json document in local mode and in remote
// mode against a real handler and database, after IDs, hashes and times are
// replaced; the rest of it, the table of differences command by command, is in the
// CLI adapter's own tests.

// onLoopback serves h on a real listener on 127.0.0.1 with the production server
// wrapper, and stops it, waiting for it, when the test ends.
func onLoopback(t *testing.T, h http.Handler, logger *slog.Logger) (string, *http.Client) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// The goroutine ends when stop is called, and the cleanup waits for it.
	go func() { done <- httpapi.NewServer(h, nil, logger).Serve(ctx, ln) }()
	transport := &http.Transport{} // no proxy: the address is loopback
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		stop()
		if err := <-done; err != nil {
			t.Errorf("the server ended with an error: %v", err)
		}
	})
	return "http://" + ln.Addr().String(), &http.Client{Transport: transport}
}

// newListenedWorld is newWorld on a real listener.
func newListenedWorld(t *testing.T) *httpWorld {
	t.Helper()
	return newWorld(t, onLoopback)
}

// remoteCLI runs commands as the holders of agent and service tokens would, in
// remote mode. Its settings name a database that nothing listens on, which the
// remote mode must ignore: a command that opened a connection would fail.
type remoteCLI struct {
	t       *testing.T
	w       *httpWorld
	noDB    string
	secrets []string          // each token and its secret part, which no stream may hold
	mask    *strings.Replacer // hides them in a message of the test
	mu      sync.Mutex
	printed []printed
}

// printed is what a command wrote, kept to check at the end that no token is in it.
type printed struct{ command, stdout, stderr string }

func newRemoteCLI(t *testing.T, w *httpWorld, holders ...enrolled) *remoteCLI {
	t.Helper()
	r := &remoteCLI{t: t, w: w, noDB: "postgres://nobody@" + postgrestest.ClosedAddr(t) + "/none"}
	var pairs []string
	for _, h := range holders {
		secret := h.token[strings.LastIndex(h.token, "_")+1:]
		r.secrets = append(r.secrets, h.token, secret)
		pairs = append(pairs, h.token, "<token of "+h.handle+">", secret, "<secret of "+h.handle+">")
	}
	r.mask = strings.NewReplacer(pairs...)
	t.Cleanup(r.requireNoSecretPrinted)
	return r
}

// requireNoSecretPrinted fails when a token's secret, in whole or in part, is in
// anything a command wrote or in the server's log.
func (r *remoteCLI) requireNoSecretPrinted() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.secrets {
		for _, p := range r.printed {
			if strings.Contains(p.stdout, s) || strings.Contains(p.stderr, s) {
				r.t.Errorf("the output of %q holds the secret of a token", p.command)
			}
		}
		if strings.Contains(r.w.logs.String(), s) {
			r.t.Errorf("the server's log holds the secret of a token")
		}
	}
}

func (r *remoteCLI) errorf(format string, a ...any) {
	r.t.Helper()
	r.t.Errorf("%s", r.mask.Replace(fmt.Sprintf(format, a...)))
}

func (r *remoteCLI) fatalf(format string, a ...any) {
	r.t.Helper()
	r.t.Fatalf("%s", r.mask.Replace(fmt.Sprintf(format, a...)))
}

// cfg is the environment of the holder of token.
func (r *remoteCLI) cfg(token string) config.Config {
	return config.Config{ServerURL: r.w.base, Token: token, Workspace: r.w.slug, DatabaseURL: r.noDB}
}

func (r *remoteCLI) record(args []string, res result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.printed = append(r.printed, printed{command: strings.Join(args, " "), stdout: res.stdout, stderr: res.stderr})
}

// run runs one command as the holder of token, after the server's clock has moved
// on a second so that its rate limits refill and never decide a test.
func (r *remoteCLI) run(token string, args ...string) result {
	r.t.Helper()
	r.w.clk.advance(time.Second)
	res := run(r.cfg(token), args...)
	r.record(args, res)
	return res
}

// decode returns the one JSON document of stdout.
func (r *remoteCLI) decode(args []string, stdout string) map[string]any {
	r.t.Helper()
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(&m); err != nil || dec.More() {
		r.fatalf("%v: stdout %q is not one JSON document: %v", args, stdout, err)
	}
	return m
}

// doc runs a command with --json that must succeed with nothing on stderr (a
// command given its key reports none), and returns stdout and the one document in
// it, whose schema it checks (TEST-E2E-02, TEST-E2E-04).
func (r *remoteCLI) doc(token, schema string, args ...string) (string, map[string]any) {
	r.t.Helper()
	res := r.run(token, slices.Concat(args, []string{"--json"})...)
	if res.code != cli.ExitOK || res.stderr != "" {
		r.fatalf("%v: exit %d, stderr %q, want 0 and nothing on stderr", args, res.code, res.stderr)
	}
	m := r.decode(args, res.stdout)
	if m["schema"] != schema {
		r.fatalf("%v: schema = %v, want %s", args, m["schema"], schema)
	}
	return res.stdout, m
}

// text runs a command in text mode that must succeed with nothing on stderr, and
// returns its stdout.
func (r *remoteCLI) text(token string, args ...string) string {
	r.t.Helper()
	res := r.run(token, args...)
	if res.code != cli.ExitOK || res.stderr != "" || res.stdout == "" {
		r.fatalf("%v: exit %d, stdout %q, stderr %q, want 0, a result and nothing on stderr", args, res.code, res.stdout, res.stderr)
	}
	return res.stdout
}

// fails runs a command that must be refused, in text and with --json, and checks
// both (TEST-E2E-02, TEST-E2E-03, TEST-E2E-04): the exit code, the one line
// "cohivela: <code>: <message>" on stderr and nothing on stdout in text mode, and
// with --json the same line, the same exit code and the error document, whose code
// and details it asserts. It returns the document.
func (r *remoteCLI) fails(token string, exit int, code string, details map[string]string, args ...string) errorDoc {
	r.t.Helper()
	asText := r.run(token, args...)
	asJSON := r.run(token, slices.Concat(args, []string{"--json"})...)
	var doc errorDoc
	if err := json.Unmarshal([]byte(asJSON.stdout), &doc); err != nil {
		r.fatalf("%v --json: stdout %q is not an error document: %v (exit %d, stderr %q)", args, asJSON.stdout, err, asJSON.code, asJSON.stderr)
	}
	line := "cohivela: " + code + ": " + doc.Error.Message + "\n"
	if asJSON.code != exit || asJSON.stderr != line || doc.Schema != "cohivela.error.v1" || doc.Error.Code != code {
		r.errorf("%v --json: exit %d, stderr %q, document %+v; want exit %d, stderr %q and the error %s", args, asJSON.code, asJSON.stderr, doc, exit, line, code)
	}
	if asText.code != exit || asText.stdout != "" || asText.stderr != line {
		r.errorf("%v: exit %d, stdout %q, stderr %q; want exit %d, nothing on stdout and stderr %q", args, asText.code, asText.stdout, asText.stderr, exit, line)
	}
	for k, v := range details {
		if doc.Error.Details[k] != v {
			r.errorf("%v: details[%s] = %q in %+v, want %q", args, k, doc.Error.Details[k], doc.Error, v)
		}
	}
	return doc
}

// The values that differ between two runs of the same command, replaced before two
// outputs are compared, as the CLI's own tests do: IDs and hashes by a number in
// order of first appearance, so that one that appears twice still does, and times
// by a word.
var (
	reTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
	reID        = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	reSHA256    = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)
)

type normalizer struct{ ids, hashes map[string]string }

func newNormalizer() *normalizer {
	return &normalizer{ids: map[string]string{}, hashes: map[string]string{}}
}

func (n *normalizer) number(seen map[string]string, word, value string) string {
	value = strings.ToLower(value)
	if p, ok := seen[value]; ok {
		return p
	}
	p := fmt.Sprintf("<%s:%d>", word, len(seen)+1)
	seen[value] = p
	return p
}

func (n *normalizer) apply(s string) string {
	s = reTimestamp.ReplaceAllString(s, "<time>")
	s = reID.ReplaceAllStringFunc(s, func(m string) string { return n.number(n.ids, "id", m) })
	return reSHA256.ReplaceAllStringFunc(s, func(m string) string { return n.number(n.hashes, "hash", m) })
}

// requireBriefParity reads the brief of a task as agent a in remote mode, through
// the server on its listener, and in local mode, through the database as a does
// with --as, and requires the same text and the same --json document, after IDs,
// hashes and times are replaced (TEST-E2E-10). It also requires the decoded
// documents to be equal apart from generated_at, which each mode stamps with its
// own clock, so that the replacing hides nothing else. It returns the remote
// document without generated_at.
func (r *remoteCLI) requireBriefParity(a enrolled, taskID string) map[string]any {
	r.t.Helper()
	var viaServer map[string]any
	for _, asJSON := range []bool{false, true} {
		var extra []string
		if asJSON {
			extra = []string{"--json"}
		}
		remote := r.run(a.token, slices.Concat([]string{"brief", taskID}, extra)...)
		local := run(r.w.cfg, slices.Concat([]string{"--workspace", r.w.slug, "--as", a.handle, "brief", taskID}, extra)...)
		for mode, res := range map[string]result{"remote": remote, "local": local} {
			if res.code != cli.ExitOK || res.stderr != "" || res.stdout == "" {
				r.fatalf("brief %s (json %t): exit %d, stdout %q, stderr %q, want 0, a brief and nothing on stderr", mode, asJSON, res.code, res.stdout, res.stderr)
			}
		}
		if got, want := newNormalizer().apply(remote.stdout), newNormalizer().apply(local.stdout); got != want {
			r.errorf("the brief differs between the modes (json %t):\n remote %s\n local  %s", asJSON, got, want)
		}
		if !asJSON {
			continue
		}
		docs := map[string]map[string]any{"remote": r.decode([]string{"brief"}, remote.stdout), "local": r.decode([]string{"brief"}, local.stdout)}
		for mode, doc := range docs {
			if at, _ := doc["generated_at"].(string); at == "" {
				r.errorf("brief %s: generated_at = %v, want a time", mode, doc["generated_at"])
			}
			delete(doc, "generated_at")
		}
		if !reflect.DeepEqual(docs["remote"], docs["local"]) {
			r.errorf("the brief documents differ between the modes apart from generated_at:\n remote %v\n local  %v", docs["remote"], docs["local"])
		}
		viaServer = docs["remote"]
	}
	return viaServer
}

// proposalArgs is a first proposal of subject, as an agent's command line.
func proposalArgs(subject, key string) []string {
	return []string{"decision", "propose", subject, "--title", "Reservation call style", "--context", "Callers reserve IPs",
		"--choose", "v2-async:Asynchronous reservation", "--rationale", "Callers do not block",
		"--alt", "v1-sync:Synchronous reservation:callers time out under load", "--ref", "Load test=https://example.com/load",
		"--expected-latest-revision", "0", "--owner", "alice", "--idempotency-key", key}
}

func TestIntegrationScenarioM1InRemoteModeWithAgentTokens(t *testing.T) {
	t.Parallel()
	w := newListenedWorld(t)
	const (
		subject    = "contract:reserve-ip"
		dependency = "contract:reserve-ip-api"
		reason     = "callers time out under load"
	)
	fresh := func() string { return w.idToken(aliceSubject, 0) }
	denied := map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"}

	// Bootstrap: the workspace through the database as the operator makes it, then
	// the person adds the agents and a service and issues their tokens over HTTP.
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	me := w.do(t, get("/me", fresh())).success(t, "GET /me", "cohivela.me.v1")
	aliceID := field(t, me, "principal", "id").(string)
	agentA := w.enroll(t, aliceSubject, "agent-a", "agent")
	agentB := w.enroll(t, aliceSubject, "agent-b", "agent")
	importer := w.enroll(t, aliceSubject, "importer", "service")
	rc := newRemoteCLI(t, w, agentA, agentB, importer)

	// The credential names the principal, and the workspace is the one of the setting.
	if got, want := rc.text(agentA.token, "whoami"), "agent-a (agent) in workspace "+w.slug+"\n"; got != want {
		t.Errorf("whoami = %q, want %q", got, want)
	}
	if _, who := rc.doc(importer.token, "cohivela.me.v1", "whoami"); field(t, who, "workspace_id") != wsID || field(t, who, "principal", "handle") != "importer" ||
		field(t, who, "principal", "kind") != "service" {
		t.Errorf("whoami of the importer = %v, want the service importer of workspace %s", who, wsID)
	}

	// Agent A creates T1, names its subject and starts it.
	createT1 := []string{"task", "create", "--title", "Reserve IPs", "--objective", "Implement reservation", "--owner", "alice", "--idempotency-key", "task-1"}
	rawT1, t1Doc := rc.doc(agentA.token, "cohivela.task.v1", createT1...)
	if t1Doc["owner_id"] != aliceID || t1Doc["state"] != "backlog" || t1Doc["created_by"] != agentA.principalID || t1Doc["idempotency_key"] != "task-1" || t1Doc["revision"] != float64(1) {
		t.Fatalf("task create = %v, want alice's task in backlog, created by agent A, with its key", t1Doc)
	}
	t1 := t1Doc["id"].(string)
	if again, _ := rc.doc(agentA.token, "cohivela.task.v1", createT1...); again != rawT1 {
		t.Errorf("task create again with the same key returned %s, want the first document %s", again, rawT1)
	}
	rc.doc(agentA.token, "cohivela.done.v1", "task", "subject", "add", t1, subject, "--idempotency-key", "sub-1")
	for i, to := range []string{"ready", "in_progress"} {
		if moved := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "move", t1, to, "--expected-revision", strconv.Itoa(i+1))); moved["state"] != to || moved["revision"] != float64(i+2) {
			t.Errorf("task move to %s = %v, want that state at revision %d", to, moved, i+2)
		}
	}
	rc.fails(agentA.token, cli.ExitConflict, "revision_conflict", nil, "task", "move", t1, "in_review", "--expected-revision", "1")

	// 1. Agent A proposes v2-async over v1-sync. The same key again returns the same
	// document and no second revision; a first proposal of a subject that has a
	// record is refused.
	rawP1, p1 := rc.doc(agentA.token, "cohivela.decision.proposed.v1", proposalArgs(subject, "propose-1")...)
	hash1 := field(t, p1, "content_hash").(string)
	if p1["revision_no"] != float64(1) || p1["idempotency_key"] != "propose-1" || p1["reproposal"] != nil {
		t.Fatalf("proposal = %v, want revision 1 with its key and no flag", p1)
	}
	if again, _ := rc.doc(agentA.token, "cohivela.decision.proposed.v1", proposalArgs(subject, "propose-1")...); again != rawP1 {
		t.Errorf("the same key again returned %s, want the first document %s", again, rawP1)
	}
	rc.fails(agentA.token, cli.ExitConflict, "revision_conflict", map[string]string{"rule": "record_exists"}, proposalArgs(subject, "propose-1b")...)
	if got, want := w.count(t, wsID, "decision_revisions"), 1; got != want {
		t.Errorf("revisions after the replay and the refused proposal = %d, want %d", got, want)
	}

	// 2. Only a human accepts, bound to the hash that decision show prints. An agent is
	// refused, the revision stays proposed and no decision is written.
	if show := rc.text(agentA.token, "decision", "show", subject); !strings.Contains(show, hash1) || !strings.Contains(show, "[proposed]") {
		t.Errorf("decision show = %q, want revision 1 proposed with its hash", show)
	}
	for _, args := range [][]string{
		{"decision", "accept", subject, "--revision", "1", "--hash", hash1, "--idempotency-key", "accept-1"},
		{"decision", "reject", subject, "--revision", "1", "--hash", hash1, "--reason", "no", "--idempotency-key", "reject-1"},
	} {
		if refused := rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, args...); refused.Error.Message != stepUpRefusal("agent") {
			t.Errorf("%s by an agent: message = %q, want the adapter's step-up refusal %q", args[1], refused.Error.Message, stepUpRefusal("agent"))
		}
	}
	_, view := rc.doc(agentA.token, "cohivela.decision.v1", "decision", "show", subject)
	if rev := view["revisions"].([]any)[0].(map[string]any); rev["status"] != "proposed" || rev["decision"] != nil || view["accepted_revision_no"] != nil || w.count(t, wsID, "human_decisions") != 0 {
		t.Fatalf("after the agent's accept and reject: revision %v, accepted %v, %d human decisions; want revision 1 proposed and none decided", rev, view["accepted_revision_no"], w.count(t, wsID, "human_decisions"))
	}
	decided := w.do(t, post(decidePath(subject, 1), fresh(), uuid.NewString(), map[string]any{"outcome": "accept", "content_hash": hash1})).
		success(t, "alice accepts", "cohivela.decision.decided.v1")
	if field(t, decided, "decision", "outcome") != "accept" || field(t, decided, "decision", "decided_by") != aliceID || field(t, decided, "decision", "content_hash") != hash1 {
		t.Fatalf("accept = %v, want alice's accept of revision 1 bound to its hash", decided)
	}
	if show := rc.text(agentA.token, "decision", "show", subject); !strings.Contains(show, hash1) || !strings.Contains(show, "[accepted]") {
		t.Errorf("decision show after the accept = %q, want revision 1 accepted with its hash", show)
	}
	if _, view := rc.doc(agentA.token, "cohivela.decision.v1", "decision", "show", subject); view["accepted_revision_no"] != float64(1) {
		t.Errorf("accepted revision after the person's accept = %v, want 1", view["accepted_revision_no"])
	}

	// 3. The person declares the contract; a service records version 1 from a file
	// through the CLI, which sends the file's SHA-256 and nothing else of it; the
	// person validates. An agent can record no version and validate nothing.
	w.do(t, post(decisionPath(subject)+"/dependencies", fresh(), uuid.NewString(), map[string]any{"dependency_key": dependency})).
		success(t, "declare", "cohivela.dependency.declared.v1")
	contract := filepath.Join(t.TempDir(), "reserve-ip.yaml")
	if err := os.WriteFile(contract, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := func(label, key string) []string {
		return []string{"dependency", "record", dependency, "--label", label, "--content-file", contract, "--idempotency-key", key}
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, record("v1", "ver-agent")...)
	// The golden vector of sha256sum for "version: 1\n" (TEST-UNIT-04).
	if _, v1 := rc.doc(importer.token, "cohivela.dependency.version.v1", record("v1", "ver-1")...); v1["seq"] != float64(1) ||
		v1["content_hash"] != "09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847" || v1["recorded_by"] != importer.principalID {
		t.Errorf("version 1 = %v, want seq 1 of the golden hash, recorded by the service", v1)
	}
	validateArgs := []string{"validation", "record", subject, "--revision", "1", "--hash", hash1, "--result", "supported",
		"--checked", dependency + "=1", "--rationale", "Looks fine", "--idempotency-key", "val-agent"}
	if refused := rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, validateArgs...); refused.Error.Message != stepUpRefusal("agent") {
		t.Errorf("validation by an agent: message = %q, want the adapter's step-up refusal", refused.Error.Message)
	}
	val := w.do(t, post(decisionPath(subject)+"/validations", fresh(), uuid.NewString(), map[string]any{
		"revision_no": 1, "content_hash": hash1, "result": "supported", "rationale": "Checked against v1",
		"checks": []map[string]any{{"dependency_key": dependency, "seq": 1}},
	})).success(t, "validate", "cohivela.validation.v1")
	if val["result"] != "supported" || val["validated_by"] != aliceID {
		t.Fatalf("validation = %v, want supported by alice", val)
	}

	// 4. Version 2 is recorded by the service; the scan routes one item to the owner,
	// and a second scan opens no duplicate.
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
	_, listed := rc.doc(importer.token, "cohivela.revalidation.items.v1", "revalidation", "list", "--state", "open")
	items := listed["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("open items = %v, want 1", items)
	}
	if item := items[0].(map[string]any); item["owner_id"] != aliceID || item["dependency_key"] != dependency || item["validated_seq"] != float64(1) || item["latest_seq"] != float64(2) {
		t.Errorf("open item = %v, want the item of alice for %s, validated at 1 with 2 the latest", item, dependency)
	}

	// 5. Agent B creates T2 on the same subject and reads the brief: the decision, the
	// rejected v1-sync with its reason, and needs_revalidation. Local mode prints the
	// same brief.
	_, t2Doc := rc.doc(agentB.token, "cohivela.task.v1", "task", "create", "--title", "Release IPs", "--objective", "Implement release", "--owner", "alice", "--idempotency-key", "task-2")
	t2 := t2Doc["id"].(string)
	rc.doc(agentB.token, "cohivela.done.v1", "task", "subject", "add", t2, subject, "--idempotency-key", "sub-2")
	rc.doc(agentB.token, "cohivela.done.v1", "task", "subject", "add", t2, "storage:leases", "--idempotency-key", "sub-3")
	b := rc.requireBriefParity(agentB, t2)
	if b["schema"] != "cohivela.brief.v1" {
		t.Fatalf("brief schema = %v, want cohivela.brief.v1", b["schema"])
	}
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
	// revision is stored and flagged, and decision show prints the flag and the reason.
	_, p2 := rc.doc(agentB.token, "cohivela.decision.proposed.v1", "decision", "propose", subject, "--title", "Back to sync", "--context", "Simpler",
		"--choose", "v1-sync:Synchronous reservation", "--rationale", "Simpler to operate", "--expected-latest-revision", "1", "--idempotency-key", "propose-2")
	if p2["revision_no"] != float64(2) || field(t, p2, "reproposal", "acknowledged") != false || field(t, p2, "reproposal", "matched_revision_no") != float64(1) ||
		field(t, p2, "reproposal", "option_key") != "v1-sync" {
		t.Errorf("revision 2 = %v, want flagged not acknowledged against revision 1", p2)
	}
	if show := rc.text(agentB.token, "decision", "show", subject, "--revision", "2"); !strings.Contains(show, "FLAG (not acknowledged): v1-sync") ||
		!strings.Contains(show, "earlier reason:") || !strings.Contains(show, "| "+reason) {
		t.Errorf("decision show of revision 2 = %q, want the flag and the earlier reason", show)
	}

	// 7. Agent B proposes again as a reconsideration, stating what changed. A proposal
	// on a stale revision is refused first. It waits for a human; revision 1 stays accepted.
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
	_, view = rc.doc(agentB.token, "cohivela.decision.v1", "decision", "show", subject)
	var statuses []string
	for _, rev := range view["revisions"].([]any) {
		statuses = append(statuses, rev.(map[string]any)["status"].(string))
	}
	if !slices.Equal(statuses, []string{"accepted", "bypassed", "proposed"}) || view["accepted_revision_no"] != float64(1) {
		t.Errorf("statuses = %v (accepted %v), want revision 1 still accepted and 3 waiting", statuses, view["accepted_revision_no"])
	}
	// The person sees over HTTP what the agents wrote through the CLI.
	if rows, accepted := w.statuses(t, aliceSubject, subject); !slices.Equal(rows, statuses) || accepted != float64(1) {
		t.Errorf("statuses over HTTP = %v (accepted %v), want %v and 1", rows, accepted, statuses)
	}
	final := rc.requireBriefParity(agentB, t2)
	pending := field(t, final["subjects"].([]any)[0].(map[string]any), "pending").(map[string]any)
	if pending["revision_no"] != float64(3) || field(t, pending, "reproposal", "acknowledged") != true ||
		pending["what_changed"] != "callers now use a 30 s timeout and retry with backoff" || field(t, pending, "earlier_rejection", "reason") != reason {
		t.Errorf("pending revision in the final brief = %v, want the reconsideration linked to the earlier rejection and its reason", pending)
	}
	if got, want := w.count(t, wsID, "decision_revisions"), 3; got != want {
		t.Errorf("decision revisions = %d, want %d", got, want)
	}

	// Agent A finishes T1: review is its own, done is a person's. The person moves it
	// and the agent sees it done.
	if moved := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "move", t1, "in_review", "--expected-revision", "3")); moved["state"] != "in_review" || moved["revision"] != float64(4) {
		t.Errorf("task move to in_review = %v, want that state at revision 4", moved)
	}
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, "task", "move", t1, "done", "--expected-revision", "4")
	w.do(t, post("/tasks/"+t1+"/transitions", fresh(), "", map[string]any{"state": "done", "expected_revision": 4})).success(t, "alice moves T1 to done", "cohivela.task.v1")
	if shown := mustDoc(rc.doc(agentA.token, "cohivela.task.v1", "task", "show", t1)); shown["state"] != "done" || shown["revision"] != float64(5) {
		t.Errorf("task show = %v, want T1 done at revision 5", shown)
	}

	// Credentials are a person's to list: an agent is refused. A token the person
	// revokes stops at once, as the fixed 401 (exit 6), and its refused write changes
	// nothing; the other agents are not affected.
	rc.fails(agentA.token, cli.ExitForbidden, "forbidden", denied, "token", "list")
	w.do(t, post("/tokens/"+agentB.tokenID+"/revoke", fresh(), "", nil)).success(t, "revoke", "cohivela.token.revocation.v1")
	tasks := w.count(t, wsID, "tasks")
	if gone := rc.fails(agentB.token, cli.ExitUnauthenticated, "unauthenticated", nil, "whoami"); gone.Error.Message != "authentication failed" {
		t.Errorf("whoami with the revoked token: message = %q, want the fixed text", gone.Error.Message)
	}
	rc.fails(agentB.token, cli.ExitUnauthenticated, "unauthenticated", nil, "task", "create", "--title", "Never", "--objective", "Refused", "--owner", "alice", "--idempotency-key", "task-revoked")
	if got := w.count(t, wsID, "tasks"); got != tasks {
		t.Errorf("tasks after the refused write = %d, want %d", got, tasks)
	}
	rc.text(agentA.token, "whoami")
}

// mustDoc is the document of a call whose stdout the test does not need.
func mustDoc(_ string, doc map[string]any) map[string]any { return doc }

func TestIntegrationRemoteTwoConcurrentProposalsWithOneKeyMakeOneRevisionAndBothCallersSeeIt(t *testing.T) {
	t.Parallel()
	w := newListenedWorld(t)
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	agent := w.enroll(t, aliceSubject, "agent-a", "agent")
	rc := newRemoteCLI(t, w, agent)

	// 07 §7.4: two concurrent calls with one key produce one effect and the same
	// result, so both callers exit 0 with the same document. Each round has a record
	// of its own, so that a round that did not overlap is no weaker than the next.
	var lastSubject, lastKey string
	for round := range 4 {
		subject, key := fmt.Sprintf("cache/engine-%d", round), uuid.NewString()
		args := slices.Concat(proposalArgs(subject, key), []string{"--json"})
		before := w.decisionRows(t, wsID)

		w.clk.advance(time.Second) // one request each, after the limits refilled
		var a, b result
		errA, errB := postgrestest.Race(
			func() error { a = run(rc.cfg(agent.token), args...); return nil },
			func() error { b = run(rc.cfg(agent.token), args...); return nil })
		if errA != nil || errB != nil {
			t.Fatalf("round %d: the two calls: %v, %v", round, errA, errB)
		}
		rc.record(args, a)
		rc.record(args, b)
		for name, res := range map[string]result{"first": a, "second": b} {
			if res.code != cli.ExitOK || res.stderr != "" {
				t.Fatalf("round %d, the %s call: exit %d, stderr %q, want 0 and nothing on stderr", round, name, res.code, res.stderr)
			}
		}
		if a.stdout != b.stdout {
			t.Errorf("round %d: the two calls printed %s and %s, want one document", round, a.stdout, b.stdout)
		}
		doc := rc.decode(args, a.stdout)
		if doc["schema"] != "cohivela.decision.proposed.v1" || doc["revision_no"] != float64(1) || doc["idempotency_key"] != key {
			t.Fatalf("round %d: document = %v, want revision 1 with the key %s", round, doc, key)
		}
		if got, want := w.decisionRows(t, wsID), (decisionRows{before.records + 1, before.revisions + 1, before.decisions, before.keys + 1}); got != want {
			t.Errorf("round %d: rows after the race = %+v, want %+v: one effect", round, got, want)
		}
		_, view := rc.doc(agent.token, "cohivela.decision.v1", "decision", "show", subject)
		revisions := view["revisions"].([]any)
		if len(revisions) != 1 || revisions[0].(map[string]any)["content_hash"] != doc["content_hash"] || revisions[0].(map[string]any)["author_id"] != agent.principalID {
			t.Errorf("round %d: stored revisions = %v, want the one the callers were given, by the agent", round, revisions)
		}
		lastSubject, lastKey = subject, key
	}

	// The same key with another request is not a replay: it is refused and writes nothing.
	before := w.decisionRows(t, wsID)
	other := slices.Replace(proposalArgs(lastSubject, lastKey), 4, 5, "Another title")
	rc.fails(agent.token, cli.ExitConflict, "idempotency_conflict", nil, other...)
	if got := w.decisionRows(t, wsID); got != before {
		t.Errorf("rows after the refused request = %+v, want %+v: nothing written", got, before)
	}
}
