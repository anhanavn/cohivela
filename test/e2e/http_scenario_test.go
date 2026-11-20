package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The M1 scenario (architecture/05-flows.md §5.1) over HTTP, and the checks around
// it that server mode adds (TEST-E2E-09): people on ID tokens of the fake issuer,
// agents on tokens a person issued over HTTP, only a person with a recent login
// decides. The tests run the whole handler in process (TEST-E2E-06); `serve` itself
// is tested in the CLI adapter, which can start it.

// aliceSubject is the sub claim of the first human the workspace is created with.
const aliceSubject = "alice-subject"

// contentHash is the plain SHA-256 that sha256sum prints, the hash a client sends
// for a recorded version.
func contentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// requireBriefParity reads the brief of a task as agent a through the handler and
// then through `cohivela --json brief`, and requires the two decoded documents to be
// equal (09 §9.4: a brief over HTTP is the same cohivela.brief.v1). Both are stamped
// with the system clock when they are built, so they differ in generated_at and
// nothing else: it is checked to be there and left out of the comparison. It returns
// the HTTP document without it.
func (w *httpWorld) requireBriefParity(t *testing.T, a enrolled, taskID string) map[string]any {
	t.Helper()
	viaHTTP := w.do(t, get("/tasks/"+taskID+"/brief", a.token)).success(t, "GET the brief of "+taskID, "cohivela.brief.v1")
	r := run(w.cfg, "--json", "--workspace", w.slug, "--as", a.handle, "brief", taskID)
	if r.code != cli.ExitOK || r.stderr != "" {
		t.Fatalf("cohivela brief: exit %d, stderr %q", r.code, r.stderr)
	}
	var viaCLI map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &viaCLI); err != nil {
		t.Fatalf("cohivela --json brief: %q is not one JSON document: %v", r.stdout, err)
	}
	for name, doc := range map[string]map[string]any{"the HTTP brief": viaHTTP, "the CLI brief": viaCLI} {
		if at, _ := doc["generated_at"].(string); at == "" {
			t.Errorf("%s: generated_at = %v, want a time", name, doc["generated_at"])
		}
		delete(doc, "generated_at")
	}
	if !reflect.DeepEqual(viaHTTP, viaCLI) {
		t.Errorf("the brief over HTTP differs from the CLI's --json brief:\n http %v\n  cli %v", viaHTTP, viaCLI)
	}
	return viaHTTP
}

func TestIntegrationScenarioM1OverHTTP(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	const (
		subject    = "contract:reserve-ip"
		dependency = "contract:reserve-ip-api"
		reason     = "callers time out under load"
	)
	fresh := func() string { return w.idToken(aliceSubject, 0) }
	stale := func() string { return w.idToken(aliceSubject, time.Hour) }

	// Bootstrap through the CLI, with the fake issuer as the configured one: the
	// person's ID token then reaches the workspace the operator created.
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	me := w.do(t, get("/me", fresh())).success(t, "GET /me", "cohivela.me.v1")
	if field(t, me, "workspace_id") != wsID || field(t, me, "workspace") != w.slug ||
		field(t, me, "principal", "handle") != "alice" || field(t, me, "principal", "kind") != "human" {
		t.Fatalf("GET /me = %v, want alice, a human of the new workspace", me)
	}
	aliceID := field(t, me, "principal", "id").(string)

	// The person adds the agents and a service and issues their tokens, each secret
	// shown once; a replay of a token issue returns the token without its secret.
	agentA := w.enroll(t, aliceSubject, "agent-a", "agent")
	agentB := w.enroll(t, aliceSubject, "agent-b", "agent")
	importer := w.enroll(t, aliceSubject, "importer", "service")
	issueKey := uuid.NewString()
	issue := map[string]any{"holder": "agent-b", "label": "second token", "expires_in": "30d"}
	if first := w.do(t, post("/tokens", fresh(), issueKey, issue)).success(t, "issue a token", "cohivela.token.v1"); first["secret_shown"] != true {
		t.Fatalf("issue a token = %v, want its secret shown", redact(first))
	}
	replayed := w.do(t, post("/tokens", fresh(), issueKey, issue)).success(t, "replay of a token issue", "cohivela.token.v1")
	if _, has := replayed["secret"]; has || replayed["secret_shown"] != false {
		t.Errorf("replay of a token issue = %v, want no secret and secret_shown false", replayed)
	}

	task := func(credential, title string) string {
		t.Helper()
		doc := w.do(t, post("/tasks", credential, uuid.NewString(), map[string]any{"title": title, "objective": "Objective of " + title, "owner": "alice"})).
			success(t, "create the task "+title, "cohivela.task.v1")
		if doc["owner_id"] != aliceID || doc["state"] != "backlog" {
			t.Errorf("create the task %s = %v, want alice as owner, in backlog", title, doc)
		}
		return field(t, doc, "id").(string)
	}
	addSubject := func(credential, taskID, key string) {
		t.Helper()
		w.do(t, post("/tasks/"+taskID+"/subjects", credential, uuid.NewString(), map[string]any{"subject_key": key})).
			success(t, "add the subject "+key, "cohivela.done.v1")
	}
	reserveTask := task(agentA.token, "Reserve IPs")
	addSubject(agentA.token, reserveTask, subject)

	// 1. Agent A proposes v2-async over v1-sync. The same key again returns the same
	// document and no second revision (not a token issue: nothing is left out).
	body := map[string]any{
		"title": "Reservation call style", "context": "Callers reserve IPs",
		"chosen":                   map[string]any{"key": "v2-async", "summary": "Asynchronous reservation", "rationale": "Callers do not block"},
		"alternatives":             []map[string]any{{"key": "v1-sync", "summary": "Synchronous reservation", "rejection_reason": reason}},
		"references":               []map[string]any{{"label": "Load test", "url": "https://example.com/load"}},
		"expected_latest_revision": 0, "owner": "alice",
	}
	proposed := w.do(t, post(revisionsPath(subject), agentA.token, "propose-1", body))
	p1 := proposed.success(t, "agent A proposes", "cohivela.decision.proposed.v1")
	hash1 := field(t, p1, "content_hash").(string)
	if p1["revision_no"] != float64(1) || p1["idempotency_key"] != "propose-1" || p1["reproposal"] != nil {
		t.Fatalf("proposal = %v, want revision 1 with its key and no flag", p1)
	}
	replay := w.do(t, post(revisionsPath(subject), agentA.token, "propose-1", body))
	replay.success(t, "the same key again", "cohivela.decision.proposed.v1")
	if replay.body != proposed.body {
		t.Errorf("a replayed key returned %s, want the first document %s", replay.body, proposed.body)
	}
	if rows, _ := w.statuses(t, aliceSubject, subject); !reflect.DeepEqual(rows, []string{"proposed"}) {
		t.Errorf("revisions after the replay = %v, want the one proposed", rows)
	}
	w.do(t, post(revisionsPath(subject), agentA.token, uuid.NewString(), body)).
		failure(t, "a first proposal of a subject that has a record", 409, "revision_conflict", map[string]string{"rule": "record_exists"})
	shown := w.do(t, get(decisionPath(subject), fresh())).success(t, "show the record", "cohivela.decision.v1")
	rev1 := shown["revisions"].([]any)[0].(map[string]any)
	if rev1["status"] != "proposed" || rev1["content_hash"] != hash1 || field(t, rev1, "chosen", "key") != "v2-async" ||
		field(t, rev1, "alternatives").([]any)[0].(map[string]any)["rejection_reason"] != reason {
		t.Errorf("revision 1 = %v, want v2-async proposed with its hash and the rejected v1-sync with its reason", rev1)
	}

	// 2. Only a human accepts, bound to the hash the record shows. An agent is refused by
	// the step-up check of the adapter, before the service, and the revision stays
	// proposed; so does a hash that is not the revision's content.
	accept := func(credential, hash, key string) reply {
		t.Helper()
		return w.do(t, post(decidePath(subject, 1), credential, key, map[string]any{"outcome": "accept", "content_hash": hash}))
	}
	refused := accept(agentA.token, hash1, uuid.NewString()).
		failure(t, "agent A accepts", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	if refused.Error.Message != stepUpRefusal("agent") {
		t.Errorf("agent A accepts: message = %q, want the adapter's step-up refusal %q", refused.Error.Message, stepUpRefusal("agent"))
	}
	accept(fresh(), strings.Repeat("0", 63)+"1", uuid.NewString()).
		failure(t, "accept with another hash", 409, "revision_conflict", map[string]string{"field": "content_hash", "rule": "content_changed"})
	// A stale login is told to log in again, whatever else the request is; the same
	// key after a fresh login has one effect, and a replay of it returns the same document.
	acceptKey := uuid.NewString()
	accept(stale(), hash1, acceptKey).recentLogin(t, "accept with a login an hour old")
	if rows, _ := w.statuses(t, aliceSubject, subject); !reflect.DeepEqual(rows, []string{"proposed"}) || w.count(t, wsID, "human_decisions") != 0 {
		t.Fatalf("after the refusals: statuses %v, %d human decisions, want revision 1 still proposed and none decided", rows, w.count(t, wsID, "human_decisions"))
	}
	decided := accept(fresh(), hash1, acceptKey)
	d := decided.success(t, "accept after a fresh login", "cohivela.decision.decided.v1")
	if field(t, d, "decision", "outcome") != "accept" || field(t, d, "decision", "revision_no") != float64(1) ||
		field(t, d, "decision", "content_hash") != hash1 || field(t, d, "decision", "decided_by") != aliceID || d["idempotency_key"] != acceptKey {
		t.Errorf("accept = %v, want alice's accept of revision 1 bound to its hash, with the key", d)
	}
	if replay := accept(fresh(), hash1, acceptKey); replay.body != decided.body {
		t.Errorf("the key of the accept again returned %s, want the first document %s", replay.body, decided.body)
	}
	rows, accepted := w.statuses(t, aliceSubject, subject)
	if !reflect.DeepEqual(rows, []string{"accepted"}) || accepted != float64(1) || w.count(t, wsID, "human_decisions") != 1 {
		t.Errorf("after the accept: statuses %v (accepted %v), %d human decisions, want revision 1 accepted by exactly one decision", rows, accepted, w.count(t, wsID, "human_decisions"))
	}

	// 3. The person declares the contract and validates the decision against its
	// version 1, which a service recorded. An agent can do neither.
	declare := func(credential string) reply {
		t.Helper()
		return w.do(t, post(decisionPath(subject)+"/dependencies", credential, uuid.NewString(), map[string]any{"dependency_key": dependency}))
	}
	declare(agentA.token).failure(t, "agent A declares", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	declare(stale()).recentLogin(t, "declare with a login an hour old")
	if dec := declare(fresh()).success(t, "declare", "cohivela.dependency.declared.v1"); dec["dependency_key"] != dependency || dec["declared_by"] != aliceID {
		t.Errorf("declare = %v, want %s declared by alice", dec, dependency)
	}
	record := func(credential, label, hash string) reply {
		t.Helper()
		return w.do(t, post(versionsPath(dependency), credential, uuid.NewString(), map[string]any{"label": label, "content_hash": hash}))
	}
	// The golden vector of sha256sum for "version: 1\n" (TEST-UNIT-04).
	const hashV1 = "09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847"
	record(agentA.token, "v1", hashV1).failure(t, "agent A records a version", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	if v1 := record(importer.token, "v1", hashV1).success(t, "record version 1", "cohivela.dependency.version.v1"); v1["seq"] != float64(1) || v1["content_hash"] != hashV1 || v1["recorded_by"] != importer.principalID {
		t.Errorf("version 1 = %v, want seq 1 of the golden hash, recorded by the service", v1)
	}
	validate := func(credential string) reply {
		t.Helper()
		return w.do(t, post(decisionPath(subject)+"/validations", credential, uuid.NewString(), map[string]any{
			"revision_no": 1, "content_hash": hash1, "result": "supported", "rationale": "Checked against v1",
			"checks": []map[string]any{{"dependency_key": dependency, "seq": 1}},
		}))
	}
	refused = validate(agentA.token).failure(t, "agent A validates", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	if refused.Error.Message != stepUpRefusal("agent") {
		t.Errorf("agent A validates: message = %q, want the adapter's step-up refusal", refused.Error.Message)
	}
	validate(stale()).recentLogin(t, "validate with a login an hour old")
	val := validate(fresh()).success(t, "validate", "cohivela.validation.v1")
	if val["result"] != "supported" || val["validated_by"] != aliceID || field(t, val, "checks").([]any)[0].(map[string]any)["content_hash"] != hashV1 {
		t.Errorf("validation = %v, want supported by alice against the hash of version 1", val)
	}

	// 4. Version 2 is recorded; the scan routes one item to the owner, and a second
	// scan opens no duplicate.
	if v2 := record(importer.token, "v2", contentHash("version: 2\n")).success(t, "record version 2", "cohivela.dependency.version.v1"); v2["seq"] != float64(2) {
		t.Errorf("version 2 = %v, want seq 2", v2)
	}
	scan := func(credential string) map[string]any {
		t.Helper()
		return w.do(t, post("/revalidation/scan", credential, "", nil)).success(t, "scan", "cohivela.revalidation.scan.v1")
	}
	if s := scan(importer.token); s["created"] != float64(1) {
		t.Errorf("scan = %v, want one item opened", s)
	}
	if s := scan(fresh()); s["created"] != float64(0) {
		t.Errorf("second scan = %v, want no duplicate", s)
	}
	items := w.do(t, call{method: http.MethodGet, path: "/revalidation/items", query: "state=open", credential: fresh()}).
		success(t, "list the open items", "cohivela.revalidation.items.v1")["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("open items = %v, want 1", items)
	}
	if item := items[0].(map[string]any); item["owner_id"] != aliceID || item["dependency_key"] != dependency || item["validated_seq"] != float64(1) || item["latest_seq"] != float64(2) {
		t.Errorf("open item = %v, want the item of alice for %s, validated at 1 with 2 the latest", item, dependency)
	}

	// 5. Agent B starts a task on the same subject and reads the brief: the decision, the
	// rejected v1-sync with its reason, and needs_revalidation. The CLI prints the same
	// document.
	releaseTask := task(agentB.token, "Release IPs")
	addSubject(agentB.token, releaseTask, subject)
	addSubject(agentB.token, releaseTask, "storage:leases")
	b := w.requireBriefParity(t, agentB, releaseTask)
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

	// 6. Agent B proposes v1-sync without acknowledging the earlier rejection: the
	// revision is stored and flagged, and the person sees the flag with the reason.
	backToSync := map[string]any{
		"title": "Back to sync", "context": "Simpler",
		"chosen":                   map[string]any{"key": "v1-sync", "summary": "Synchronous reservation", "rationale": "Simpler to operate"},
		"expected_latest_revision": 1,
	}
	p2 := w.do(t, post(revisionsPath(subject), agentB.token, uuid.NewString(), backToSync)).success(t, "agent B proposes v1-sync", "cohivela.decision.proposed.v1")
	if p2["revision_no"] != float64(2) || field(t, p2, "reproposal", "acknowledged") != false || field(t, p2, "reproposal", "matched_revision_no") != float64(1) ||
		field(t, p2, "reproposal", "option_key") != "v1-sync" {
		t.Errorf("revision 2 = %v, want flagged not acknowledged against revision 1", p2)
	}
	flagged := w.do(t, call{method: http.MethodGet, path: decisionPath(subject), query: "revision_no=2", credential: fresh()}).
		success(t, "show revision 2", "cohivela.decision.v1")["revisions"].([]any)
	if len(flagged) != 1 || field(t, flagged[0].(map[string]any), "reproposal", "acknowledged") != false ||
		field(t, flagged[0].(map[string]any), "reproposal", "earlier_reason") != reason {
		t.Errorf("revision 2 for the person = %v, want the flag and the earlier reason %q", flagged, reason)
	}

	// 7. Agent B proposes again as a reconsideration, stating what changed. A proposal on
	// a stale revision is refused first. The reconsideration waits for a human; the
	// accepted revision stays accepted.
	reconsider := map[string]any{
		"title": "Sync with timeouts", "context": "Callers retry",
		"chosen":                   map[string]any{"key": "v1-sync", "summary": "Synchronous reservation", "rationale": "Timeouts are bounded now"},
		"expected_latest_revision": 1, "reconsiders": true, "what_changed": "callers now use a 30 s timeout and retry with backoff",
	}
	w.do(t, post(revisionsPath(subject), agentB.token, uuid.NewString(), reconsider)).
		failure(t, "a reconsideration on a stale revision", 409, "revision_conflict", map[string]string{"expected_latest_revision": "1", "latest_revision": "2"})
	reconsider["expected_latest_revision"] = 2
	p3 := w.do(t, post(revisionsPath(subject), agentB.token, uuid.NewString(), reconsider)).success(t, "agent B reconsiders", "cohivela.decision.proposed.v1")
	if p3["revision_no"] != float64(3) || field(t, p3, "reproposal", "acknowledged") != true || field(t, p3, "reproposal", "matched_revision_no") != float64(1) {
		t.Errorf("revision 3 = %v, want an acknowledged reconsideration linked to the rejection in revision 1", p3)
	}
	rows, accepted = w.statuses(t, aliceSubject, subject)
	if !reflect.DeepEqual(rows, []string{"accepted", "bypassed", "proposed"}) || accepted != float64(1) {
		t.Errorf("statuses = %v (accepted %v), want revision 1 still accepted and 3 waiting for a person", rows, accepted)
	}
	final := w.requireBriefParity(t, agentB, releaseTask)
	pending := field(t, final["subjects"].([]any)[0].(map[string]any), "pending").(map[string]any)
	if pending["revision_no"] != float64(3) || field(t, pending, "reproposal", "acknowledged") != true ||
		pending["what_changed"] != "callers now use a 30 s timeout and retry with backoff" || field(t, pending, "earlier_rejection", "reason") != reason {
		t.Errorf("pending revision in the final brief = %v, want the reconsideration linked to the earlier rejection and its reason", pending)
	}
	if got, want := w.count(t, wsID, "decision_revisions"), 3; got != want {
		t.Errorf("decision revisions = %d, want %d", got, want)
	}

	// No token's secret, in whole or in part, reached the server's log.
	logs := w.logs.String()
	for _, a := range []enrolled{agentA, agentB, importer} {
		if strings.Contains(logs, a.token) || strings.Contains(logs, a.token[strings.LastIndex(a.token, "_")+1:]) {
			t.Errorf("the log holds the secret of %s's token", a.handle)
		}
	}
}

// routeCase is a route as the test writes it out by hand: the production table is
// never read for it (TEST-E2E-08), so a route that loses its step-up shows here.
type routeCase struct {
	method, path string
	stepUp       bool
	row          string // the bold row of 03 §3.7 that makes a route a step-up route
}

func TestIntegrationEveryRouteAnswersTheFixed401WithoutACredentialAndGuardsItsStepUp(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	w.createWorkspace(t, w.slug, "alice", aliceSubject)
	agent := w.enroll(t, aliceSubject, "agent-a", "agent")
	service := w.enroll(t, aliceSubject, "importer", "service")
	id := uuid.NewString()
	routes := []routeCase{
		{http.MethodGet, "/me", false, ""},
		{http.MethodGet, "/principals", false, ""},
		{http.MethodPost, "/principals", true, "Add a principal"},
		{http.MethodPost, "/principals/someone/disable", true, "Disable a principal"},
		{http.MethodPost, "/principals/someone/identities", true, "Link an identity"},
		{http.MethodGet, "/tokens", false, ""},
		{http.MethodPost, "/tokens", true, "Issue or revoke a token"},
		{http.MethodPost, "/tokens/" + id + "/revoke", true, "Issue or revoke a token"},
		{http.MethodPost, "/tasks", false, ""},
		{http.MethodGet, "/tasks/" + id, false, ""},
		{http.MethodPost, "/tasks/" + id + "/transitions", false, ""},
		{http.MethodPost, "/tasks/" + id + "/subjects", false, ""},
		{http.MethodGet, "/tasks/" + id + "/brief", false, ""},
		{http.MethodPost, "/decisions/some:subject/revisions", false, ""},
		{http.MethodGet, "/decisions/some:subject", false, ""},
		{http.MethodPost, "/decisions/some:subject/revisions/1/decision", true, "Accept or reject a revision"},
		{http.MethodPost, "/decisions/some:subject/dependencies", true, "Declare a dependency"},
		{http.MethodPost, "/dependencies/some:dependency/versions", false, ""},
		{http.MethodPost, "/decisions/some:subject/validations", true, "Record a validation"},
		{http.MethodPost, "/revalidation/scan", false, ""},
		{http.MethodGet, "/revalidation/items", false, ""},
	}
	// Credentials that authenticate no one: a token whose secret is wrong, and an ID
	// token signed with a key the issuer does not publish.
	last := "a"
	if strings.HasSuffix(agent.token, last) {
		last = "b"
	}
	wrongSecret := agent.token[:len(agent.token)-1] + last
	forged := w.iss.Mint(w.iss.Claims(w.clk.Now(), map[string]any{"sub": aliceSubject}), httpapitest.WithUnlistedKey())
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			for name, credential := range map[string]string{"no credential": "", "a token with a wrong secret": wrongSecret, "a forged ID token": forged} {
				w.do(t, call{method: rt.method, path: rt.path, credential: credential}).unauthenticated(t, name)
			}
			stale, fresh := w.idToken(aliceSubject, time.Hour), w.idToken(aliceSubject, 0)
			if !rt.stepUp {
				// Authenticated, whatever the request is: a login that is stale is no reason.
				for name, credential := range map[string]string{"a login an hour old": stale, "a fresh login": fresh} {
					if r := w.do(t, call{method: rt.method, path: rt.path, credential: credential}); r.status == http.StatusUnauthorized {
						t.Errorf("%s: %d %s, want the person authenticated on a route that needs no step-up", name, r.status, r.body)
					}
				}
				return
			}
			for _, c := range []enrolled{agent, service} {
				doc := w.do(t, call{method: rt.method, path: rt.path, credential: c.token}).
					failure(t, "a "+c.kind+" token", http.StatusForbidden, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
				if doc.Error.Message != stepUpRefusal(c.kind) {
					t.Errorf("a %s token: message = %q, want the adapter's step-up refusal %q (row %q of the authority matrix)", c.kind, doc.Error.Message, stepUpRefusal(c.kind), rt.row)
				}
			}
			w.do(t, call{method: rt.method, path: rt.path, credential: stale}).recentLogin(t, "a login an hour old")
			if r := w.do(t, call{method: rt.method, path: rt.path, credential: fresh}); r.status == http.StatusUnauthorized || r.status == http.StatusForbidden {
				t.Errorf("a fresh login: %d %s, want the person let through to the request's own checks", r.status, r.body)
			}
		})
	}
}

func TestIntegrationARevokedTokenAndADisabledAgentAreUnauthenticated(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	revoked := w.enroll(t, aliceSubject, "revoked-agent", "agent")
	disabled := w.enroll(t, aliceSubject, "disabled-agent", "agent")
	keeper := w.enroll(t, aliceSubject, "keeper-agent", "agent")
	fresh := func() string { return w.idToken(aliceSubject, 0) }
	newTask := map[string]any{"title": "Never created", "objective": "Refused", "owner": "alice"}
	for _, a := range []enrolled{revoked, disabled, keeper} {
		w.do(t, get("/me", a.token)).success(t, "GET /me of "+a.handle+" before", "cohivela.me.v1")
	}

	rev := w.do(t, post("/tokens/"+revoked.tokenID+"/revoke", fresh(), "", nil)).success(t, "revoke", "cohivela.token.revocation.v1")
	if rev["token_id"] != revoked.tokenID {
		t.Fatalf("revoke = %v, want the revocation of %s", rev, revoked.tokenID)
	}
	w.do(t, get("/me", revoked.token)).unauthenticated(t, "GET /me with the revoked token")
	w.do(t, post("/tasks", revoked.token, uuid.NewString(), newTask)).unauthenticated(t, "a write with the revoked token")

	dis := w.do(t, post("/principals/disabled-agent/disable", fresh(), uuid.NewString(), map[string]any{"reason": "left the project"})).
		success(t, "disable", "cohivela.principal.v1")
	if dis["handle"] != "disabled-agent" || dis["disabled_at"] == nil {
		t.Fatalf("disable = %v, want disabled-agent disabled", dis)
	}
	w.do(t, get("/me", disabled.token)).unauthenticated(t, "GET /me of the disabled agent")
	w.do(t, post("/tasks", disabled.token, uuid.NewString(), newTask)).unauthenticated(t, "a write of the disabled agent")

	// Neither refusal touches the third agent, which still works, and nothing was written.
	w.do(t, get("/me", keeper.token)).success(t, "GET /me of the other agent after", "cohivela.me.v1")
	if n := w.count(t, wsID, "tasks"); n != 0 {
		t.Errorf("tasks = %d, want none: the refused writes changed nothing", n)
	}
}

func TestIntegrationACredentialOfAnotherWorkspaceIsTheSame401AsNoCredential(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	const bobSubject = "bob-subject"
	wsA := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	slugB := uuid.NewString()
	wsB := w.createWorkspace(t, slugB, "bob", bobSubject)
	agentA := w.enroll(t, aliceSubject, "agent-a", "agent")
	atB := func(c call) call { c.ws = slugB; return c }
	newTask := map[string]any{"title": "Planted", "objective": "Refused", "owner": "bob"}

	// Control: each credential works in its own workspace.
	w.do(t, get("/me", agentA.token)).success(t, "agent A in A", "cohivela.me.v1")
	w.do(t, get("/me", w.idToken(aliceSubject, 0))).success(t, "alice in A", "cohivela.me.v1")
	if me := w.do(t, atB(get("/me", w.idToken(bobSubject, 0)))).success(t, "bob in B", "cohivela.me.v1"); me["workspace_id"] != wsB || me["workspace_id"] == wsA {
		t.Errorf("bob in B = %v, want workspace %s", me, wsB)
	}

	// Credentials of A at B, and at a workspace that does not exist, are the one 401 of
	// a request with no credential: the same status, body and headers, on reads, on
	// writes and on a step-up route (where the stale-login 401 must not show).
	cases := []struct {
		name string
		call call
	}{
		{"no credential", atB(get("/me", ""))},
		{"A's agent token on a read of B", atB(get("/me", agentA.token))},
		{"A's agent token on a list of B", atB(get("/principals", agentA.token))},
		{"A's agent token on a write of B", atB(post("/tasks", agentA.token, uuid.NewString(), newTask))},
		{"alice's ID token on a read of B", atB(get("/me", w.idToken(aliceSubject, 0)))},
		{"alice's ID token on a step-up route of B", atB(post("/principals", w.idToken(aliceSubject, 0), uuid.NewString(), map[string]any{"handle": "planted", "kind": "agent"}))},
		{"A's agent token on a workspace that does not exist", call{method: http.MethodGet, path: "/me", ws: uuid.NewString(), credential: agentA.token}},
	}
	var want reply
	for i, tc := range cases {
		got := w.do(t, tc.call)
		got.unauthenticated(t, tc.name)
		if i == 0 {
			want = got
			continue
		}
		if got.status != want.status || got.body != want.body || got.header.Get("WWW-Authenticate") != want.header.Get("WWW-Authenticate") ||
			got.header.Get("Content-Type") != want.header.Get("Content-Type") {
			t.Errorf("%s: answered %d %s %v, want what no credential gets: %d %s %v", tc.name, got.status, got.body, got.header, want.status, want.body, want.header)
		}
	}
	// Nothing was written in B, and A is as it was.
	if tasks, principals := w.count(t, wsB, "tasks"), w.count(t, wsB, "principals"); tasks != 0 || principals != 1 {
		t.Errorf("workspace B has %d tasks and %d principals, want none and its one human", tasks, principals)
	}
}

// proposalRace is the two answers of two calls that started together.
type proposalRace struct{ a, b reply }

func TestIntegrationTwoConcurrentProposalsWithOneKeyMakeOneRevisionAndReturnOneDocument(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	agent := w.enroll(t, aliceSubject, "agent-a", "agent")
	same := post(revisionsPath("cache/engine"), agent.token, uuid.NewString(), proposal(0, "redis", "memcached"))
	before := w.decisionRows(t, wsID)

	w.clk.advance(time.Second)
	var r proposalRace
	errA, errB := postgrestest.Race(
		func() (err error) { r.a, err = w.send(same); return },
		func() (err error) { r.b, err = w.send(same); return })
	if errA != nil || errB != nil {
		t.Fatalf("the two calls: %v, %v", errA, errB)
	}
	// The same result for both, one record, one revision, one claimed key (TEST-CONC-02).
	a := r.a.success(t, "the first call", "cohivela.decision.proposed.v1")
	r.b.success(t, "the second call", "cohivela.decision.proposed.v1")
	if r.a.body != r.b.body || a["revision_no"] != float64(1) {
		t.Errorf("the two calls returned %s and %s, want one document of revision 1", r.a.body, r.b.body)
	}
	if got, want := w.decisionRows(t, wsID), (decisionRows{before.records + 1, before.revisions + 1, before.decisions, before.keys + 1}); got != want {
		t.Errorf("rows after the race = %+v, want %+v: one effect", got, want)
	}
}

func TestIntegrationTwoConcurrentProposalsOnOneRevisionMakeOneRevisionAndOneConflict(t *testing.T) {
	t.Parallel()
	w := newHTTPWorld(t)
	wsID := w.createWorkspace(t, w.slug, "alice", aliceSubject)
	agents := [2]enrolled{w.enroll(t, aliceSubject, "agent-a", "agent"), w.enroll(t, aliceSubject, "agent-b", "agent")}
	const subject = "cache/engine"
	w.do(t, post(revisionsPath(subject), agents[0].token, uuid.NewString(), proposal(0, "option-0", "alt-0"))).
		success(t, "the first revision", "cohivela.decision.proposed.v1")
	// Both read revision 1, and each proposes the next one with a key of its own: a
	// race for the revision, not a replay.
	keys := [2]string{uuid.NewString(), uuid.NewString()}
	chosen := [2]string{"option-a", "option-b"}
	calls := [2]call{
		post(revisionsPath(subject), agents[0].token, keys[0], proposal(1, chosen[0])),
		post(revisionsPath(subject), agents[1].token, keys[1], proposal(1, chosen[1])),
	}
	before := w.decisionRows(t, wsID)

	w.clk.advance(time.Second)
	var r proposalRace
	errA, errB := postgrestest.Race(
		func() (err error) { r.a, err = w.send(calls[0]); return },
		func() (err error) { r.b, err = w.send(calls[1]); return })
	if errA != nil || errB != nil {
		t.Fatalf("the two calls: %v, %v", errA, errB)
	}
	replies := [2]reply{r.a, r.b}
	var winners, losers []int
	for i, rep := range replies {
		if rep.status == http.StatusOK {
			winners = append(winners, i)
		} else {
			losers = append(losers, i)
		}
	}
	if len(winners) != 1 || len(losers) != 1 {
		t.Fatalf("statuses %d and %d (%s, %s), want exactly one 200 and one 409", r.a.status, r.b.status, r.a.body, r.b.body)
	}
	win, lose := winners[0], losers[0]
	doc := replies[win].success(t, "the winner", "cohivela.decision.proposed.v1")
	if doc["revision_no"] != float64(2) {
		t.Errorf("the winner = %v, want revision 2", doc)
	}
	replies[lose].failure(t, "the loser", http.StatusConflict, "revision_conflict", map[string]string{"expected_latest_revision": "1", "latest_revision": "2"})

	// One new revision and one claimed key, and the stored revision is the winner's, intact.
	if got, want := w.decisionRows(t, wsID), (decisionRows{before.records, before.revisions + 1, before.decisions, before.keys + 1}); got != want {
		t.Errorf("rows after the race = %+v, want %+v: one effect", got, want)
	}
	shown := w.do(t, get(decisionPath(subject), w.idToken(aliceSubject, 0))).success(t, "show the record", "cohivela.decision.v1")
	stored := shown["revisions"].([]any)[1].(map[string]any)
	if stored["content_hash"] != doc["content_hash"] || stored["author_id"] != agents[win].principalID || field(t, stored, "chosen", "key") != chosen[win] {
		t.Errorf("stored revision 2 = %v, want the winner's: %s by %s", stored, chosen[win], agents[win].handle)
	}
	// The loser's key was not claimed: the same key with the revision it lost to is a
	// new proposal and not an idempotency conflict.
	retry := w.do(t, post(revisionsPath(subject), agents[lose].token, keys[lose], proposal(2, chosen[lose]))).
		success(t, "the loser again", "cohivela.decision.proposed.v1")
	if retry["revision_no"] != float64(3) {
		t.Errorf("the loser again = %v, want revision 3", retry)
	}
}
