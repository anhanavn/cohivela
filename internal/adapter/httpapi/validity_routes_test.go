package httpapi

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// The tests of the validity routes of 09 §9.4 run the whole handler over HTTP against
// real PostgreSQL, like those of the tenancy, task and decision routes, with the fake
// issuer for the people, and assert in the same form (TEST-E2E-06, TEST-E2E-07).
// Declaring and validating are step-up routes, so they are called with fresh logins.
// The documents are compared with what the CLI's --json prints for the same values,
// which are built from the wire package that both share.

// validityCanary is put in every content field the validity routes take, a label and
// a rationale, and in the dependency keys, which are identifiers but are never put in
// an error detail; it must appear in no error body and no log line (TEST-NEG-08).
const validityCanary = "canary-6e2f9b13-validity-content"

// validityStart is the time of the validity service of validityAPI, which no request
// moves: a time the system clock never has, so that a default that is taken from
// another clock is seen.
var validityStart = time.Date(2030, 5, 6, 7, 8, 9, 123456000, time.UTC)

// validityAPI is a decisionAPI whose handler runs a validity service on a clock of its
// own, which the test moves, so that the times of declarations, versions, validations
// and items are exact, together with the same service for seeding through the
// services as the person.
type validityAPI struct {
	*decisionAPI
	vclk  *manualClock
	world validityWorld
}

func newValidityAPI(t *testing.T) *validityAPI {
	t.Helper()
	d := newDecisionAPI(t)
	vclk := &manualClock{t: validityStart}
	vsvc := validity.NewService(d.pool, vclk, ids.UUIDv7{})
	svc := *d.f.svc
	svc.Validity = vsvc
	f := d.f
	f.svc = &svc
	d.srv, d.logs = f.idServer(t, d.iss, d.clk)
	return &validityAPI{decisionAPI: d, vclk: vclk, world: validityWorld{decisions: d.f.svc.Decisions, validity: vsvc, human: d.f.human}}
}

// validityWorld drives the services of one workspace as its person, to set up what a
// route is then asked about.
type validityWorld struct {
	decisions *decision.Service
	validity  *validity.Service
	human     tenancy.Actor
}

// artifact is the hash of the n-th version of some external artifact.
func artifact(n int) [32]byte { return sha256.Sum256(fmt.Appendf(nil, "artifact %d", n)) }

// accepted proposes the revision after expected of a subject, as the person, and
// accepts it: the first revision when expected is 0.
func (w validityWorld) accepted(t *testing.T, subject string, expected int) decision.ProposeResult {
	t.Helper()
	ctx := postgrestest.Context(t)
	in := decision.ProposeInput{
		SubjectKey: subject, ExpectedLatestRevision: expected, Title: "Cache engine " + validityCanary, Context: "Which cache " + validityCanary,
		Chosen:         decision.Option{Key: decision.OptionKey(fmt.Sprintf("option-%d", expected)), Summary: "Use it", Rationale: "Because " + validityCanary},
		IdempotencyKey: uuid.NewString(),
	}
	if expected == 0 {
		owner := w.human.PrincipalID
		in.OwnerID = &owner
	}
	res, err := w.decisions.Propose(ctx, w.human, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.decisions.Decide(ctx, w.human, decision.DecideInput{
		SubjectKey: subject, RevisionNo: res.RevisionNo, ContentHash: res.ContentHash, Outcome: decision.OutcomeAccept, IdempotencyKey: uuid.NewString(),
	}); err != nil {
		t.Fatal(err)
	}
	return res
}

func (w validityWorld) declare(t *testing.T, subject, dep string) {
	t.Helper()
	if _, err := w.validity.Declare(postgrestest.Context(t), w.human, validity.DeclareInput{SubjectKey: subject, DependencyKey: dep, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
}

// record records the n-th artifact as the next version of dep.
func (w validityWorld) record(t *testing.T, dep string, n int) validity.Version {
	t.Helper()
	v, err := w.validity.RecordVersion(postgrestest.Context(t), w.human, validity.RecordInput{
		DependencyKey: dep, Label: "v" + fmt.Sprint(n) + " " + validityCanary, ContentHash: artifact(n), IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (w validityWorld) validate(t *testing.T, subject string, r decision.ProposeResult, checked ...validity.CheckedVersion) validity.Validation {
	t.Helper()
	v, err := w.validity.Validate(postgrestest.Context(t), w.human, validity.ValidateInput{
		SubjectKey: subject, RevisionNo: r.RevisionNo, ContentHash: r.ContentHash, Result: validity.ResultSupported,
		Rationale: "Checked " + validityCanary, Checked: checked, IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (w validityWorld) scan(t *testing.T) validity.ScanResult {
	t.Helper()
	res, err := w.validity.Scan(postgrestest.Context(t), w.human)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (w validityWorld) items(t *testing.T, state validity.ItemState) []validity.Item {
	t.Helper()
	items, err := w.validity.ListItems(postgrestest.Context(t), w.human, validity.ItemFilter{State: state})
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// openItem leaves one open revalidation item in the workspace: a record whose accepted
// revision a person validated against version 1 of dep, and a version 2 that was
// recorded since, which a scan then routes to the owner.
func (w validityWorld) openItem(t *testing.T, subject, dep string) {
	t.Helper()
	r := w.accepted(t, subject, 0)
	w.declare(t, subject, dep)
	w.record(t, dep, 1)
	w.validate(t, subject, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1})
	w.record(t, dep, 2)
	if got := w.scan(t); got.Created != 1 {
		t.Fatalf("the setup scan = %+v, want one item opened", got)
	}
}

// validityRows is what a request leaves behind in a workspace: the dependency
// catalog, the versions, the declarations, the validations with their checks, the
// revalidation items with their moves and the idempotency keys that were claimed.
type validityRows struct{ dependencies, versions, declarations, validations, checks, items, transitions, keys int }

func (r validityRows) plus(d validityRows) validityRows {
	return validityRows{r.dependencies + d.dependencies, r.versions + d.versions, r.declarations + d.declarations, r.validations + d.validations,
		r.checks + d.checks, r.items + d.items, r.transitions + d.transitions, r.keys + d.keys}
}

func countValidityRows(t *testing.T, pool *pgxpool.Pool, ws uuid.UUID) validityRows {
	t.Helper()
	var n validityRows
	err := postgrestest.In(pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM dependencies WHERE workspace_id = $1),
		(SELECT count(*) FROM dependency_versions WHERE workspace_id = $1),
		(SELECT count(*) FROM decision_dependencies WHERE workspace_id = $1),
		(SELECT count(*) FROM validation_observations WHERE workspace_id = $1),
		(SELECT count(*) FROM validation_checks WHERE workspace_id = $1),
		(SELECT count(*) FROM revalidation_items WHERE workspace_id = $1),
		(SELECT count(*) FROM revalidation_item_transitions WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).
		Scan(&n.dependencies, &n.versions, &n.declarations, &n.validations, &n.checks, &n.items, &n.transitions, &n.keys)
	if err != nil {
		t.Fatalf("count validity rows: %v", err)
	}
	return n
}

func (h *validityAPI) vrows(t *testing.T) validityRows {
	return countValidityRows(t, h.pool, h.f.ws.ID)
}

// wantDelta asserts that the workspace holds the rows before had and delta more, and
// returns the rows it holds.
func (h *validityAPI) wantDelta(t *testing.T, name string, before, delta validityRows) validityRows {
	t.Helper()
	got := h.vrows(t)
	if want := before.plus(delta); got != want {
		t.Errorf("%s: the workspace's validity rows are %+v, want %+v", name, got, want)
	}
	return got
}

// nonHumans are the callers a step-up route refuses before it reads anything.
func (h *validityAPI) nonHumans() []struct{ kind, credential string } {
	return []struct{ kind, credential string }{{"agent", h.f.token.Secret}, {"service", h.robotToken.Secret}}
}

// staleLogins are the logins of the person that a step-up route does not take.
func (h *validityAPI) staleLogins() []struct{ name, credential string } {
	return []struct{ name, credential string }{
		{"a login an hour ago", h.login(offset(-time.Hour))},
		{"an ID token with no auth_time", h.login(nil)},
		{"a login two minutes in the future", h.login(offset(2 * time.Minute))},
	}
}

// The paths of the routes; a key is one percent-encoded segment.
func declarePath(subject string) string     { return decisionPath(subject) + "/dependencies" }
func validationsPath(subject string) string { return decisionPath(subject) + "/validations" }
func versionsPath(dep string) string        { return "/dependencies/" + url.PathEscape(dep) + "/versions" }

const (
	scanPath  = "/revalidation/scan"
	itemsPath = "/revalidation/items"
)

func fieldRule(field, rule string) map[string]string {
	return map[string]string{"field": field, "rule": rule}
}

// requireStepUpMessage is the message of the refusal of a caller that is no person, by
// the step-up check of the adapter.
func requireStepUpMessage(kind string) string {
	return "httpapi.requireStepUp (actor_kind=" + kind + " rule=kind_not_allowed)"
}

func TestIntegrationPOSTDependenciesDeclaresADependencyAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	const subject = "cache:engine/main"
	dep := "contract:reserve-ip-" + validityCanary
	ada := h.f.human.PrincipalID
	h.world.accepted(t, subject, 0)
	rec := h.view(t, subject).Record
	valid := jsonDoc{"dependency_key": dep}
	post := func(credential, subject string, body jsonDoc, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: declarePath(subject), credential: credential, keys: keys, body: body.String()})
	}
	before := h.vrows(t)

	// An agent or a service is refused by the step-up check of the adapter, before
	// anything of the request is read, and nothing is declared.
	for _, c := range h.nonHumans() {
		doc := post(c.credential, subject, valid, uuid.NewString()).
			failure(t, c.kind+" declares", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
		if want := requireStepUpMessage(c.kind); doc.Error.Message != want {
			t.Errorf("%s declares: message = %q, want %q", c.kind, doc.Error.Message, want)
		}
		h.do(t, request{method: http.MethodPost, path: declarePath(subject), credential: c.credential, body: "not json", contentType: "text/plain", query: "x=1"}).
			failure(t, c.kind+" declares, with a request that is not valid", 403, "forbidden", map[string]string{"rule": "kind_not_allowed"})
	}
	h.wantDelta(t, "an agent or a service declares", before, validityRows{})

	// A person whose login is stale is told to log in again, and nothing is declared.
	for _, lg := range h.staleLogins() {
		post(lg.credential, subject, valid, uuid.NewString()).recentLogin(t, "declare with "+lg.name)
		h.do(t, request{method: http.MethodPost, path: declarePath(subject), credential: lg.credential, body: "not json", contentType: "text/plain", query: "x=1"}).
			recentLogin(t, "declare with "+lg.name+", with a request that is not valid")
	}
	h.wantDelta(t, "a stale login", before, validityRows{})

	// A person with a fresh login declares.
	key := uuid.NewString()
	first := post(h.fresh(), subject, valid, key)
	doc := first.success(t, "declare", "cohivela.dependency.declared.v1")
	wantKeys(t, "declare", doc, "schema", "idempotency_key", "decision_id", "dependency_key", "declared_by", "declared_at")
	if doc["idempotency_key"] != key || doc["decision_id"] != rec.ID.String() || doc["dependency_key"] != dep || doc["declared_by"] != ada.String() {
		t.Errorf("declare = %s", first.body)
	}
	declared := validity.Declaration{DecisionID: rec.ID, DependencyKey: dep, DeclaredBy: ada, DeclaredAt: validityStart}
	if want := asDocument(t, wire.NewDeclared(declared, key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/decisions/{subject}/dependencies" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	after := h.wantDelta(t, "the first call", before, validityRows{dependencies: 1, declarations: 1, keys: 1})

	// A replay is a 200 with the same document, however much time has passed, and not
	// a second declaration; the same key for another dependency is refused.
	h.vclk.advance(time.Hour)
	replay := post(h.fresh(), subject, valid, key)
	replay.success(t, "replay", "cohivela.dependency.declared.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantDelta(t, "replay", after, validityRows{})
	post(h.fresh(), subject, valid.with("dependency_key", "contract:other"), key).
		failure(t, "the same key, another dependency", 409, "idempotency_conflict", nil)
	h.wantDelta(t, "the same key, another dependency", after, validityRows{})

	// A dependency that is declared already is a conflict, whatever the key, and the
	// key is not claimed.
	post(h.fresh(), subject, valid, uuid.NewString()).
		failure(t, "a dependency declared twice", 409, "conflict", map[string]string{"rule": "already_declared"})
	h.wantDelta(t, "a dependency declared twice", after, validityRows{})

	// A request that is not valid changes nothing, and no error echoes the content.
	for _, tc := range []struct {
		name        string
		body        jsonDoc
		field, rule string
	}{
		{"no dependency key", valid.with("dependency_key", absent), "dependency_key", "required"},
		{"an empty dependency key", valid.with("dependency_key", ""), "dependency_key", "required"},
		{"a null dependency key", valid.with("dependency_key", nil), "dependency_key", "required"},
		{"a dependency key that is not one", valid.with("dependency_key", "Bad Key "+validityCanary), "dependency_key", "format"},
		{"a dependency key that is too long", valid.with("dependency_key", strings.Repeat("k", 129)), "dependency_key", "format"},
		{"a dependency key that was encoded", valid.with("dependency_key", "a%2Fb"), "dependency_key", "format"},
		{"a field that does not exist", valid.with("note", validityCanary), "body", "malformed"},
		{"a field of another route", valid.with("label", "v1"), "body", "malformed"},
		{"a dependency key that is a number", valid.with("dependency_key", 5), "body", "malformed"},
	} {
		res := post(h.fresh(), subject, tc.body, uuid.NewString())
		res.failure(t, tc.name, 400, "invalid", fieldRule(tc.field, tc.rule))
		if strings.Contains(res.body, validityCanary) {
			t.Errorf("%s: the error holds content: %s", tc.name, res.body)
		}
	}
	// The subject is the service's check, and a record the workspace lacks is not found.
	for name, bad := range map[string]string{"a subject with a capital": "Bad%20Key", "a subject that is too long": strings.Repeat("k", 129), "a subject that was encoded twice": "a%252Fb"} {
		h.do(t, jsonPost("/decisions/"+bad+"/dependencies", h.fresh(), uuid.NewString(), valid.String())).
			failure(t, name, 400, "invalid", fieldRule("subject_key", "format"))
	}
	post(h.fresh(), "no/record", valid, uuid.NewString()).
		failure(t, "a subject with no record", 404, "not_found", map[string]string{"rule": "no_record_for_subject"})
	h.wantDelta(t, "the requests that are not valid", after, validityRows{})

	if strings.Contains(h.logs.String(), validityCanary) {
		t.Errorf("the log holds a key or content:\n%s", h.logs)
	}
}

func TestIntegrationPOSTVersionsRecordsAVersionAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	dep := "contract:reserve-ip-" + validityCanary
	ada, robot := h.f.human.PrincipalID, h.robot.ID
	valid := jsonDoc{"label": "v1 " + validityCanary, "content_hash": wire.Hex(artifact(1))}
	post := func(credential string, body jsonDoc, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: versionsPath(dep), credential: credential, keys: keys, body: body.String()})
	}
	before := h.vrows(t)

	// An agent is refused by the service, and nothing is recorded.
	post(h.f.token.Secret, valid, uuid.NewString()).
		failure(t, "an agent records", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	h.wantDelta(t, "an agent records", before, validityRows{})

	// A person records with a login that is stale: recording is no step-up operation.
	// The time the version was observed is the service's now when none is given.
	key := uuid.NewString()
	first := post(h.login(offset(-time.Hour)), valid, key)
	doc := first.success(t, "record", "cohivela.dependency.version.v1")
	wantKeys(t, "record", doc, "schema", "idempotency_key", "dependency_key", "seq", "label", "content_hash", "observed_at", "source", "recorded_by", "recorded_at")
	version := validity.Version{DependencyKey: dep, Seq: 1, Label: "v1 " + validityCanary, ContentHash: artifact(1), ObservedAt: validityStart,
		Source: validity.SourceManual, RecordedBy: ada, RecordedAt: validityStart}
	if doc["idempotency_key"] != key || doc["seq"] != float64(1) || doc["source"] != "manual" || doc["content_hash"] != wire.Hex(artifact(1)) {
		t.Errorf("record = %s", first.body)
	}
	if want := asDocument(t, wire.NewVersion(version, key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's, or its observed_at is not the injected clock's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/dependencies/{key}/versions" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	after := h.wantDelta(t, "the first call", before, validityRows{dependencies: 1, versions: 1, keys: 1})

	// A replay is a 200 with the same document, though the clock has moved on and
	// the default time of a new request would differ, and not a second version; the
	// same key for another version, or with the time given, is refused.
	h.vclk.advance(time.Hour)
	replay := post(h.fresh(), valid, key)
	replay.success(t, "replay", "cohivela.dependency.version.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantDelta(t, "replay", after, validityRows{})
	post(h.fresh(), valid.with("label", "Another label"), key).
		failure(t, "the same key, another label", 409, "idempotency_conflict", nil)
	post(h.fresh(), valid.with("observed_at", validityStart.Format(time.RFC3339Nano)), key).
		failure(t, "the same key, with the time given", 409, "idempotency_conflict", nil)
	h.wantDelta(t, "the same key, another request", after, validityRows{})

	// A person with any login and a service record, each as the next version.
	for i, c := range []struct {
		who, credential string
		by              uuid.UUID
	}{
		{"a person with a fresh login", h.fresh(), ada},
		{"a person whose ID token has no auth_time", h.login(nil), ada},
		{"a service", h.robotToken.Secret, robot},
	} {
		h.vclk.advance(time.Minute)
		d := post(c.credential, valid.with("content_hash", wire.Hex(artifact(i+2))), uuid.NewString()).success(t, c.who, "cohivela.dependency.version.v1")
		if d["seq"] != float64(i+2) || d["recorded_by"] != c.by.String() || d["dependency_key"] != dep ||
			!parseTime(t, d["observed_at"]).Equal(h.vclk.Now()) || !parseTime(t, d["recorded_at"]).Equal(h.vclk.Now()) {
			t.Errorf("%s: record = %v, want version %d by the caller, observed and recorded at the clock's time %v", c.who, d, i+2, h.vclk.Now())
		}
	}
	// The time the client gives is kept, in UTC and to the microsecond, with the source.
	h.vclk.advance(time.Minute)
	given := post(h.fresh(), valid.with("content_hash", wire.Hex(artifact(5)), "observed_at", "2026-03-04T05:06:07.123456789+07:00", "source", "fixture"), uuid.NewString()).
		success(t, "a time and a source", "cohivela.dependency.version.v1")
	if given["seq"] != float64(5) || given["observed_at"] != "2026-03-03T22:06:07.123456Z" || given["source"] != "fixture" ||
		!parseTime(t, given["recorded_at"]).Equal(h.vclk.Now()) {
		t.Errorf("a time and a source = %v, want seq 5 observed at 2026-03-03T22:06:07.123456Z from the fixture source, recorded now", given)
	}
	// A time with no fraction and one with a zone of Z are times too.
	for name, at := range map[string]string{"no fraction": "2026-03-04T05:06:07Z", "an offset": "2026-03-04T05:06:07-01:30", "nanoseconds": "2026-03-04T05:06:07.000000001Z"} {
		post(h.fresh(), valid.with("observed_at", at), uuid.NewString()).success(t, name, "cohivela.dependency.version.v1")
	}
	// The same hash may come again under a new sequence.
	again := post(h.fresh(), valid, uuid.NewString()).success(t, "the first hash again", "cohivela.dependency.version.v1")
	if again["seq"] != float64(9) || again["content_hash"] != wire.Hex(artifact(1)) {
		t.Errorf("the first hash again = %v, want seq 9", again)
	}
	after = h.vrows(t)

	// A request that is not valid changes nothing, and no error echoes what was sent.
	for _, tc := range []struct {
		name        string
		body        jsonDoc
		field, rule string
		bad         string // a value the error must not echo
	}{
		{"no label", valid.with("label", absent), "label", "required", ""},
		{"an empty label", valid.with("label", ""), "label", "required", ""},
		{"a null label", valid.with("label", nil), "label", "required", ""},
		{"a label that is too long", valid.with("label", strings.Repeat("l", 201)+validityCanary), "label", "max_chars", ""},
		{"no content hash", valid.with("content_hash", absent), "content_hash", "required", ""},
		{"an empty content hash", valid.with("content_hash", ""), "content_hash", "required", ""},
		{"a content hash that is not hex", valid.with("content_hash", strings.Repeat("zz", 32)), "content_hash", "hex_sha256", "zzzz"},
		{"a content hash that is too short", valid.with("content_hash", "abcd"), "content_hash", "hex_sha256", "abcd"},
		{"a content hash that is too long", valid.with("content_hash", wire.Hex(artifact(1))+"ab"), "content_hash", "hex_sha256", wire.Hex(artifact(1)) + "ab"},
		{"a content hash of zeros", valid.with("content_hash", strings.Repeat("0", 64)), "content_hash", "required", ""},
		{"a time that is a word", valid.with("observed_at", "yesterday-"+validityCanary), "observed_at", "rfc3339", "yesterday"},
		{"a date with no time", valid.with("observed_at", "2026-03-04"), "observed_at", "rfc3339", "2026-03-04"},
		{"a time with a space", valid.with("observed_at", "2026-03-04 05:06:07Z"), "observed_at", "rfc3339", "05:06:07"},
		{"a time with no zone", valid.with("observed_at", "2026-03-04T05:06:07"), "observed_at", "rfc3339", "05:06:07"},
		{"a time with a zone in lowercase", valid.with("observed_at", "2026-03-04t05:06:07z"), "observed_at", "rfc3339", "05:06:07"},
		{"a time with no separators", valid.with("observed_at", "20260304T050607Z"), "observed_at", "rfc3339", "050607"},
		{"a month that is not one", valid.with("observed_at", "2026-13-04T05:06:07Z"), "observed_at", "rfc3339", "2026-13"},
		{"a day that is not one", valid.with("observed_at", "2026-02-30T05:06:07Z"), "observed_at", "rfc3339", "2026-02-30"},
		{"an empty time", valid.with("observed_at", ""), "observed_at", "rfc3339", ""},
		{"the zero time", valid.with("observed_at", "0001-01-01T00:00:00Z"), "observed_at", "zero_time", "0001"},
		{"a time that is a number", valid.with("observed_at", 1700000000), "body", "malformed", ""},
		{"a source that does not exist", valid.with("source", "import-"+validityCanary), "source", "manual_or_fixture", "import-"},
		{"a source in capitals", valid.with("source", "Manual"), "source", "manual_or_fixture", ""},
		{"a field that does not exist", valid.with("note", validityCanary), "body", "malformed", ""},
		{"the key of the path", valid.with("dependency_key", dep), "body", "malformed", ""},
		{"a label that is a number", valid.with("label", 5), "body", "malformed", ""},
	} {
		res := post(h.fresh(), tc.body, uuid.NewString())
		res.failure(t, tc.name, 400, "invalid", fieldRule(tc.field, tc.rule))
		if strings.Contains(res.body, validityCanary) || (tc.bad != "" && strings.Contains(res.body, tc.bad)) {
			t.Errorf("%s: the error holds what the client sent: %s", tc.name, res.body)
		}
	}
	// The dependency key is the service's check, read after the document, which is
	// checked first.
	for name, bad := range map[string]string{"a key with a capital": "Bad%20Key", "a key that is too long": strings.Repeat("k", 129), "a key that was encoded twice": "a%252Fb"} {
		h.do(t, jsonPost("/dependencies/"+bad+"/versions", h.fresh(), uuid.NewString(), valid.String())).
			failure(t, name, 400, "invalid", fieldRule("dependency_key", "format"))
	}
	h.do(t, jsonPost("/dependencies/Bad%20Key/versions", h.fresh(), uuid.NewString(), valid.with("label", absent).String())).
		failure(t, "a key that is not one, with a document that is not valid", 400, "invalid", fieldRule("label", "required"))
	h.wantDelta(t, "the requests that are not valid", after, validityRows{})

	// A version of another dependency starts its own sequence.
	other := h.do(t, jsonPost(versionsPath("contract:other"), h.fresh(), uuid.NewString(), valid.String())).success(t, "another dependency", "cohivela.dependency.version.v1")
	if other["seq"] != float64(1) || other["dependency_key"] != "contract:other" {
		t.Errorf("another dependency = %v, want seq 1", other)
	}
	if strings.Contains(h.logs.String(), validityCanary) {
		t.Errorf("the log holds a key or content:\n%s", h.logs)
	}
}

// TestIntegrationTheDependencyKeyOfAPathIsOneEncodedSegment: a key has "/" and ":" in
// it, and each is one percent-encoded segment of the path, in any spelling of the
// escapes; a "/" that is not encoded makes another path, which is no route.
func TestIntegrationTheDependencyKeyOfAPathIsOneEncodedSegment(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	valid := jsonDoc{"label": "v1", "content_hash": wire.Hex(artifact(1))}
	for _, key := range []string{"contract:reserve-ip", "libs/a//b", "docs/../x", "/leading", "trailing/", ":x:", "x/:/y", "a.b_c-d"} {
		for i, spelling := range []string{url.PathEscape(key), fullEscape(key)} {
			d := h.do(t, jsonPost("/dependencies/"+spelling+"/versions", h.fresh(), uuid.NewString(), valid.String())).
				success(t, "record as "+spelling, "cohivela.dependency.version.v1")
			if d["dependency_key"] != key || d["seq"] != float64(i+1) {
				t.Errorf("record as %s = %v, want version %d of %q: either spelling is the one key", spelling, d, i+1, key)
			}
		}
	}
	// A key that is encoded twice is a key with a "%" in it, which no key has.
	h.do(t, jsonPost("/dependencies/contract%253Aa/versions", h.fresh(), uuid.NewString(), valid.String())).
		failure(t, "a key encoded twice", 400, "invalid", fieldRule("dependency_key", "format"))
	// A "/" that is not encoded makes more segments, and no route has them: it is
	// not_found after authentication, and the one 401 before it.
	before := h.vrows(t)
	for _, path := range []string{"/dependencies/contract/a/versions", "/dependencies/contract:a", "/dependencies/versions"} {
		h.do(t, jsonPost(path, h.fresh(), uuid.NewString(), valid.String())).
			failure(t, "POST "+path, 404, "not_found", map[string]string{"rule": "no_such_route"})
		if res := h.do(t, request{method: http.MethodPost, path: path}); res.status != 401 || res.body != unauthenticatedBody {
			t.Errorf("POST %s without a credential = %d %s, want the one 401", path, res.status, res.body)
		}
	}
	h.wantDelta(t, "the paths that are no route", before, validityRows{})
}

func TestIntegrationPOSTValidationsRecordsAHumanValidationAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	const subject = "cache:engine/main"
	depA, depB := "contract:reserve-ip-"+validityCanary, "contract:billing-api-"+validityCanary
	ada := h.f.human.PrincipalID
	r1 := h.world.accepted(t, subject, 0)
	h.world.declare(t, subject, depA)
	h.world.declare(t, subject, depB)
	h.world.record(t, depA, 1)
	a2 := h.world.record(t, depA, 2)
	b1 := h.world.record(t, depB, 3)
	rec := h.view(t, subject).Record
	checks := []jsonDoc{{"dependency_key": depA, "seq": 2}, {"dependency_key": depB, "seq": 1}}
	valid := jsonDoc{"revision_no": 1, "content_hash": wire.Hex(r1.ContentHash), "result": "supported", "checks": checks, "rationale": "Checked " + validityCanary}
	post := func(credential, subject string, body jsonDoc, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: validationsPath(subject), credential: credential, keys: keys, body: body.String()})
	}
	before := h.vrows(t)

	// An agent or a service is refused by the step-up check of the adapter, before
	// anything of the request is read, and nothing is recorded.
	for _, c := range h.nonHumans() {
		doc := post(c.credential, subject, valid, uuid.NewString()).
			failure(t, c.kind+" validates", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
		if want := requireStepUpMessage(c.kind); doc.Error.Message != want {
			t.Errorf("%s validates: message = %q, want %q", c.kind, doc.Error.Message, want)
		}
		h.do(t, request{method: http.MethodPost, path: validationsPath(subject), credential: c.credential, body: "not json", contentType: "text/plain", query: "x=1"}).
			failure(t, c.kind+" validates, with a request that is not valid", 403, "forbidden", map[string]string{"rule": "kind_not_allowed"})
	}
	h.wantDelta(t, "an agent or a service validates", before, validityRows{})

	// A person whose login is stale is told to log in again, and nothing is recorded.
	for _, lg := range h.staleLogins() {
		post(lg.credential, subject, valid, uuid.NewString()).recentLogin(t, "validate with "+lg.name)
		h.do(t, request{method: http.MethodPost, path: validationsPath(subject), credential: lg.credential, body: "not json", contentType: "text/plain", query: "x=1"}).
			recentLogin(t, "validate with "+lg.name+", with a request that is not valid")
	}
	h.wantDelta(t, "a stale login", before, validityRows{})

	// A person with a fresh login validates; the checks come back in the order of the
	// dependency keys, each with the hash of the version it checked.
	key := uuid.NewString()
	first := post(h.fresh(), subject, valid, key)
	doc := first.success(t, "validate", "cohivela.validation.v1")
	wantKeys(t, "validate", doc, "schema", "idempotency_key", "id", "decision_id", "revision_no", "content_hash", "result", "rationale", "validated_by", "validated_at", "checks")
	id, err := uuid.Parse(fmt.Sprint(doc["id"]))
	if err != nil {
		t.Fatalf("id %v is not a UUID", doc["id"])
	}
	validation := validity.Validation{ID: id, DecisionID: rec.ID, RevisionNo: 1, ContentHash: r1.ContentHash, Result: validity.ResultSupported,
		Rationale: "Checked " + validityCanary, ValidatedBy: ada, ValidatedAt: validityStart,
		Checks: []validity.Check{{DependencyKey: depB, Seq: 1, ContentHash: b1.ContentHash}, {DependencyKey: depA, Seq: 2, ContentHash: a2.ContentHash}}}
	if want := asDocument(t, wire.NewValidation(validation, key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/decisions/{subject}/validations" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	after := h.wantDelta(t, "the first call", before, validityRows{validations: 1, checks: 2, keys: 1})

	// A replay is a 200 with the same document, and not a second validation; the same
	// key for another result is refused.
	h.vclk.advance(time.Hour)
	replay := post(h.fresh(), subject, valid, key)
	replay.success(t, "replay", "cohivela.validation.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantDelta(t, "replay", after, validityRows{})
	post(h.fresh(), subject, valid.with("result", "unsupported"), key).
		failure(t, "the same key, another result", 409, "idempotency_conflict", nil)
	h.wantDelta(t, "the same key, another result", after, validityRows{})

	// The order of the checks is not part of the request; the other results are valid.
	reversed := valid.with("checks", []jsonDoc{checks[1], checks[0]}, "result", "uncertain")
	d := post(h.fresh(), subject, reversed, uuid.NewString()).success(t, "the checks reversed, uncertain", "cohivela.validation.v1")
	if d["result"] != "uncertain" || !reflect.DeepEqual(d["checks"], doc["checks"]) || !parseTime(t, d["validated_at"]).Equal(h.vclk.Now()) {
		t.Errorf("the checks reversed, uncertain = %v, want the checks of the first document and the clock's time", d)
	}
	d = post(h.fresh(), subject, valid.with("result", "unsupported"), uuid.NewString()).success(t, "unsupported", "cohivela.validation.v1")
	if d["result"] != "unsupported" {
		t.Errorf("unsupported = %v", d)
	}
	after = h.wantDelta(t, "the other results", after, validityRows{validations: 2, checks: 4, keys: 2})

	// A request that is not valid changes nothing, and no error echoes what was sent.
	zeros := strings.Repeat("0", 64)
	undeclared := "contract:undeclared-" + validityCanary
	for _, tc := range []struct {
		name        string
		body        jsonDoc
		field, rule string
		bad         string // a value the error must not echo
	}{
		{"no revision", valid.with("revision_no", absent), "revision_no", "required", ""},
		{"a null revision", valid.with("revision_no", nil), "revision_no", "required", ""},
		{"a revision of 0", valid.with("revision_no", 0), "revision_no", "min_1", ""},
		{"a negative revision", valid.with("revision_no", -1), "revision_no", "min_1", ""},
		{"a revision beyond the column", valid.with("revision_no", 3000000000), "revision_no", "max_int32", ""},
		{"a revision with a fraction", valid.with("revision_no", 1.5), "body", "malformed", ""},
		{"a revision that is a string", valid.with("revision_no", "1"), "body", "malformed", ""},
		{"no content hash", valid.with("content_hash", absent), "content_hash", "required", ""},
		{"an empty content hash", valid.with("content_hash", ""), "content_hash", "required", ""},
		{"a content hash that is not hex", valid.with("content_hash", strings.Repeat("zz", 32)), "content_hash", "hex_sha256", "zzzz"},
		{"a content hash that is too short", valid.with("content_hash", "abcd"), "content_hash", "hex_sha256", "abcd"},
		{"a content hash of zeros", valid.with("content_hash", zeros), "content_hash", "required", ""},
		{"no result", valid.with("result", absent), "result", "required", ""},
		{"an empty result", valid.with("result", ""), "result", "required", ""},
		{"a result that does not exist", valid.with("result", "approved-"+validityCanary), "result", "supported_uncertain_or_unsupported", "approved-"},
		{"a result in capitals", valid.with("result", "SUPPORTED"), "result", "supported_uncertain_or_unsupported", ""},
		{"no rationale", valid.with("rationale", absent), "rationale", "required", ""},
		{"an empty rationale", valid.with("rationale", ""), "rationale", "required", ""},
		{"a rationale that is too long", valid.with("rationale", strings.Repeat("r", 8192)+validityCanary), "rationale", "max_bytes", ""},
		{"a check with no dependency key", valid.with("checks", []jsonDoc{{"seq": 2}}), "checks.dependency_key", "required", ""},
		{"a check with an empty dependency key", valid.with("checks", []jsonDoc{{"dependency_key": "", "seq": 2}}), "checks.dependency_key", "required", ""},
		{"a check that is null", valid.with("checks", []any{nil}), "checks.dependency_key", "required", ""},
		{"a check with no sequence", valid.with("checks", []jsonDoc{{"dependency_key": depA}}), "checks.seq", "required", ""},
		{"a check with a null sequence", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": nil}}), "checks.seq", "required", ""},
		{"a check with a sequence of 0", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": 0}}), "checks.seq", "min_1", ""},
		{"a check with a negative sequence", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": -1}}), "checks.seq", "min_1", ""},
		{"a check with a sequence beyond the column", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": 3000000000}}), "checks.seq", "max_int32", ""},
		{"a check with a dependency key that is not one", valid.with("checks", []jsonDoc{{"dependency_key": "Bad Key " + validityCanary, "seq": 2}}), "checks.dependency_key", "format", ""},
		{"two checks of one dependency", valid.with("checks", []jsonDoc{checks[0], checks[0], checks[1]}), "checks.dependency_key", "duplicate_dependency", ""},
		{"a check of a dependency that is not declared", valid.with("checks", append([]jsonDoc{{"dependency_key": undeclared, "seq": 1}}, checks...)), "checks", "not_declared", undeclared},
		{"a declared dependency with no check", valid.with("checks", []jsonDoc{checks[0]}), "checks", "declared_dependency_missing", ""},
		{"no checks of declared dependencies", valid.with("checks", absent), "checks", "declared_dependency_missing", ""},
		{"a check with a field that does not exist", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": 2, "content_hash": zeros}, checks[1]}), "body", "malformed", ""},
		{"checks that are not a list", valid.with("checks", validityCanary), "body", "malformed", ""},
		{"a check with a sequence that is a string", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": "2"}}), "body", "malformed", ""},
		{"a field that does not exist", valid.with("note", validityCanary), "body", "malformed", ""},
		{"a field of the path", valid.with("subject_key", subject), "body", "malformed", ""},
	} {
		res := post(h.fresh(), subject, tc.body, uuid.NewString())
		res.failure(t, tc.name, 400, "invalid", fieldRule(tc.field, tc.rule))
		if strings.Contains(res.body, validityCanary) || (tc.bad != "" && strings.Contains(res.body, tc.bad)) {
			t.Errorf("%s: the error holds what the client sent: %s", tc.name, res.body)
		}
	}
	for name, bad := range map[string]string{"a subject with a capital": "Bad%20Key", "a subject that is too long": strings.Repeat("k", 129)} {
		h.do(t, jsonPost("/decisions/"+bad+"/validations", h.fresh(), uuid.NewString(), valid.String())).
			failure(t, name, 400, "invalid", fieldRule("subject_key", "format"))
	}
	h.wantDelta(t, "the requests that are not valid", after, validityRows{})

	// A validation of what is no longer so is a conflict, and the person has to look
	// again: a version that is not the latest, a revision that is not the accepted one
	// and a hash of other content.
	other := r1.ContentHash
	other[0] ^= 0xff
	for _, tc := range []struct {
		name    string
		body    jsonDoc
		details map[string]string
	}{
		{"a version that is not the latest", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": 1}, checks[1]}),
			map[string]string{"rule": "not_latest_version", "checked_seq": "1", "latest_seq": "2"}},
		{"a version from the future", valid.with("checks", []jsonDoc{{"dependency_key": depA, "seq": 9}, checks[1]}),
			map[string]string{"rule": "not_latest_version", "checked_seq": "9", "latest_seq": "2"}},
		{"a revision that is not the accepted one", valid.with("revision_no", 2),
			map[string]string{"rule": "not_accepted_revision", "revision_no": "2", "accepted_revision": "1"}},
		{"a hash of other content", valid.with("content_hash", wire.Hex(other)), map[string]string{"field": "content_hash", "rule": "content_changed"}},
	} {
		res := post(h.fresh(), subject, tc.body, uuid.NewString())
		res.failure(t, tc.name, 409, "revision_conflict", tc.details)
		if strings.Contains(res.body, validityCanary) {
			t.Errorf("%s: the error holds content: %s", tc.name, res.body)
		}
	}
	post(h.fresh(), "no/record", valid, uuid.NewString()).
		failure(t, "a subject with no record", 404, "not_found", map[string]string{"rule": "no_record_for_subject"})
	h.wantDelta(t, "the conflicts", after, validityRows{})

	// A replay does not look at the versions again, but a new request does: with a
	// version recorded since, the first request is a replay and the same document
	// under a new key is stale.
	h.vclk.advance(time.Hour)
	h.world.record(t, depA, 7)
	after = h.wantDelta(t, "a version recorded since", after, validityRows{versions: 1, keys: 1})
	replay = post(h.fresh(), subject, valid, key)
	replay.success(t, "a replay after a new version", "cohivela.validation.v1")
	if replay.body != first.body {
		t.Errorf("a replay after a new version = %s, want the first document %s", replay.body, first.body)
	}
	post(h.fresh(), subject, valid, uuid.NewString()).
		failure(t, "the same request under a new key", 409, "revision_conflict", map[string]string{"rule": "not_latest_version", "checked_seq": "2", "latest_seq": "3"})
	h.wantDelta(t, "the stale request", after, validityRows{})

	// A record that declares nothing is validated with no checks, and the document
	// lists none; a declared dependency that has no version cannot be checked.
	h.world.accepted(t, "docs/plain", 0)
	plain := h.world.accepted(t, "docs/unrecorded", 0)
	h.world.declare(t, "docs/unrecorded", "contract:unrecorded")
	plainDoc := jsonDoc{"revision_no": 1, "content_hash": wire.Hex(h.view(t, "docs/plain").Revisions[0].ContentHash), "result": "supported", "rationale": "Nothing to check"}
	empty := post(h.fresh(), "docs/plain", plainDoc, uuid.NewString()).success(t, "a record that declares nothing", "cohivela.validation.v1")
	if got, ok := empty["checks"].([]any); !ok || len(got) != 0 {
		t.Errorf("a record that declares nothing: checks = %v, want an empty list", empty["checks"])
	}
	unrecorded := jsonDoc{"revision_no": 1, "content_hash": wire.Hex(plain.ContentHash), "result": "supported", "rationale": "Nothing to check"}
	post(h.fresh(), "docs/unrecorded", unrecorded, uuid.NewString()).
		failure(t, "a declared dependency with no version", 400, "invalid", fieldRule("checks", "no_version_recorded"))
	post(h.fresh(), "docs/unrecorded", unrecorded.with("checks", []jsonDoc{{"dependency_key": "contract:unrecorded", "seq": 1}}), uuid.NewString()).
		failure(t, "a check of a declared dependency with no version", 400, "invalid", fieldRule("checks", "no_version_recorded"))

	if strings.Contains(h.logs.String(), validityCanary) {
		t.Errorf("the log holds a key or content:\n%s", h.logs)
	}
}

func TestIntegrationPOSTScanRoutesChangesToOwnersAndTakesNoBodyOrKey(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	const dep = "contract:reserve-ip"
	// Two records have a validation against version 1 of the dependency, and a version
	// 2 was recorded since; a third declares nothing.
	r1 := h.world.accepted(t, "cache/one", 0)
	r2 := h.world.accepted(t, "cache/two", 0)
	h.world.accepted(t, "cache/three", 0)
	for _, s := range []string{"cache/one", "cache/two"} {
		h.world.declare(t, s, dep)
	}
	h.world.record(t, dep, 1)
	for s, r := range map[string]decision.ProposeResult{"cache/one": r1, "cache/two": r2} {
		h.world.validate(t, s, r, validity.CheckedVersion{DependencyKey: dep, Seq: 1})
	}
	h.world.record(t, dep, 2)
	// Another workspace has the same state and is never scanned from here.
	other := newFixture(t)
	theirs := validityWorld{decisions: other.svc.Decisions, validity: other.svc.Validity, human: other.human}
	theirs.openItem(t, "cache/one", dep)
	theirOpen := theirs.items(t, "")
	otherBefore := countValidityRows(t, h.pool, other.ws.ID)
	before := h.vrows(t)
	post := func(credential string, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: scanPath, credential: credential, keys: keys})
	}

	// An agent is refused by the service, and nothing is routed.
	post(h.f.token.Secret).failure(t, "an agent scans", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	h.wantDelta(t, "an agent scans", before, validityRows{})

	// The route takes no body and no parameter; each is refused before anything is
	// routed.
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"an empty document", "", `{}`},
		{"a null document", "", `null`},
		{"one space", "", ` `},
		{"a word", "text/plain", `x`},
		{"a request document of another route", "", `{"dependency_key":"contract:x"}`},
	} {
		h.do(t, request{method: http.MethodPost, path: scanPath, credential: h.fresh(), body: tc.body, contentType: tc.contentType}).
			failure(t, "a scan with "+tc.name, 400, "invalid", fieldRule("body", "unexpected"))
	}
	h.do(t, request{method: http.MethodPost, path: scanPath, credential: h.fresh(), query: "force=1"}).
		failure(t, "a scan with a parameter", 400, "invalid", fieldRule("query", "unknown_parameter"))
	h.do(t, request{method: http.MethodPost, path: scanPath, credential: h.fresh(), query: "%zz"}).
		failure(t, "a scan with a query that does not parse", 400, "invalid", fieldRule("query", "malformed"))
	// The query is read before the body (09 §9.4, order of checks).
	h.do(t, request{method: http.MethodPost, path: scanPath, credential: h.fresh(), query: "force=1", body: `{}`}).
		failure(t, "a query before the body", 400, "invalid", fieldRule("query", "unknown_parameter"))
	h.wantDelta(t, "the requests that are not valid", before, validityRows{})

	// A person scans, with a login that is stale: scanning is no step-up operation. The
	// Idempotency-Key header is ignored, a malformed one and two of them included.
	res := post(h.login(offset(-time.Hour)), "has\ttab", uuid.NewString())
	doc := res.success(t, "a scan", "cohivela.revalidation.scan.v1")
	wantKeys(t, "a scan", doc, "schema", "records", "created", "resolved", "obsolete")
	if want := asDocument(t, wire.NewScan(validity.ScanResult{Records: 3, Created: 2})); !reflect.DeepEqual(doc, want) {
		t.Errorf("a scan = %s, want 3 records scanned and 2 items opened", res.body)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/revalidation/scan" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	after := h.wantDelta(t, "the first scan", before, validityRows{items: 2, transitions: 2})
	if got := countValidityRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's validity rows are %+v after a scan here, want %+v", got, otherBefore)
	}

	// A scan is naturally idempotent: the next finds nothing to do, for a service too.
	for _, c := range []struct{ who, credential string }{{"a service", h.robotToken.Secret}, {"a person whose ID token has no auth_time", h.login(nil)}, {"a person", h.fresh()}} {
		d := post(c.credential).success(t, c.who, "cohivela.revalidation.scan.v1")
		if want := asDocument(t, wire.NewScan(validity.ScanResult{Records: 3})); !reflect.DeepEqual(d, want) {
			t.Errorf("%s: a second scan = %v, want nothing to do", c.who, d)
		}
	}
	h.wantDelta(t, "the scans after the first", after, validityRows{})

	// A validation resolves the item of its record at the next scan.
	h.vclk.advance(time.Hour)
	h.world.validate(t, "cache/one", r1, validity.CheckedVersion{DependencyKey: dep, Seq: 2})
	closing := h.vrows(t)
	d := post(h.fresh()).success(t, "a scan after a validation", "cohivela.revalidation.scan.v1")
	if want := asDocument(t, wire.NewScan(validity.ScanResult{Records: 3, Resolved: 1})); !reflect.DeepEqual(d, want) {
		t.Errorf("a scan after a validation = %v, want one item resolved", d)
	}
	closing = h.wantDelta(t, "the scan after a validation", closing, validityRows{transitions: 1})
	// A new accepted revision makes the item of its record obsolete.
	h.vclk.advance(time.Hour)
	h.world.accepted(t, "cache/two", 1)
	closing = h.vrows(t)
	d = post(h.fresh()).success(t, "a scan after a new accepted revision", "cohivela.revalidation.scan.v1")
	if want := asDocument(t, wire.NewScan(validity.ScanResult{Records: 3, Obsolete: 1})); !reflect.DeepEqual(d, want) {
		t.Errorf("a scan after a new accepted revision = %v, want one item obsolete", d)
	}
	h.wantDelta(t, "the scan after a new accepted revision", closing, validityRows{transitions: 1})
	for _, state := range []validity.ItemState{validity.ItemStateResolved, validity.ItemStateObsolete} {
		if got := h.world.items(t, state); len(got) != 1 {
			t.Errorf("the %s items = %d, want 1", state, len(got))
		}
	}
	if got := countValidityRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's validity rows are %+v after the scans here, want %+v", got, otherBefore)
	}
	if got := theirs.items(t, ""); !reflect.DeepEqual(got, theirOpen) {
		t.Errorf("the other workspace's items = %+v, want %+v", got, theirOpen)
	}
}

func TestIntegrationGETItemsListsTheRevalidationItemsOfTheWorkspace(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)

	// Nothing is open yet: an empty list, never null.
	empty := h.do(t, request{method: http.MethodGet, path: itemsPath, credential: h.fresh()}).success(t, "no items", "cohivela.revalidation.items.v1")
	if got, ok := empty["items"].([]any); !ok || len(got) != 0 {
		t.Errorf("no items: items = %v, want an empty list", empty["items"])
	}

	// One item is resolved, one is open and one is obsolete, opened in this order.
	const depA, depB = "contract:reserve-ip", "contract:billing-api"
	r1 := h.world.accepted(t, "cache/one", 0)
	h.world.declare(t, "cache/one", depA)
	h.world.record(t, depA, 1)
	h.world.validate(t, "cache/one", r1, validity.CheckedVersion{DependencyKey: depA, Seq: 1})
	h.world.record(t, depA, 2)
	h.world.scan(t) // opens the item that is resolved below
	h.vclk.advance(time.Minute)
	h.world.validate(t, "cache/one", r1, validity.CheckedVersion{DependencyKey: depA, Seq: 2})
	h.world.scan(t)
	h.vclk.advance(time.Minute)
	h.world.record(t, depA, 3)
	h.world.scan(t) // the item that stays open
	h.vclk.advance(time.Minute)
	r2 := h.world.accepted(t, "cache/two", 0)
	h.world.declare(t, "cache/two", depB)
	h.world.record(t, depB, 4)
	h.world.validate(t, "cache/two", r2, validity.CheckedVersion{DependencyKey: depB, Seq: 1})
	h.world.record(t, depB, 5)
	h.world.scan(t)
	h.vclk.advance(time.Minute)
	h.world.accepted(t, "cache/two", 1)
	h.world.scan(t) // makes the item of cache/two obsolete
	all := h.world.items(t, "")
	var states []string
	for _, it := range all {
		states = append(states, string(it.State))
	}
	if !slices.Equal(states, []string{"resolved", "open", "obsolete"}) {
		t.Fatalf("the items under test are %v, want resolved, open and obsolete in the order they were opened", states)
	}

	// Every kind of caller may list, and a list is no step-up operation. Without a
	// state it is every item, as the CLI lists them.
	want := asDocument(t, wire.NewItems(all))
	for _, c := range h.anyCredential() {
		res := h.do(t, request{method: http.MethodGet, path: itemsPath, credential: c.credential})
		doc := res.success(t, c.who, "cohivela.revalidation.items.v1")
		wantKeys(t, c.who, doc, "schema", "items")
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("%s: the document differs from the CLI's:\n got %v\nwant %v", c.who, doc, want)
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/revalidation/items" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	list, _ := want["items"].([]any)
	for i, e := range list {
		item, _ := e.(map[string]any)
		wantKeys(t, "an item", item, "id", "decision_id", "dependency_key", "accepted_revision_no", "fingerprint", "validated_seq", "latest_seq", "owner_id", "state", "opened_at", "closed_at", "close_rule")
		if opened := (item["state"] == "open"); opened != (item["closed_at"] == nil) || opened != (item["close_rule"] == "") {
			t.Errorf("item %d = %v: closed_at and close_rule are set exactly when it is not open", i, item)
		}
	}

	// ?state filters, and each state is what the service lists for it.
	for _, state := range []validity.ItemState{validity.ItemStateOpen, validity.ItemStateResolved, validity.ItemStateObsolete} {
		doc := h.do(t, request{method: http.MethodGet, path: itemsPath, query: "state=" + string(state), credential: h.f.token.Secret}).
			success(t, "state "+string(state), "cohivela.revalidation.items.v1")
		got, _ := doc["items"].([]any)
		if len(got) != 1 || !reflect.DeepEqual(doc, asDocument(t, wire.NewItems(h.world.items(t, state)))) {
			t.Errorf("state=%s: items = %v, want the one %s item", state, doc["items"], state)
		}
		if item, _ := got[0].(map[string]any); item["state"] != string(state) {
			t.Errorf("state=%s: the item is %v", state, item)
		}
	}

	// The state is one of the three, given once, and the only parameter.
	for _, tc := range []struct{ name, query, field, rule string }{
		{"a state that does not exist", "state=all", "state", "open_resolved_or_obsolete"},
		{"a state in capitals", "state=OPEN", "state", "open_resolved_or_obsolete"},
		{"an empty state", "state=", "state", "open_resolved_or_obsolete"},
		{"a state with no value", "state", "state", "open_resolved_or_obsolete"},
		{"a state with a space", "state=open%20", "state", "open_resolved_or_obsolete"},
		{"a state given twice", "state=open&state=resolved", "state", "repeated"},
		{"a state given twice and the same", "state=open&state=open", "state", "repeated"},
		{"a parameter the route lacks", "limit=1", "query", "unknown_parameter"},
		{"a parameter of another route", "revision_no=1", "query", "unknown_parameter"},
		{"a parameter beside the state", "state=open&page=2", "query", "unknown_parameter"},
		{"a query that does not parse", "%zz", "query", "malformed"},
	} {
		h.do(t, request{method: http.MethodGet, path: itemsPath, query: tc.query, credential: h.fresh()}).
			failure(t, tc.name, 400, "invalid", fieldRule(tc.field, tc.rule))
	}
	// A GET never reads its body.
	h.do(t, request{method: http.MethodGet, path: itemsPath, credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		success(t, "a GET with a body", "cohivela.revalidation.items.v1")

	// The items of another workspace are not listed, with a state or without.
	other := newFixture(t)
	theirs := validityWorld{decisions: other.svc.Decisions, validity: other.svc.Validity, human: other.human}
	theirs.openItem(t, "cache/one", depA)
	for _, query := range []string{"", "state=open"} {
		doc := h.do(t, request{method: http.MethodGet, path: itemsPath, query: query, credential: h.fresh()}).success(t, "with another workspace's items", "cohivela.revalidation.items.v1")
		want := len(all)
		if query != "" {
			want = 1 // the one open item of this workspace
		}
		if got, _ := doc["items"].([]any); len(got) != want {
			t.Errorf("with another workspace's items (%q): %d items, want the %d of this workspace", query, len(got), want)
		}
	}
	if strings.Contains(h.logs.String(), validityCanary) {
		t.Errorf("the log holds a key or content:\n%s", h.logs)
	}
}

// The routes that take a request document, each with a valid one and the name of its
// first field, which a body over the limit fills. Each is keyed.
func validityBodyRoutes() []struct{ name, path, valid, first string } {
	hash := strings.Repeat("ab", 32)
	return []struct{ name, path, valid, first string }{
		{"declare", declarePath("a/b"), `{"dependency_key":"contract:x"}`, "dependency_key"},
		{"record", versionsPath("contract:x"), `{"label":"v1","content_hash":"` + hash + `"}`, "label"},
		{"validate", validationsPath("a/b"), `{"revision_no":1,"content_hash":"` + hash + `","result":"supported","rationale":"ok"}`, "rationale"},
	}
}

func TestIntegrationEveryKeyedValidityRouteNeedsExactlyOneIdempotencyKey(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	before := h.vrows(t)
	for _, rt := range validityBodyRoutes() {
		post := func(name string, keys []string, rule string) {
			res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: keys, body: rt.valid})
			res.failure(t, rt.name+": "+name, 400, "invalid", fieldRule("idempotency_key", rule))
		}
		post("no key", nil, "required")
		post("two key lines", []string{uuid.NewString(), uuid.NewString()}, "repeated")
		// The service checks the format of the one key there is.
		for _, bad := range []string{"", "has\ttab", strings.Repeat("k", 129)} {
			post("a key that is not one", []string{bad}, "printable_ascii_1_128")
		}
		// The checks run in the order of 09 §9.4: the query, then the key, then the body.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), query: "x=1", body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": a query before the key", 400, "invalid", fieldRule("query", "unknown_parameter"))
		res = h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": the key before the body", 400, "invalid", fieldRule("idempotency_key", "required"))
	}
	h.wantDelta(t, "the refused requests", before, validityRows{})
}

func TestIntegrationAValidityRequestDocumentIsDecodedStrictly(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	before := h.vrows(t)
	for _, rt := range validityBodyRoutes() {
		tests := []struct {
			name, contentType, body, rule string
		}{
			{"a field that does not exist", "", strings.TrimSuffix(rt.valid, "}") + `,"canary":"` + validityCanary + `"}`, "malformed"},
			{"a document that is a list", "", `[` + rt.valid + `]`, "malformed"},
			{"syntax that is not JSON", "", `{"` + rt.first + `":`, "malformed"},
			{"a second document", "", rt.valid + rt.valid, "trailing_data"},
			{"text after the document", "", rt.valid + ` x`, "trailing_data"},
			{"no body", "application/json", ``, "empty"},
			{"the wrong content type", "text/plain", rt.valid, "content_type"},
			{"another charset", "application/json; charset=latin1", rt.valid, "content_type"},
			{"a body over 1 MiB", "", `{"` + rt.first + `":"` + strings.Repeat("h", maxBody) + `"}`, "too_large"},
		}
		for _, c := range strictMemberCases(rt.valid, rt.first) {
			tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
		}
		// Inside the checks of a validation, which name the versions a person saw.
		if rt.name == "validate" {
			hash := strings.Repeat("ab", 32)
			head := `{"revision_no":1,"content_hash":"` + hash + `","result":"supported","rationale":"ok","checks":[`
			for _, c := range []strictCase{
				{"a check with its seq twice", head + `{"dependency_key":"contract:x","seq":1,"seq":2}]}`},
				{"a check with a member in capitals", head + `{"dependency_key":"contract:x","Seq":1}]}`},
				{"a check with its key in capitals next to its own", head + `{"dependency_key":"contract:x","DEPENDENCY_KEY":"contract:y","seq":1}]}`},
				{"the revision twice", `{"revision_no":1,"revision_no":2,"content_hash":"` + hash + `","result":"supported","rationale":"ok"}`},
			} {
				tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
			}
		}
		for _, tt := range tests {
			r := jsonPost(rt.path, h.fresh(), uuid.NewString(), tt.body)
			r.contentType = tt.contentType
			res := h.do(t, r)
			doc := res.failure(t, rt.name+": "+tt.name, 400, "invalid", fieldRule("body", tt.rule))
			if strings.Contains(res.body, validityCanary) || len(doc.Error.Message) > 200 {
				t.Errorf("%s: %s: the error echoes the document: %.200s", rt.name, tt.name, res.body)
			}
		}
		// A request with no body and no Content-Type at all.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: []string{uuid.NewString()}})
		res.failure(t, rt.name+": no body and no content type", 400, "invalid", fieldRule("body", "content_type"))
	}
	h.wantDelta(t, "the refused requests", before, validityRows{})
	if strings.Contains(h.logs.String(), validityCanary) {
		t.Errorf("the log holds the document:\n%s", h.logs)
	}
}

func TestIntegrationAnUnknownRouteOrMethodOfTheValidityRoutesIsNotFoundAfterAuthentication(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/decisions/a%2Fb/dependencies"},       // a POST route: there is no list of declarations
		{http.MethodPut, "/decisions/a%2Fb/dependencies"},       // another method
		{http.MethodDelete, "/decisions/a%2Fb/dependencies"},    // a declaration is permanent
		{http.MethodPost, "/decisions/a%2Fb/dependencies/x"},    // no route
		{http.MethodGet, "/decisions/a%2Fb/validations"},        // a POST route: there is no list of validations
		{http.MethodPut, "/decisions/a%2Fb/validations"},        // another method
		{http.MethodPost, "/decisions/a%2Fb/validations/1"},     // no route
		{http.MethodGet, "/dependencies"},                       // there is no list of dependencies
		{http.MethodPost, "/dependencies"},                      // likewise
		{http.MethodGet, "/dependencies/contract%3Ax"},          // a dependency has no path of its own
		{http.MethodGet, "/dependencies/contract%3Ax/versions"}, // a POST route: there is no list of versions
		{http.MethodPut, "/dependencies/contract%3Ax/versions"}, // another method
		{http.MethodPost, "/dependencies/contract%3Ax/versions/1"},
		{http.MethodGet, "/revalidation"},
		{http.MethodPost, "/revalidation"},
		{http.MethodGet, "/revalidation/scan"}, // a POST route
		{http.MethodPut, "/revalidation/scan"},
		{http.MethodPost, "/revalidation/items"}, // a GET route
		{http.MethodDelete, "/revalidation/items"},
		{http.MethodGet, "/revalidation/items/1"},
	} {
		res := h.do(t, request{method: c.method, path: c.path, credential: h.fresh()})
		res.failure(t, c.method+" "+c.path, 404, "not_found", map[string]string{"rule": "no_such_route"})
		// Before authentication it is the one 401, which names no route.
		res = h.do(t, request{method: c.method, path: c.path})
		if res.status != 401 || res.body != unauthenticatedBody {
			t.Errorf("%s %s without a credential = %d %s, want the one 401", c.method, c.path, res.status, res.body)
		}
	}
}

// TestIntegrationADependencyOrRecordOfAnotherWorkspaceIsNotVisible is the
// cross-workspace case of TEST-NEG-01 for the validity routes. A record of another
// workspace is not found, with the caller's kind allowed to do the operation, and
// neither workspace changes. A dependency has no existence of its own across
// workspaces: each has its catalog, so the key of another workspace's dependency is
// not declared here, and a version recorded here starts at 1.
func TestIntegrationADependencyOrRecordOfAnotherWorkspaceIsNotVisible(t *testing.T) {
	t.Parallel()
	h := newValidityAPI(t)
	other := newFixture(t)
	theirs := validityWorld{decisions: other.svc.Decisions, validity: other.svc.Validity, human: other.human}
	const theirSubject, shared = "theirs/subject", "contract:shared"
	theirRecord := theirs.accepted(t, theirSubject, 0)
	theirs.declare(t, theirSubject, shared)
	theirs.record(t, shared, 1)
	theirs.record(t, shared, 2)
	mine := h.world.accepted(t, "mine/subject", 0)
	h.world.declare(t, "mine/subject", "contract:mine")
	h.world.record(t, "contract:mine", 3)
	before, otherBefore := h.vrows(t), countValidityRows(t, h.pool, other.ws.ID)
	notFound := map[string]string{"rule": "no_record_for_subject"}

	h.do(t, jsonPost(declarePath(theirSubject), h.fresh(), uuid.NewString(), jsonDoc{"dependency_key": "contract:new"}.String())).
		failure(t, "a person declares on another workspace's record", 404, "not_found", notFound)
	theirValidation := jsonDoc{"revision_no": 1, "content_hash": wire.Hex(theirRecord.ContentHash), "result": "supported", "rationale": "Checked " + validityCanary,
		"checks": []jsonDoc{{"dependency_key": shared, "seq": 2}}}
	h.do(t, jsonPost(validationsPath(theirSubject), h.fresh(), uuid.NewString(), theirValidation.String())).
		failure(t, "a person validates another workspace's record", 404, "not_found", notFound)
	// The dependency of another workspace is not one of this record's.
	mineValidation := jsonDoc{"revision_no": 1, "content_hash": wire.Hex(mine.ContentHash), "result": "supported", "rationale": "Checked " + validityCanary,
		"checks": []jsonDoc{{"dependency_key": "contract:mine", "seq": 1}, {"dependency_key": shared, "seq": 2}}}
	res := h.do(t, jsonPost(validationsPath("mine/subject"), h.fresh(), uuid.NewString(), mineValidation.String()))
	res.failure(t, "a check of another workspace's dependency", 400, "invalid", fieldRule("checks", "not_declared"))
	h.wantDelta(t, "the refused requests", before, validityRows{})
	if got := countValidityRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's validity rows are %+v, want %+v", got, otherBefore)
	}

	// The same key of a dependency is two dependencies: the version here is the first
	// of this workspace's catalog, and the other workspace keeps its own two.
	doc := h.do(t, jsonPost(versionsPath(shared), h.fresh(), uuid.NewString(), jsonDoc{"label": "v1", "content_hash": wire.Hex(artifact(9))}.String())).
		success(t, "the same key here", "cohivela.dependency.version.v1")
	if doc["seq"] != float64(1) {
		t.Errorf("the same key here = %v, want seq 1 of this workspace's catalog", doc)
	}
	h.wantDelta(t, "the same key here", before, validityRows{dependencies: 1, versions: 1, keys: 1})
	if got := countValidityRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's validity rows are %+v after a version here, want %+v", got, otherBefore)
	}
}
