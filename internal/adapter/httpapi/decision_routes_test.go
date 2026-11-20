package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The tests of the decision routes of 09 §9.4 run the whole handler over HTTP
// against real PostgreSQL, like those of the tenancy and task routes, with the
// fake issuer for the people, and assert in the same form (TEST-E2E-06,
// TEST-E2E-07). The record over HTTP is compared with the CLI's in
// decision_routes_cli_test.go, which has to be an external test package.

// decisionCanary is put in every content field the decision routes take, a title,
// a context, a rationale, a reason and the rest, and must appear in no error body
// and no log line (TEST-NEG-08).
const decisionCanary = "canary-0d6a4b17-decision-content"

// decisionAPI is a taskAPI, which has the database pool and every kind of caller,
// with what it takes to count the rows the decision module owns.
type decisionAPI struct{ *taskAPI }

func newDecisionAPI(t *testing.T) *decisionAPI { return &decisionAPI{newTaskAPI(t)} }

// decisionRows is what a request leaves behind in a workspace: records,
// revisions, human decisions and the idempotency keys that were claimed.
type decisionRows struct{ records, revisions, decisions, keys int }

func countDecisionRows(t *testing.T, pool *pgxpool.Pool, ws uuid.UUID) decisionRows {
	t.Helper()
	var n decisionRows
	err := postgrestest.In(pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM decision_records WHERE workspace_id = $1),
		(SELECT count(*) FROM decision_revisions WHERE workspace_id = $1),
		(SELECT count(*) FROM human_decisions WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).
		Scan(&n.records, &n.revisions, &n.decisions, &n.keys)
	if err != nil {
		t.Fatalf("count decision rows: %v", err)
	}
	return n
}

func (h *decisionAPI) counts(t *testing.T) decisionRows {
	return countDecisionRows(t, h.pool, h.f.ws.ID)
}

func (h *decisionAPI) wantCounts(t *testing.T, name string, want decisionRows) {
	t.Helper()
	if got := h.counts(t); got != want {
		t.Errorf("%s: the workspace's decision rows are %+v, want %+v", name, got, want)
	}
}

// view reads a record of the workspace through the service, as the CLI would.
func (h *decisionAPI) view(t *testing.T, subject string) decision.View {
	t.Helper()
	v, err := h.f.svc.Decisions.Show(postgrestest.Context(t), h.f.human, subject)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// wantStatus asserts the derived status of revision n of a record, and whether a
// person decided it: a refused request must leave a revision as it was.
func (h *decisionAPI) wantStatus(t *testing.T, name, subject string, n int, want decision.Status, decided bool) {
	t.Helper()
	v := h.view(t, subject)
	if n > len(v.Revisions) {
		t.Fatalf("%s: %s has %d revisions, want revision %d", name, subject, len(v.Revisions), n)
	}
	if r := v.Revisions[n-1]; r.Status != want || (r.Decision != nil) != decided {
		t.Errorf("%s: revision %d of %s is %s (decided: %v), want %s (decided: %v)", name, n, subject, r.Status, r.Decision != nil, want, decided)
	}
}

// input is a proposal for the service: the agent's, with canary text in every
// content field. A first proposal (expected 0) names the person as the owner.
func (h *decisionAPI) input(subject string, expected int, chosen string, rejected ...string) decision.ProposeInput {
	in := decision.ProposeInput{
		SubjectKey: subject, ExpectedLatestRevision: expected, Title: "Cache engine " + decisionCanary, Context: "Which cache " + decisionCanary,
		Chosen:         decision.Option{Key: decision.OptionKey(chosen), Summary: "Use " + chosen, Rationale: "Because " + chosen + " " + decisionCanary},
		IdempotencyKey: uuid.NewString(),
	}
	for _, a := range rejected {
		in.Alternatives = append(in.Alternatives, decision.Alternative{Key: decision.OptionKey(a), Summary: "Use " + a, RejectionReason: "Not " + a + " " + decisionCanary})
	}
	if expected == 0 {
		owner := h.f.human.PrincipalID
		in.OwnerID = &owner
	}
	return in
}

// seed proposes through the service, as the agent.
func (h *decisionAPI) seed(t *testing.T, in decision.ProposeInput) decision.ProposeResult {
	t.Helper()
	agent := tenancy.Actor{WorkspaceID: h.f.ws.ID, PrincipalID: h.f.agent.ID, Kind: tenancy.KindAgent}
	res, err := h.f.svc.Decisions.Propose(postgrestest.Context(t), agent, in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// settle accepts or rejects a revision through the service, as the person.
func (h *decisionAPI) settle(t *testing.T, subject string, res decision.ProposeResult, outcome decision.Outcome, reason string) {
	t.Helper()
	_, err := h.f.svc.Decisions.Decide(postgrestest.Context(t), h.f.human, decision.DecideInput{
		SubjectKey: subject, RevisionNo: res.RevisionNo, ContentHash: res.ContentHash, Outcome: outcome, Reason: reason, IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

// jsonDoc is a request document under construction.
type jsonDoc map[string]any

// absentField marks, in with, a field that is left out of the document.
type absentField struct{}

var absent = absentField{}

// with returns a copy of d with each pair of kv set; a value of absent removes
// the field, and nil is a JSON null.
func (d jsonDoc) with(kv ...any) jsonDoc {
	c := maps.Clone(d)
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == absent {
			delete(c, kv[i].(string))
		} else {
			c[kv[i].(string)] = kv[i+1]
		}
	}
	return c
}

func (d jsonDoc) String() string {
	b, err := json.Marshal(d)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// proposalDoc is a request document of POST /revisions that is valid in every
// respect, a first proposal with canary text in every content field. An
// alternative's summary has a ':', which the CLI's --alt cannot carry.
func proposalDoc() jsonDoc {
	return jsonDoc{
		"title":   "Cache engine " + decisionCanary,
		"context": "Which cache to run " + decisionCanary,
		"chosen":  jsonDoc{"key": "redis", "summary": "Use redis " + decisionCanary, "rationale": "It is run already " + decisionCanary},
		"alternatives": []jsonDoc{{"key": "memcached", "summary": "Use memcached: no persistence",
			"rejection_reason": "No persistence " + decisionCanary}},
		"references":               []jsonDoc{{"label": "Benchmark " + decisionCanary, "url": "https://example.com/bench"}},
		"expected_latest_revision": 0,
		"owner":                    "ada",
	}
}

// The paths of the routes for a subject key, which is one percent-encoded segment.
func decisionPath(subject string) string  { return "/decisions/" + url.PathEscape(subject) }
func revisionsPath(subject string) string { return decisionPath(subject) + "/revisions" }
func decidePath(subject string, n int) string {
	return revisionsPath(subject) + "/" + strconv.Itoa(n) + "/decision"
}

// fullEscape also escapes the ':' of a key, which url.PathEscape leaves as it is.
func fullEscape(key string) string { return strings.NewReplacer("/", "%2F", ":", "%3A").Replace(key) }

func decideDoc(outcome string, hash [32]byte) jsonDoc {
	return jsonDoc{"outcome": outcome, "content_hash": wire.Hex(hash)}
}

func TestIntegrationPOSTRevisionsProposesARevisionAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	const subject = "cache/engine"
	ada, bot, robot := h.f.human.PrincipalID, h.f.agent.ID, h.robot.ID
	key := uuid.NewString()
	before := h.counts(t)

	first := h.do(t, jsonPost(revisionsPath(subject), h.f.token.Secret, key, proposalDoc().String()))
	doc := first.success(t, "the first proposal", "cohivela.decision.proposed.v1")
	wantKeys(t, "the first proposal", doc, "schema", "idempotency_key", "decision_id", "revision_no", "content_hash", "reproposal")
	if doc["revision_no"] != float64(1) || doc["idempotency_key"] != key || doc["reproposal"] != nil {
		t.Errorf("the first proposal = %s", first.body)
	}
	v := h.view(t, subject)
	rev := v.Revisions[0]
	if v.Record.OwnerID != ada || v.Record.CreatedBy != bot || v.Record.LatestRevisionNo != 1 || len(v.Revisions) != 1 ||
		rev.ProposedVia != decision.ProposedViaAgent || rev.AuthorID != bot || rev.Status != decision.StatusProposed {
		t.Errorf("the stored record = %+v with revisions %+v, want ada as owner and one proposed revision of the agent", v.Record, v.Revisions)
	}
	if rev.Title != "Cache engine "+decisionCanary || rev.Chosen.Key != "redis" || rev.Chosen.Rationale != "It is run already "+decisionCanary ||
		len(rev.Alternatives) != 1 || rev.Alternatives[0].Summary != "Use memcached: no persistence" ||
		len(rev.References) != 1 || rev.References[0].URL != "https://example.com/bench" {
		t.Errorf("the stored revision = %+v, want what was sent", rev)
	}
	want := asDocument(t, wire.NewProposed(decision.ProposeResult{DecisionID: v.Record.ID, RevisionNo: 1, ContentHash: rev.ContentHash}, key))
	if !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/decisions/{subject}/revisions" || line["status"] != float64(200) || line["actor_kind"] != "agent" {
		t.Errorf("request line = %v", line)
	}
	after := h.counts(t)
	if want := (decisionRows{before.records + 1, before.revisions + 1, before.decisions, before.keys + 1}); after != want {
		t.Errorf("rows after the first call = %+v, want %+v", after, want)
	}

	// A replay is a 200 with the same document, not a second revision, and the same
	// key for another document is refused.
	replay := h.do(t, jsonPost(revisionsPath(subject), h.f.token.Secret, key, proposalDoc().String()))
	replay.success(t, "replay", "cohivela.decision.proposed.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantCounts(t, "replay", after)
	h.do(t, jsonPost(revisionsPath(subject), h.f.token.Secret, key, proposalDoc().with("title", "Another title").String())).
		failure(t, "the same key, another body", 409, "idempotency_conflict", nil)
	h.wantCounts(t, "the same key, another body", after)

	// Every kind of caller may propose, a stale login included: no step-up. The
	// later proposals carry the revision the caller read and no owner.
	wantVia := map[string]decision.ProposedVia{ada.String(): decision.ProposedViaHuman, bot.String(): decision.ProposedViaAgent, robot.String(): decision.ProposedViaImport}
	for i, c := range h.anyCredential() {
		expected := i + 1
		body := proposalDoc().with("expected_latest_revision", expected, "owner", absent, "alternatives", absent, "references", absent,
			"chosen", jsonDoc{"key": "option-" + strconv.Itoa(i), "summary": "Use it", "rationale": "Why " + decisionCanary})
		d := h.do(t, jsonPost(revisionsPath(subject), c.credential, uuid.NewString(), body.String())).success(t, c.who, "cohivela.decision.proposed.v1")
		if d["revision_no"] != float64(expected+1) || d["decision_id"] != v.Record.ID.String() {
			t.Errorf("%s: proposal = %v, want revision %d of the same record", c.who, d, expected+1)
		}
		stored := h.view(t, subject).Revisions[expected]
		if stored.AuthorID.String() != c.by || stored.ProposedVia != wantVia[c.by] {
			t.Errorf("%s: revision %d was proposed by %s via %s, want %s via %s", c.who, expected+1, stored.AuthorID, stored.ProposedVia, c.by, wantVia[c.by])
		}
	}
	const latest = 6

	// A chosen option that an accepted revision rejected as an alternative is
	// flagged, and the flag is on the proposal's response; a reconsideration of an
	// option a human rejected is acknowledged.
	const flagged = "flag/subject"
	h.do(t, jsonPost(revisionsPath(flagged), h.f.token.Secret, uuid.NewString(), proposalDoc().String())).success(t, "the first revision", "cohivela.decision.proposed.v1")
	rev1 := h.view(t, flagged).Revisions[0]
	h.settle(t, flagged, decision.ProposeResult{RevisionNo: 1, ContentHash: rev1.ContentHash}, decision.OutcomeAccept, "")
	next := proposalDoc().with("expected_latest_revision", 1, "owner", absent, "alternatives", absent,
		"chosen", jsonDoc{"key": "memcached", "summary": "Use memcached", "rationale": "It scales " + decisionCanary})
	notAck := h.do(t, jsonPost(revisionsPath(flagged), h.f.token.Secret, uuid.NewString(), next.String())).success(t, "a flagged proposal", "cohivela.decision.proposed.v1")
	wantFlag := map[string]any{"option_key": "memcached", "acknowledged": false, "matched_revision_no": float64(1), "matched_source": "alternative", "earlier_reason": ""}
	if !reflect.DeepEqual(notAck["reproposal"], wantFlag) {
		t.Errorf("a flagged proposal: reproposal = %v, want %v", notAck["reproposal"], wantFlag)
	}
	rev2 := h.view(t, flagged).Revisions[1]
	h.settle(t, flagged, decision.ProposeResult{RevisionNo: 2, ContentHash: rev2.ContentHash}, decision.OutcomeReject, "Too slow "+decisionCanary)
	again := next.with("expected_latest_revision", 2, "reconsiders", true, "what_changed", "A faster build exists "+decisionCanary)
	ack := h.do(t, jsonPost(revisionsPath(flagged), h.f.token.Secret, uuid.NewString(), again.String())).success(t, "a reconsideration", "cohivela.decision.proposed.v1")
	wantAck := map[string]any{"option_key": "memcached", "acknowledged": true, "matched_revision_no": float64(2), "matched_source": "rejected_revision", "earlier_reason": ""}
	if !reflect.DeepEqual(ack["reproposal"], wantAck) {
		t.Errorf("a reconsideration: reproposal = %v, want %v", ack["reproposal"], wantAck)
	}
	if got := h.view(t, flagged).Revisions[2]; !got.Reconsiders || got.WhatChanged != "A faster build exists "+decisionCanary {
		t.Errorf("the reconsideration is stored as %+v", got)
	}
	before = h.counts(t)

	// A proposal that is refused changes nothing, and no error echoes the content.
	nextOnTop := proposalDoc().with("expected_latest_revision", latest, "owner", absent)
	first0 := proposalDoc()
	long := func(unit string, n int) string { return strings.Repeat(unit, n) + decisionCanary }
	alternatives := func(n int) []jsonDoc {
		var alts []jsonDoc
		for i := range n {
			alts = append(alts, jsonDoc{"key": "alt-" + strconv.Itoa(i), "summary": "s", "rejection_reason": "r"})
		}
		return alts
	}
	references := func(n int) []jsonDoc {
		var refs []jsonDoc
		for range n {
			refs = append(refs, jsonDoc{"label": "l", "url": "https://example.com/"})
		}
		return refs
	}
	rule := func(field, rule string) map[string]string { return map[string]string{"field": field, "rule": rule} }
	for _, tc := range []struct {
		name    string
		subject string
		body    jsonDoc
		details map[string]string
	}{
		{"no title", subject, nextOnTop.with("title", absent), rule("title", "required")},
		{"an empty title", subject, nextOnTop.with("title", ""), rule("title", "required")},
		{"no context", subject, nextOnTop.with("context", absent), rule("context", "required")},
		{"no chosen option", subject, nextOnTop.with("chosen", absent), rule("chosen", "required")},
		{"a null chosen option", subject, nextOnTop.with("chosen", nil), rule("chosen", "required")},
		{"a chosen option with nothing in it", subject, nextOnTop.with("chosen", jsonDoc{}), rule("chosen.key", "required")},
		{"a chosen option with no summary", subject, nextOnTop.with("chosen", jsonDoc{"key": "x", "rationale": "r " + decisionCanary}), rule("chosen.summary", "required")},
		{"a chosen option with no rationale", subject, nextOnTop.with("chosen", jsonDoc{"key": "x", "summary": "s " + decisionCanary}), rule("chosen.rationale", "required")},
		{"no expected latest revision", subject, nextOnTop.with("expected_latest_revision", absent), rule("expected_latest_revision", "required")},
		{"a null expected latest revision", subject, nextOnTop.with("expected_latest_revision", nil), rule("expected_latest_revision", "required")},
		{"a negative expected latest revision", subject, nextOnTop.with("expected_latest_revision", -1), rule("expected_latest_revision", "min_0")},
		{"an expected latest revision beyond the column", subject, nextOnTop.with("expected_latest_revision", 3000000000), rule("expected_latest_revision", "max_int32")},
		{"a first proposal with no owner", "new/subject", first0.with("owner", absent), rule("owner", "required_for_first_proposal")},
		{"a first proposal with an empty owner", "new/subject", first0.with("owner", ""), rule("owner", "required_for_first_proposal")},
		{"an owner on a later proposal", subject, nextOnTop.with("owner", "ada"), rule("owner", "only_for_first_proposal")},
		{"an owner that is not a handle", "new/subject", first0.with("owner", "Bad Handle"), rule("owner", "format")},
		{"an owner who is not a person", "new/subject", first0.with("owner", "bot"), rule("owner", "human_principal_in_workspace")},
		{"a title that is too long", subject, nextOnTop.with("title", long("t", 200)), rule("title", "max_chars")},
		{"a context that is too long", subject, nextOnTop.with("context", long("c", 8192)), rule("context", "max_bytes")},
		{"a summary that is too long", subject, nextOnTop.with("chosen", jsonDoc{"key": "x", "summary": long("s", 500), "rationale": "r"}), rule("chosen.summary", "max_chars")},
		{"a rationale that is too long", subject, nextOnTop.with("chosen", jsonDoc{"key": "x", "summary": "s", "rationale": long("r", 8192)}), rule("chosen.rationale", "max_bytes")},
		{"a chosen key that is nothing once normalized", subject, nextOnTop.with("chosen", jsonDoc{"key": "!!!", "summary": "s", "rationale": "r"}), rule("chosen.key", "option_key")},
		{"a chosen key that is too long", subject, nextOnTop.with("chosen", jsonDoc{"key": strings.Repeat("k", 65), "summary": "s", "rationale": "r"}), rule("chosen.key", "option_key")},
		{"an alternative with no key", subject, nextOnTop.with("alternatives", []jsonDoc{{"summary": "s", "rejection_reason": "r"}}), rule("alternatives.key", "option_key")},
		{"an alternative with the key of the chosen option", subject, nextOnTop.with("alternatives", []jsonDoc{{"key": "REDIS", "summary": "s", "rejection_reason": "r"}}), rule("alternatives.key", "duplicate_option_key")},
		{"two alternatives with one key", subject, nextOnTop.with("alternatives", []jsonDoc{{"key": "a", "summary": "s", "rejection_reason": "r"}, {"key": "A!", "summary": "s", "rejection_reason": "r"}}), rule("alternatives.key", "duplicate_option_key")},
		{"an alternative with no summary", subject, nextOnTop.with("alternatives", []jsonDoc{{"key": "a", "rejection_reason": "r " + decisionCanary}}), rule("alternatives.summary", "required")},
		{"an alternative with no reason", subject, nextOnTop.with("alternatives", []jsonDoc{{"key": "a", "summary": "s " + decisionCanary}}), rule("alternatives.rejection_reason", "required")},
		{"21 alternatives", subject, nextOnTop.with("alternatives", alternatives(21)), rule("alternatives", "max_count")},
		{"a reference that is not an http URL", subject, nextOnTop.with("references", []jsonDoc{{"label": "l", "url": "ftp://example.com/" + decisionCanary}}), rule("references.url", "http_or_https_url")},
		{"a reference with no label", subject, nextOnTop.with("references", []jsonDoc{{"url": "https://example.com/"}}), rule("references.label", "required")},
		{"21 references", subject, nextOnTop.with("references", references(21)), rule("references", "max_count")},
		{"what changed with no reconsideration", subject, nextOnTop.with("what_changed", "It changed "+decisionCanary), rule("what_changed", "only_with_reconsiders")},
		{"a reconsideration with nothing changed", subject, nextOnTop.with("reconsiders", true), rule("what_changed", "required")},
		{"a reconsideration of an option nobody rejected", subject, nextOnTop.with("reconsiders", true, "what_changed", "It changed "+decisionCanary), rule("reconsiders", "option_never_rejected")},
		{"a field of the chosen option that does not exist", subject, nextOnTop.with("chosen", jsonDoc{"key": "x", "summary": "s", "rationale": "r", "note": decisionCanary}), rule("body", "malformed")},
		{"a field of another route", subject, nextOnTop.with("outcome", "accept"), rule("body", "malformed")},
		{"alternatives that are not a list", subject, nextOnTop.with("alternatives", decisionCanary), rule("body", "malformed")},
		{"a title that is a number", subject, nextOnTop.with("title", 5), rule("body", "malformed")},
		{"an expected latest revision with a fraction", subject, nextOnTop.with("expected_latest_revision", 1.5), rule("body", "malformed")},
		{"an expected latest revision that is a string", subject, nextOnTop.with("expected_latest_revision", "6"), rule("body", "malformed")},
	} {
		res := h.do(t, jsonPost(revisionsPath(tc.subject), h.fresh(), uuid.NewString(), tc.body.String()))
		res.failure(t, tc.name, 400, "invalid", tc.details)
		if strings.Contains(res.body, decisionCanary) {
			t.Errorf("%s: the error holds content: %s", tc.name, res.body)
		}
	}
	h.wantCounts(t, "the refused requests", before)

	// The subject key is the service's check, and the revision the caller read is
	// compared with the record's, under the lock.
	for name, bad := range map[string]string{"a key with a capital": "Bad%20Key", "a key that is too long": strings.Repeat("k", 129), "a key that was encoded twice": "a%252Fb"} {
		h.do(t, jsonPost("/decisions/"+bad+"/revisions", h.fresh(), uuid.NewString(), first0.String())).
			failure(t, name, 400, "invalid", rule("subject_key", "format"))
	}
	conflicts := []struct {
		name, subject string
		body          jsonDoc
		code          string
		details       map[string]string
		status        int
	}{
		{"a stale revision", subject, nextOnTop.with("expected_latest_revision", 1), "revision_conflict", map[string]string{"expected_latest_revision": "1", "latest_revision": "6"}, 409},
		{"a revision from the future", subject, nextOnTop.with("expected_latest_revision", 9), "revision_conflict", map[string]string{"expected_latest_revision": "9", "latest_revision": "6"}, 409},
		{"a first proposal of a subject that has a record", subject, first0, "revision_conflict", map[string]string{"expected_latest_revision": "0", "rule": "record_exists"}, 409},
		{"a later proposal of a subject with no record", "new/subject", nextOnTop.with("expected_latest_revision", 1), "not_found", map[string]string{"rule": "no_record_for_subject"}, 404},
	}
	for _, tc := range conflicts {
		h.do(t, jsonPost(revisionsPath(tc.subject), h.fresh(), uuid.NewString(), tc.body.String())).failure(t, tc.name, tc.status, tc.code, tc.details)
	}
	h.wantCounts(t, "the conflicts", before)

	// The owner's handle is resolved after the document is read and before the
	// service is called (09 §9.4, order of checks), and a handle that only another
	// workspace has is no handle of this one (TEST-NEG-01).
	other := newFixture(t)
	if _, err := other.svc.Tenancy.AddPrincipal(postgrestest.Context(t), other.human, tenancy.AddPrincipalInput{Handle: "zoe", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	otherBefore := countDecisionRows(t, h.pool, other.ws.ID)
	for _, tc := range []struct {
		name string
		body jsonDoc
		want map[string]string
		code string
		stat int
	}{
		{"an owner nobody has", first0.with("owner", "nobody"), rule("owner", "no_such_principal"), "not_found", 404},
		{"an owner of another workspace", first0.with("owner", "zoe"), rule("owner", "no_such_principal"), "not_found", 404},
		{"a document that is not valid, with an owner nobody has", first0.with("title", absent, "owner", "nobody"), rule("title", "required"), "invalid", 400},
		{"an owner nobody has, with a proposal the service refuses", first0.with("owner", "nobody", "chosen", jsonDoc{"key": "!!!", "summary": "s", "rationale": "r"}), rule("owner", "no_such_principal"), "not_found", 404},
	} {
		res := h.do(t, jsonPost(revisionsPath("new/subject"), h.fresh(), uuid.NewString(), tc.body.String()))
		res.failure(t, tc.name, tc.stat, tc.code, tc.want)
		if strings.Contains(res.body, decisionCanary) {
			t.Errorf("%s: the error holds content: %s", tc.name, res.body)
		}
	}
	h.wantCounts(t, "the owners nobody has", before)
	if got := countDecisionRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's decision rows are %+v, want %+v", got, otherBefore)
	}

	if strings.Contains(h.logs.String(), decisionCanary) {
		t.Errorf("the log holds the content of a proposal:\n%s", h.logs)
	}
}

func TestIntegrationAProposalAtEveryContentLimitFitsTheBodyLimitAndIsStored(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	const subject = "limits/subject"
	// The reconsideration below needs an option a person rejected.
	first := h.seed(t, h.input(subject, 0, "big"))
	h.settle(t, subject, first, decision.OutcomeReject, "Not now")

	// Four bytes a character, as the body is raw UTF-8 and not escaped: the largest
	// body the limits of 07 §7.9 allow. Long texts are limited in bytes and short
	// ones in characters.
	const glyph = "\U0001D11E"
	chars := func(n int) string { return strings.Repeat(glyph, n) }
	long := chars(decision.MaxLongTextBytes / 4)
	var alts, refs []jsonDoc
	for i := range decision.MaxAlternatives {
		alts = append(alts, jsonDoc{"key": fmt.Sprintf("alternative-%02d", i), "summary": chars(decision.MaxSummaryChars), "rejection_reason": long})
	}
	for range decision.MaxReferences {
		refs = append(refs, jsonDoc{"label": chars(decision.MaxLabelChars), "url": "https://example.com/" + chars(decision.MaxURLChars-len("https://example.com/"))})
	}
	doc := jsonDoc{
		"title": chars(decision.MaxTitleChars), "context": long,
		"chosen":       jsonDoc{"key": "big", "summary": chars(decision.MaxSummaryChars), "rationale": long},
		"alternatives": alts, "references": refs, "expected_latest_revision": 1, "reconsiders": true, "what_changed": long,
	}
	body := doc.String()
	if len(body) >= maxBody || len(body) < maxBody/4 || !strings.Contains(body, glyph) || strings.Contains(body, `\ud834`) {
		t.Fatalf("the proposal is %d bytes (the limit is %d), want a large body of raw text", len(body), maxBody)
	}
	res := h.do(t, jsonPost(revisionsPath(subject), h.f.token.Secret, uuid.NewString(), body))
	d := res.success(t, "a proposal at every limit", "cohivela.decision.proposed.v1")
	if d["revision_no"] != float64(2) || d["reproposal"] == nil {
		t.Errorf("a proposal at every limit = %s", res.body)
	}
	stored := h.view(t, subject).Revisions[1]
	if stored.Title != chars(decision.MaxTitleChars) || stored.Context != long || stored.Chosen.Summary != chars(decision.MaxSummaryChars) ||
		stored.Chosen.Rationale != long || stored.WhatChanged != long || len(stored.Alternatives) != decision.MaxAlternatives ||
		len(stored.References) != decision.MaxReferences || stored.Alternatives[19].RejectionReason != long ||
		stored.References[19].URL != "https://example.com/"+chars(decision.MaxURLChars-len("https://example.com/")) {
		t.Errorf("the stored revision is not what was sent")
	}
	// One byte or character over a limit is refused with the service's rule, so that
	// it is the limit and not the size of the body that decides.
	rows := h.counts(t)
	for _, tc := range []struct {
		name string
		body jsonDoc
		rule string
		fld  string
	}{
		{"a title over the limit", doc.with("title", chars(decision.MaxTitleChars)+"a", "expected_latest_revision", 2), "max_chars", "title"},
		{"a context over the limit", doc.with("context", long+"a", "expected_latest_revision", 2), "max_bytes", "context"},
		{"a rejection reason over the limit", doc.with("alternatives", []jsonDoc{{"key": "x", "summary": "s", "rejection_reason": long + "a"}}, "expected_latest_revision", 2), "max_bytes", "alternatives.rejection_reason"},
	} {
		h.do(t, jsonPost(revisionsPath(subject), h.f.token.Secret, uuid.NewString(), tc.body.String())).
			failure(t, tc.name, 400, "invalid", map[string]string{"field": tc.fld, "rule": tc.rule})
	}
	h.wantCounts(t, "the proposals over a limit", rows)
}

func TestIntegrationGETDecisionShowsTheRecordAndOneRevisionOfIt(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	const subject = "cache:engine/main"
	// Revision 1 is accepted with memcached as an alternative; revision 2 brings
	// memcached back unacknowledged and is rejected; revision 3 reconsiders it.
	r1 := h.seed(t, h.input(subject, 0, "redis", "memcached"))
	h.settle(t, subject, r1, decision.OutcomeAccept, "")
	r2 := h.seed(t, h.input(subject, 1, "memcached"))
	h.settle(t, subject, r2, decision.OutcomeReject, "Too slow "+decisionCanary)
	in := h.input(subject, 2, "memcached")
	in.Reconsiders, in.WhatChanged = true, "A faster build exists "+decisionCanary
	h.seed(t, in)

	full := asDocument(t, wire.NewDecision(h.view(t, subject)))
	revisions, _ := full["revisions"].([]any)
	if len(revisions) != 3 || full["accepted_revision_no"] != float64(1) || full["latest_revision_no"] != float64(3) {
		t.Fatalf("the record under test = %v, want three revisions, 1 accepted and 3 the latest", full)
	}
	rev := func(doc map[string]any, i int) map[string]any {
		t.Helper()
		revs, _ := doc["revisions"].([]any)
		if i >= len(revs) {
			t.Fatalf("the document has %d revisions, want index %d: %v", len(revs), i, doc)
		}
		r, _ := revs[i].(map[string]any)
		return r
	}

	// Every kind of caller may read, and a read is no step-up operation.
	for _, c := range h.anyCredential() {
		res := h.do(t, request{method: http.MethodGet, path: decisionPath(subject), credential: c.credential})
		doc := res.success(t, c.who, "cohivela.decision.v1")
		wantKeys(t, c.who, doc, "schema", "decision_id", "subject_key", "owner_id", "latest_revision_no", "accepted_revision_no", "created_at", "revisions")
		if !reflect.DeepEqual(doc, full) {
			t.Errorf("%s: the document differs from the CLI's:\n got %v\nwant %v", c.who, doc, full)
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/decisions/{subject}" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	// Each flag shows the reason of the rejection it matched, read at its source.
	wantFlag := func(name string, flag any, acknowledged bool, matched float64, source, reason string) {
		t.Helper()
		want := map[string]any{"option_key": "memcached", "acknowledged": acknowledged, "matched_revision_no": matched, "matched_source": source, "earlier_reason": reason}
		if !reflect.DeepEqual(flag, want) {
			t.Errorf("%s: reproposal = %v, want %v", name, flag, want)
		}
	}
	wantFlag("revision 2", rev(full, 1)["reproposal"], false, 1, "alternative", "Not memcached "+decisionCanary)
	wantFlag("revision 3", rev(full, 2)["reproposal"], true, 2, "rejected_revision", "Too slow "+decisionCanary)

	// ?revision_no=n returns that revision only, in the same document: the other
	// fields are the record's, and a flag still reads the reason of a revision that
	// is not in the document.
	for n := 1; n <= 3; n++ {
		res := h.do(t, request{method: http.MethodGet, path: decisionPath(subject), query: "revision_no=" + strconv.Itoa(n), credential: h.f.token.Secret})
		doc := res.success(t, "revision "+strconv.Itoa(n), "cohivela.decision.v1")
		if got, _ := doc["revisions"].([]any); len(got) != 1 || !reflect.DeepEqual(rev(doc, 0), rev(full, n-1)) {
			t.Errorf("revision_no=%d: revisions = %v, want revision %d alone as the full document has it", n, doc["revisions"], n)
		}
		wantDoc := maps.Clone(full)
		wantDoc["revisions"] = []any{rev(full, n-1)}
		if !reflect.DeepEqual(doc, wantDoc) {
			t.Errorf("revision_no=%d: the document differs from the record's, apart from its revisions:\n got %v\nwant %v", n, doc, wantDoc)
		}
	}
	res := h.do(t, request{method: http.MethodGet, path: decisionPath(subject), query: "revision_no=3", credential: h.fresh()})
	wantFlag("revision 3 alone", rev(res.success(t, "revision 3 alone", "cohivela.decision.v1"), 0)["reproposal"], true, 2, "rejected_revision", "Too slow "+decisionCanary)

	// A revision the record does not have, and a record the workspace does not have.
	h.do(t, request{method: http.MethodGet, path: decisionPath(subject), query: "revision_no=4", credential: h.fresh()}).
		failure(t, "a revision the record lacks", 404, "not_found", map[string]string{"rule": "no_such_revision"})
	h.do(t, request{method: http.MethodGet, path: decisionPath("no/record"), credential: h.fresh()}).
		failure(t, "a subject with no record", 404, "not_found", map[string]string{"rule": "no_record_for_subject"})

	// The query lists revision_no only, once, as an integer from 1.
	for _, tc := range []struct{ name, query, field, rule string }{
		{"a revision of 0", "revision_no=0", "revision_no", "min_1"},
		{"a negative revision", "revision_no=-1", "revision_no", "integer"},
		{"a revision that is not a number", "revision_no=abc", "revision_no", "integer"},
		{"a revision with a fraction", "revision_no=1.0", "revision_no", "integer"},
		{"a revision with a leading zero", "revision_no=01", "revision_no", "integer"},
		{"a revision with a sign", "revision_no=%2B1", "revision_no", "integer"},
		{"an empty revision", "revision_no=", "revision_no", "integer"},
		{"a revision with no value", "revision_no", "revision_no", "integer"},
		{"a revision beyond the column", "revision_no=2147483648", "revision_no", "max_int32"},
		{"a revision beyond an int", "revision_no=99999999999999999999", "revision_no", "max_int32"},
		{"a revision given twice", "revision_no=1&revision_no=2", "revision_no", "repeated"},
		{"a revision given twice and the same", "revision_no=1&revision_no=1", "revision_no", "repeated"},
		{"a parameter the route lacks", "x=1", "query", "unknown_parameter"},
		{"the CLI's name of the revision", "revision=1", "query", "unknown_parameter"},
		{"a parameter of another route", "state=open", "query", "unknown_parameter"},
		{"a query that does not parse", "%zz", "query", "malformed"},
	} {
		h.do(t, request{method: http.MethodGet, path: decisionPath(subject), query: tc.query, credential: h.fresh()}).
			failure(t, tc.name, 400, "invalid", map[string]string{"field": tc.field, "rule": tc.rule})
	}
	// The query is read before the service is called: for a subject nobody has, and
	// for a key that is not one.
	h.do(t, request{method: http.MethodGet, path: decisionPath("no/record"), query: "revision_no=abc", credential: h.fresh()}).
		failure(t, "a query before the subject", 400, "invalid", map[string]string{"field": "revision_no", "rule": "integer"})
	h.do(t, request{method: http.MethodGet, path: "/decisions/Bad%20Key", query: "x=1", credential: h.fresh()}).
		failure(t, "a query before the key", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	h.do(t, request{method: http.MethodGet, path: "/decisions/Bad%20Key", credential: h.fresh()}).
		failure(t, "a key that is not one", 400, "invalid", map[string]string{"field": "subject_key", "rule": "format"})
	// A GET never reads its body.
	h.do(t, request{method: http.MethodGet, path: decisionPath(subject), credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		success(t, "a GET with a body", "cohivela.decision.v1")

	if strings.Contains(h.logs.String(), decisionCanary) {
		t.Errorf("the log holds the content of a record:\n%s", h.logs)
	}
}

// TestIntegrationTheSubjectKeyOfAPathIsOneEncodedSegment: a key has "/" and ":" in
// it, and each is one percent-encoded segment of the path, in any spelling of the
// escapes; a "/" that is not encoded makes another path, which is no route. A key
// of the form "a//b" or "docs/../x" is one segment too.
func TestIntegrationTheSubjectKeyOfAPathIsOneEncodedSegment(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	keys := []string{"cache/engine", "contract:reserve-ip", "a//b", "docs/../x", "a.b_c-d", "/leading", "trailing/", ":x:", "x/:/y"}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			// Not parallel: they share a workspace and its clock, which every request moves on.
			spellings := []string{url.PathEscape(key), fullEscape(key)}
			for i, spelling := range spellings {
				expected := i
				body := proposalDoc().with("expected_latest_revision", expected)
				if expected > 0 {
					body = body.with("owner", absent)
				}
				d := h.do(t, jsonPost("/decisions/"+spelling+"/revisions", h.f.token.Secret, uuid.NewString(), body.String())).
					success(t, "propose as "+spelling, "cohivela.decision.proposed.v1")
				if d["revision_no"] != float64(expected+1) {
					t.Errorf("propose as %s = %v, want revision %d", spelling, d, expected+1)
				}
			}
			// Either spelling reads the one record, whose key is the decoded one.
			for _, spelling := range spellings {
				d := h.do(t, request{method: http.MethodGet, path: "/decisions/" + spelling, credential: h.f.token.Secret}).
					success(t, "show as "+spelling, "cohivela.decision.v1")
				if revs, _ := d["revisions"].([]any); d["subject_key"] != key || len(revs) != 2 {
					t.Errorf("show as %s = %v, want the record of %q with two revisions", spelling, d, key)
				}
			}
			v := h.view(t, key)
			res := h.do(t, jsonPost("/decisions/"+fullEscape(key)+"/revisions/2/decision", h.fresh(), uuid.NewString(), decideDoc("accept", v.Revisions[1].ContentHash).String()))
			res.success(t, "decide", "cohivela.decision.decided.v1")
			if got := h.view(t, key); got.Record.AcceptedRevisionNo == nil || *got.Record.AcceptedRevisionNo != 2 {
				t.Errorf("accepted revision of %q = %v, want 2", key, got.Record.AcceptedRevisionNo)
			}
		})
	}

	// A key that is encoded twice is a key with a "%" in it, which no key has.
	h.do(t, request{method: http.MethodGet, path: "/decisions/cache%252Fengine", credential: h.fresh()}).
		failure(t, "a key encoded twice", 400, "invalid", map[string]string{"field": "subject_key", "rule": "format"})

	// A "/" that is not encoded makes more segments, and no route has them: it is
	// not_found after authentication, and the one 401 before it.
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/decisions/cache/engine"},
		{http.MethodPost, "/decisions/cache/engine/revisions"},
		{http.MethodGet, "/decisions/cache/revisions"},
		{http.MethodPost, "/decisions/cache/engine/revisions/1/decision"},
	} {
		res := h.do(t, request{method: rt.method, path: rt.path, credential: h.fresh(), keys: []string{uuid.NewString()}, body: "{}"})
		res.failure(t, rt.method+" "+rt.path, 404, "not_found", map[string]string{"rule": "no_such_route"})
		res = h.do(t, request{method: rt.method, path: rt.path})
		if res.status != 401 || res.body != unauthenticatedBody {
			t.Errorf("%s %s without a credential = %d %s, want the one 401", rt.method, rt.path, res.status, res.body)
		}
	}
	// Nothing of them was written: the record still has the two revisions it had.
	if got := h.view(t, "cache/engine"); len(got.Revisions) != 2 {
		t.Errorf("cache/engine has %d revisions, want 2", len(got.Revisions))
	}
}

func TestIntegrationPOSTDecisionAcceptsOrRejectsOneRevisionOfAPerson(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	const subject = "contract:reserve-ip"
	ada := h.f.human.PrincipalID.String()
	r1 := h.seed(t, h.input(subject, 0, "redis", "memcached"))
	post := func(credential string, n int, body jsonDoc, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: decidePath(subject, n), credential: credential, keys: keys, body: body.String()})
	}
	accept1 := decideDoc("accept", r1.ContentHash)
	before := h.counts(t)

	// An agent or a service is refused by the step-up check of the adapter, before
	// anything of the request is read, and the revision stays proposed.
	for _, c := range []struct{ kind, credential string }{{"agent", h.f.token.Secret}, {"service", h.robotToken.Secret}} {
		doc := post(c.credential, 1, accept1, uuid.NewString()).
			failure(t, c.kind+" accepts", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": c.kind})
		if want := "httpapi.requireStepUp (actor_kind=" + c.kind + " rule=kind_not_allowed)"; doc.Error.Message != want {
			t.Errorf("%s accepts: message = %q, want %q", c.kind, doc.Error.Message, want)
		}
		h.do(t, request{method: http.MethodPost, path: decidePath(subject, 1), credential: c.credential, body: "not json", contentType: "text/plain", query: "x=1"}).
			failure(t, c.kind+" accepts, with a request that is not valid", 403, "forbidden", map[string]string{"rule": "kind_not_allowed"})
	}
	h.wantStatus(t, "an agent or a service decides", subject, 1, decision.StatusProposed, false)
	h.wantCounts(t, "an agent or a service decides", before)

	// A person whose login is stale is told to log in again, and the revision stays
	// proposed.
	for _, lg := range []struct {
		name     string
		authTime *time.Duration
	}{
		{"a login an hour ago", offset(-time.Hour)},
		{"an ID token with no auth_time", nil},
		{"a login two minutes in the future", offset(2 * time.Minute)},
	} {
		post(h.login(lg.authTime), 1, accept1, uuid.NewString()).recentLogin(t, "accept with "+lg.name)
		h.do(t, request{method: http.MethodPost, path: decidePath(subject, 1), credential: h.login(lg.authTime), body: "not json", contentType: "text/plain", query: "x=1"}).
			recentLogin(t, "accept with "+lg.name+", with a request that is not valid")
	}
	h.wantStatus(t, "a stale login", subject, 1, decision.StatusProposed, false)
	h.wantCounts(t, "a stale login", before)

	// A person with a fresh login accepts, with no reason: it is optional for an accept.
	key := uuid.NewString()
	first := post(h.fresh(), 1, accept1, key)
	doc := first.success(t, "accept", "cohivela.decision.decided.v1")
	wantKeys(t, "accept", doc, "schema", "idempotency_key", "decision_id", "decision")
	decided, _ := doc["decision"].(map[string]any)
	wantKeys(t, "accept: the decision", decided, "id", "revision_no", "content_hash", "outcome", "reason", "decided_by", "decided_at")
	if doc["idempotency_key"] != key || decided["revision_no"] != float64(1) || decided["outcome"] != "accept" || decided["reason"] != "" ||
		decided["content_hash"] != wire.Hex(r1.ContentHash) || decided["decided_by"] != ada {
		t.Errorf("accept = %s", first.body)
	}
	v := h.view(t, subject)
	if v.Revisions[0].Status != decision.StatusAccepted || v.Record.AcceptedRevisionNo == nil || *v.Record.AcceptedRevisionNo != 1 || v.Revisions[0].Decision == nil {
		t.Fatalf("after the accept the record is %+v with revisions %+v, want revision 1 accepted", v.Record, v.Revisions)
	}
	if want := asDocument(t, wire.NewDecided(decision.DecideResult{DecisionID: v.Record.ID, Decision: *v.Revisions[0].Decision}, key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/decisions/{subject}/revisions/{n}/decision" || line["status"] != float64(200) || line["actor_kind"] != "human" {
		t.Errorf("request line = %v", line)
	}
	after := h.counts(t)
	if want := (decisionRows{before.records, before.revisions, before.decisions + 1, before.keys + 1}); after != want {
		t.Errorf("rows after the accept = %+v, want %+v", after, want)
	}

	// A replay is a 200 with the same document, not a second decision; the same key
	// for another outcome is refused.
	replay := post(h.fresh(), 1, accept1, key)
	replay.success(t, "replay", "cohivela.decision.decided.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantCounts(t, "replay", after)
	post(h.fresh(), 1, decideDoc("reject", r1.ContentHash).with("reason", "Changed my mind "+decisionCanary), key).
		failure(t, "the same key, another outcome", 409, "idempotency_conflict", nil)
	h.wantCounts(t, "the same key, another outcome", after)

	// A reject needs its reason. A login that was stale and a key that is retried
	// after a fresh one have one effect.
	r2 := h.seed(t, h.input(subject, 1, "valkey"))
	reject2 := decideDoc("reject", r2.ContentHash)
	rows := h.counts(t)
	post(h.fresh(), 2, reject2, uuid.NewString()).
		failure(t, "a reject with no reason", 400, "invalid", map[string]string{"field": "reason", "rule": "required_for_reject"})
	post(h.fresh(), 2, reject2.with("reason", ""), uuid.NewString()).
		failure(t, "a reject with an empty reason", 400, "invalid", map[string]string{"field": "reason", "rule": "required_for_reject"})
	h.wantStatus(t, "a reject with no reason", subject, 2, decision.StatusProposed, false)
	h.wantCounts(t, "a reject with no reason", rows)
	retry := uuid.NewString()
	reject2 = reject2.with("reason", "Operations will not run it "+decisionCanary)
	post(h.login(offset(-time.Hour)), 2, reject2, retry).recentLogin(t, "a reject with a stale login")
	h.wantStatus(t, "a reject with a stale login", subject, 2, decision.StatusProposed, false)
	rejected := post(h.fresh(), 2, reject2, retry).success(t, "the same key after a fresh login", "cohivela.decision.decided.v1")
	if d, _ := rejected["decision"].(map[string]any); d["outcome"] != "reject" || d["reason"] != "Operations will not run it "+decisionCanary || d["revision_no"] != float64(2) {
		t.Errorf("reject = %v", rejected)
	}
	h.wantStatus(t, "a reject", subject, 2, decision.StatusRejected, true)
	if v := h.view(t, subject); v.Record.AcceptedRevisionNo == nil || *v.Record.AcceptedRevisionNo != 1 {
		t.Errorf("accepted revision after a reject = %v, want it to stay 1", v.Record.AcceptedRevisionNo)
	}
	h.wantCounts(t, "the retried reject", decisionRows{rows.records, rows.revisions, rows.decisions + 1, rows.keys + 1})

	// A decision that is not valid changes nothing, and no error echoes content.
	r3 := h.seed(t, h.input(subject, 2, "etcd"))
	valid3 := decideDoc("accept", r3.ContentHash)
	rows = h.counts(t)
	zeros := strings.Repeat("0", 64)
	rule := func(field, rule string) map[string]string { return map[string]string{"field": field, "rule": rule} }
	for _, tc := range []struct {
		name string
		body jsonDoc
		want map[string]string
		bad  string // a value the error must not echo
	}{
		{"no outcome", valid3.with("outcome", absent), rule("outcome", "required"), ""},
		{"an empty outcome", valid3.with("outcome", ""), rule("outcome", "required"), ""},
		{"a null outcome", valid3.with("outcome", nil), rule("outcome", "required"), ""},
		{"an outcome that is neither", valid3.with("outcome", "approve-"+decisionCanary), rule("outcome", "accept_or_reject"), "approve-"},
		{"an outcome in another letter case", valid3.with("outcome", "ACCEPT"), rule("outcome", "accept_or_reject"), ""},
		{"no content hash", valid3.with("content_hash", absent), rule("content_hash", "required"), ""},
		{"an empty content hash", valid3.with("content_hash", ""), rule("content_hash", "required"), ""},
		{"a content hash that is not hex", valid3.with("content_hash", strings.Repeat("zz", 32)), rule("content_hash", "hex_sha256"), "zzzz"},
		{"a content hash that is too short", valid3.with("content_hash", "abcd"), rule("content_hash", "hex_sha256"), "abcd"},
		{"a content hash that is too long", valid3.with("content_hash", wire.Hex(r3.ContentHash)+"ab"), rule("content_hash", "hex_sha256"), wire.Hex(r3.ContentHash) + "ab"},
		{"a content hash of zeros", valid3.with("content_hash", zeros), rule("content_hash", "required"), ""},
		{"a reason that is too long", valid3.with("reason", strings.Repeat("r", 8192)+decisionCanary), rule("reason", "max_bytes"), ""},
		{"a field of the path", valid3.with("revision_no", 3), rule("body", "malformed"), ""},
		{"a field that does not exist", valid3.with("note", decisionCanary), rule("body", "malformed"), ""},
		{"an outcome that is a number", valid3.with("outcome", 1), rule("body", "malformed"), ""},
	} {
		res := post(h.fresh(), 3, tc.body, uuid.NewString())
		res.failure(t, tc.name, 400, "invalid", tc.want)
		if strings.Contains(res.body, decisionCanary) || (tc.bad != "" && strings.Contains(res.body, tc.bad)) {
			t.Errorf("%s: the error holds what the client sent: %s", tc.name, res.body)
		}
	}
	h.wantStatus(t, "the decisions that are not valid", subject, 3, decision.StatusProposed, false)
	h.wantCounts(t, "the decisions that are not valid", rows)

	// A hash of other content is a conflict: the person reviewed something else.
	other := r3.ContentHash
	other[0] ^= 0xff
	post(h.fresh(), 3, decideDoc("accept", other), uuid.NewString()).
		failure(t, "a hash of other content", 409, "revision_conflict", map[string]string{"field": "content_hash", "rule": "content_changed"})
	h.wantStatus(t, "a hash of other content", subject, 3, decision.StatusProposed, false)

	// Only the latest revision is decided, and a revision the record lacks is not found.
	r4 := h.seed(t, h.input(subject, 3, "zookeeper"))
	post(h.fresh(), 3, valid3, uuid.NewString()).
		failure(t, "a revision that is not the latest", 409, "revision_conflict", map[string]string{"rule": "not_latest", "revision_no": "3", "latest_revision": "4"})
	post(h.fresh(), 9, valid3, uuid.NewString()).
		failure(t, "a revision the record lacks", 404, "not_found", map[string]string{"rule": "no_such_revision", "revision_no": "9"})
	post(h.fresh(), math.MaxInt32, valid3, uuid.NewString()).
		failure(t, "the largest revision a column holds", 404, "not_found", map[string]string{"rule": "no_such_revision"})
	h.do(t, jsonPost(decidePath("no/record", 1), h.fresh(), uuid.NewString(), valid3.String())).
		failure(t, "a subject with no record", 404, "not_found", map[string]string{"rule": "no_record_for_subject"})
	h.do(t, jsonPost(decidePath("Bad Key", 1), h.fresh(), uuid.NewString(), valid3.String())).
		failure(t, "a subject that is not a key", 400, "invalid", rule("subject_key", "format"))
	h.wantStatus(t, "a revision that is not the latest", subject, 3, decision.StatusBypassed, false)

	// A hash in capitals is the same hash, and the document gives it in lowercase.
	upper := post(h.fresh(), 4, jsonDoc{"outcome": "accept", "content_hash": strings.ToUpper(wire.Hex(r4.ContentHash)), "reason": "Fine " + decisionCanary}, uuid.NewString()).
		success(t, "a hash in capitals", "cohivela.decision.decided.v1")
	if d, _ := upper["decision"].(map[string]any); d["content_hash"] != wire.Hex(r4.ContentHash) || d["reason"] != "Fine "+decisionCanary {
		t.Errorf("a hash in capitals: decision = %v, want the lowercase hash and the reason", d)
	}
	if v := h.view(t, subject); v.Record.AcceptedRevisionNo == nil || *v.Record.AcceptedRevisionNo != 4 || v.Revisions[0].Status != decision.StatusSuperseded {
		t.Errorf("after the second accept the record is %+v with revisions %+v, want revision 4 accepted and revision 1 superseded", v.Record, v.Revisions)
	}
	rows = h.counts(t)
	post(h.fresh(), 4, decideDoc("accept", r4.ContentHash), uuid.NewString()).
		failure(t, "a decision that is final", 409, "revision_conflict", map[string]string{"rule": "already_decided"})
	post(h.fresh(), 4, decideDoc("reject", r4.ContentHash).with("reason", "Too late"), uuid.NewString()).
		failure(t, "a decision that is final, rejected", 409, "revision_conflict", map[string]string{"rule": "already_decided"})
	h.wantCounts(t, "the decisions that are final", rows)

	if strings.Contains(h.logs.String(), decisionCanary) {
		t.Errorf("the log holds the content of a decision:\n%s", h.logs)
	}
}

// TestIntegrationTheRevisionOfTheDecidePathIsAnIntegerFromOne: {n} is read before
// the query, the key, the body and the subject (09 §9.4, order of checks).
func TestIntegrationTheRevisionOfTheDecidePathIsAnIntegerFromOne(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	r1 := h.seed(t, h.input("a/b", 0, "redis"))
	valid := decideDoc("accept", r1.ContentHash).String()
	rows := h.counts(t)
	for _, tc := range []struct{ n, rule string }{
		{"0", "min_1"}, {"-1", "integer"}, {"abc", "integer"}, {"1.0", "integer"}, {"01", "integer"}, {"+1", "integer"},
		{"1e0", "integer"}, {"0x1", "integer"}, {"%D9%A1", "integer"}, {"2147483648", "max_int32"}, {"99999999999999999999", "max_int32"},
	} {
		res := h.do(t, jsonPost(revisionsPath("a/b")+"/"+tc.n+"/decision", h.fresh(), uuid.NewString(), valid))
		res.failure(t, "a revision of "+tc.n, 400, "invalid", map[string]string{"field": "revision_no", "rule": tc.rule})
		if len(tc.n) > 3 && strings.Contains(res.body, tc.n) {
			t.Errorf("a revision of %s: the error echoes it: %s", tc.n, res.body)
		}
	}
	// Before the query, the key, the body and the subject.
	h.do(t, request{method: http.MethodPost, path: "/decisions/Bad%20Key/revisions/abc/decision", query: "x=1", credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		failure(t, "a revision before the rest", 400, "invalid", map[string]string{"field": "revision_no", "rule": "integer"})
	h.wantStatus(t, "the refused requests", "a/b", 1, decision.StatusProposed, false)
	h.wantCounts(t, "the refused requests", rows)
}

// The routes that take a request document, each with a valid one and the name of
// its first field, which a body over the limit fills. Each is keyed.
func decisionBodyRoutes() []struct{ name, path, valid, first string } {
	hash := strings.Repeat("ab", 32)
	return []struct{ name, path, valid, first string }{
		{"propose", revisionsPath("a/b"), proposalDoc().String(), "title"},
		{"decide", decidePath("a/b", 1), `{"outcome":"accept","content_hash":"` + hash + `"}`, "outcome"},
	}
}

func TestIntegrationEveryKeyedDecisionRouteNeedsExactlyOneIdempotencyKey(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	before := h.counts(t)
	for _, rt := range decisionBodyRoutes() {
		post := func(name string, keys []string, rule string) {
			res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: keys, body: rt.valid})
			res.failure(t, rt.name+": "+name, 400, "invalid", map[string]string{"field": "idempotency_key", "rule": rule})
		}
		post("no key", nil, "required")
		post("two key lines", []string{uuid.NewString(), uuid.NewString()}, "repeated")
		// The service checks the format of the one key there is.
		for _, bad := range []string{"", "has\ttab", strings.Repeat("k", 129)} {
			post("a key that is not one", []string{bad}, "printable_ascii_1_128")
		}
		// The checks run in the order of 09 §9.4: the query, then the key, then the body.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), query: "x=1", body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": a query before the key", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
		res = h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": the key before the body", 400, "invalid", map[string]string{"field": "idempotency_key", "rule": "required"})
	}
	h.wantCounts(t, "the refused requests", before)
}

func TestIntegrationADecisionRequestDocumentIsDecodedStrictly(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	before := h.counts(t)
	for _, rt := range decisionBodyRoutes() {
		tests := []struct {
			name, contentType, body, rule string
		}{
			{"a field that does not exist", "", strings.TrimSuffix(rt.valid, "}") + `,"canary":"` + decisionCanary + `"}`, "malformed"},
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
		// What a person decided is the document they signed: a second or a
		// capitalised member must not change the outcome or the hash it names.
		if rt.name == "decide" {
			hashA, hashB := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
			for _, c := range []strictCase{
				{"the outcome in two cases", `{"outcome":"reject","OUTCOME":"accept","content_hash":"` + hashA + `","reason":"no"}`},
				{"the hash in two cases", `{"outcome":"accept","content_hash":"` + hashA + `","CONTENT_HASH":"` + hashB + `"}`},
				{"the hash twice", `{"outcome":"accept","content_hash":"` + hashA + `","content_hash":"` + hashB + `"}`},
				{"the reason twice", `{"outcome":"reject","content_hash":"` + hashA + `","reason":"a","reason":"b"}`},
			} {
				tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
			}
		}
		// Inside the nested shapes of a proposal.
		if rt.name == "propose" {
			for _, c := range []strictCase{
				{"a chosen option with its key twice", strings.Replace(rt.valid, `"chosen":{"key":"redis",`, `"chosen":{"key":"redis","key":"redis",`, 1)},
				{"a chosen option with a member in capitals", strings.Replace(rt.valid, `"chosen":{"key":"redis",`, `"chosen":{"KEY":"redis",`, 1)},
				{"an alternative with its key twice", strings.Replace(rt.valid, `"alternatives":[{"key":"memcached",`, `"alternatives":[{"key":"memcached","key":"memcached",`, 1)},
				{"an alternative with a member in capitals", strings.Replace(rt.valid, `"alternatives":[{"key":"memcached",`, `"alternatives":[{"Key":"memcached",`, 1)},
				{"a reference with its url twice", strings.Replace(rt.valid, `"url":"https://example.com/bench"`, `"url":"https://example.com/bench","url":"https://example.com/other"`, 1)},
				{"a reference with a member in capitals", strings.Replace(rt.valid, `"url":"https://example.com/bench"`, `"URL":"https://example.com/bench"`, 1)},
				{"a chosen option with text that is not UTF-8", strings.Replace(rt.valid, `"chosen":{"key":"redis",`, "\"chosen\":{\"key\":\"redis\xff\",", 1)},
			} {
				if c.body == rt.valid {
					t.Fatalf("%s: the case changes nothing in %s", c.name, rt.valid)
				}
				tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
			}
		}
		for _, tt := range tests {
			r := jsonPost(rt.path, h.fresh(), uuid.NewString(), tt.body)
			r.contentType = tt.contentType
			res := h.do(t, r)
			doc := res.failure(t, rt.name+": "+tt.name, 400, "invalid", map[string]string{"field": "body", "rule": tt.rule})
			if strings.Contains(res.body, decisionCanary) || len(doc.Error.Message) > 200 {
				t.Errorf("%s: %s: the error echoes the document: %.200s", rt.name, tt.name, res.body)
			}
		}
		// A request with no body and no Content-Type at all.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: []string{uuid.NewString()}})
		res.failure(t, rt.name+": no body and no content type", 400, "invalid", map[string]string{"field": "body", "rule": "content_type"})
	}
	h.wantCounts(t, "the refused requests", before)
	if strings.Contains(h.logs.String(), decisionCanary) {
		t.Errorf("the log holds the document:\n%s", h.logs)
	}
}

func TestIntegrationAnUnknownRouteOrMethodOfTheDecisionRoutesIsNotFoundAfterAuthentication(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/decisions"},                              // there is no list of records
		{http.MethodPost, "/decisions"},                             // likewise
		{http.MethodPut, "/decisions/a%2Fb"},                        // a route with another method
		{http.MethodPost, "/decisions/a%2Fb"},                       // a GET route
		{http.MethodDelete, "/decisions/a%2Fb"},                     // likewise
		{http.MethodGet, "/decisions/a%2Fb/revisions"},              // a POST route: there is no list of revisions
		{http.MethodPut, "/decisions/a%2Fb/revisions"},              // another method
		{http.MethodGet, "/decisions/a%2Fb/revisions/1"},            // no route: a revision has no path of its own
		{http.MethodGet, "/decisions/a%2Fb/revisions/1/decision"},   // a POST route
		{http.MethodPost, "/decisions/a%2Fb/revisions/1"},           // no route
		{http.MethodPost, "/decisions/a%2Fb/revisions/1/decisions"}, // no such route
		{http.MethodPost, "/decisions/a%2Fb/revisions/1/decision/x"},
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

// TestIntegrationADecisionRecordOfAnotherWorkspaceIsNotFound is the cross-workspace
// case of TEST-NEG-01 for every route that names a subject: a caller whose kind may
// do the operation gets 404, never 403, and neither workspace changes.
func TestIntegrationADecisionRecordOfAnotherWorkspaceIsNotFound(t *testing.T) {
	t.Parallel()
	h := newDecisionAPI(t)
	other := newFixture(t)
	ctx := postgrestest.Context(t)
	const theirs = "theirs/subject"
	res, err := other.svc.Decisions.Propose(ctx, other.human, decision.ProposeInput{
		SubjectKey: theirs, OwnerID: &other.human.PrincipalID, Title: "Theirs", Context: "Not yours",
		Chosen: decision.Option{Key: "redis", Summary: "Use redis", Rationale: "Theirs"}, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	before, otherBefore := h.counts(t), countDecisionRows(t, h.pool, other.ws.ID)
	notFound := map[string]string{"rule": "no_record_for_subject"}
	for _, c := range []struct{ who, credential string }{{"an agent", h.f.token.Secret}, {"a person", h.fresh()}} {
		h.do(t, request{method: http.MethodGet, path: decisionPath(theirs), credential: c.credential}).
			failure(t, c.who+": show", 404, "not_found", notFound)
		h.do(t, jsonPost(revisionsPath(theirs), c.credential, uuid.NewString(), proposalDoc().with("expected_latest_revision", 1, "owner", absent).String())).
			failure(t, c.who+": propose on top of it", 404, "not_found", notFound)
	}
	h.do(t, jsonPost(decidePath(theirs, 1), h.fresh(), uuid.NewString(), decideDoc("accept", res.ContentHash).String())).
		failure(t, "a person: decide", 404, "not_found", notFound)
	h.wantCounts(t, "the refused requests", before)
	if got := countDecisionRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's decision rows are %+v, want %+v", got, otherBefore)
	}
	if v, err := other.svc.Decisions.Show(ctx, other.human, theirs); err != nil || v.Revisions[0].Status != decision.StatusProposed || v.Revisions[0].Decision != nil {
		t.Errorf("the other workspace's record = (%+v, %v), want its revision still proposed", v, err)
	}

	// The same key in both workspaces is two records: a proposal here is the first of
	// this workspace, not a revision of theirs.
	d := h.do(t, jsonPost(revisionsPath(theirs), h.fresh(), uuid.NewString(), proposalDoc().String())).success(t, "the same key here", "cohivela.decision.proposed.v1")
	if d["revision_no"] != float64(1) || d["decision_id"] == res.DecisionID.String() {
		t.Errorf("the same key here = %v, want revision 1 of a record of this workspace", d)
	}
	if got := countDecisionRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's decision rows are %+v after a proposal here, want %+v", got, otherBefore)
	}
}

func TestParseRevisionNo(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{"1": 1, "2": 2, "10": 10, "2147483647": math.MaxInt32} {
		if got, err := parseRevisionNo(in); err != nil || got != want {
			t.Errorf("parseRevisionNo(%q) = (%d, %v), want %d", in, got, err, want)
		}
	}
	for in, rule := range map[string]string{
		"": "integer", "abc": "integer", "-1": "integer", "+1": "integer", "01": "integer", "00": "integer", "1.0": "integer",
		" 1": "integer", "1 ": "integer", "0x1": "integer", "1e0": "integer", "\u0661": "integer", // an Arabic-Indic digit
		"0": "min_1", "2147483648": "max_int32", "99999999999999999999": "max_int32",
	} {
		got, err := parseRevisionNo(in)
		e, ok := errors.AsType[*errs.Error](err)
		if !ok || e.Kind != errs.Invalid || e.Detail["field"] != "revision_no" || e.Detail["rule"] != rule || len(e.Detail) != 2 || got != 0 {
			t.Errorf("parseRevisionNo(%q) = (%d, %v), want invalid with field revision_no and rule %s", in, got, err, rule)
		}
		if in != "" && len(in) > 2 && strings.Contains(err.Error(), in) {
			t.Errorf("parseRevisionNo(%q): the error echoes the input: %v", in, err)
		}
	}
}

// TestTheErrorsOfProposingNameTheFieldsOfTheRequest: the service names the ID of
// the owner, where the request document has owner, so an error is renamed to the
// field the client sent (09 §9.4). Only the field detail changes, and the fields
// that are the request's own stay, with their dotted names for what a list or an
// option holds.
func TestTheErrorsOfProposingNameTheFieldsOfTheRequest(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	tests := []struct {
		name, field, wantField string
	}{
		{"the owner", "owner_id", "owner"},
		{"a title", "title", "title"},
		{"a chosen summary", "chosen.summary", "chosen.summary"},
		{"an alternative's reason", "alternatives.rejection_reason", "alternatives.rejection_reason"},
		{"a reference's URL", "references.url", "references.url"},
		{"the expected revision", "expected_latest_revision", "expected_latest_revision"},
		{"the owner of a request that is the caller's", "actor", "actor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orig := errs.E(errs.Invalid, "decision.Propose", map[string]string{"field": tt.field, "rule": "x", "id": "kept"}, cause)
			got, ok := errors.AsType[*errs.Error](proposeRevisionError(orig))
			if !ok || got.Kind != errs.Invalid || got.Op != "decision.Propose" || got.Detail["rule"] != "x" || got.Detail["id"] != "kept" ||
				got.Detail["field"] != tt.wantField || len(got.Detail) != 3 || !errors.Is(got, cause) {
				t.Errorf("renamed error = %v, want field %s and nothing else changed", got, tt.wantField)
			}
		})
	}
	// An error with no field, a conflict, is not touched.
	conflict := errs.E(errs.RevisionConflict, "decision.Propose", map[string]string{"expected_latest_revision": "1", "latest_revision": "2"}, cause)
	if got := proposeRevisionError(conflict); got != conflict {
		t.Errorf("an error with no field was changed: %v", got)
	}
	if got := proposeRevisionError(cause); got != cause {
		t.Errorf("an error that is not an errs.Error was changed: %v", got)
	}
}
