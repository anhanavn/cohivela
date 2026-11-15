package decision_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// canary marks content; it must never appear in an error (TEST-NEG-08).
const canary = "canary-decision-content-3"

type fixture struct {
	env                   tenancytest.Env
	decisions             *decision.Service
	human, agent, service tenancy.Actor
	otherHuman            tenancy.Actor
}

func newFixture(t testing.TB) fixture {
	t.Helper()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, other := env.Workspace(t)
	return fixture{env: env, decisions: decision.NewService(env.Pool, env.Clock, env.IDs), human: human,
		agent: env.Principal(t, human, tenancy.KindAgent), service: env.Principal(t, human, tenancy.KindService), otherHuman: other}
}

// subject returns a fresh subject key for one test; it carries the canary,
// because subject keys count as content (GO-ERR-06).
func (f fixture) subject() string { return "storage:" + canary + "-" + f.env.IDs.New().String() }

// first is a valid first proposal for subject, owned by the fixture's human.
func (f fixture) first(subject string) decision.ProposeInput {
	owner := f.human.PrincipalID
	// Every content field carries the canary, so every failure path checks for leaks (TEST-NEG-08).
	return decision.ProposeInput{SubjectKey: subject, OwnerID: &owner, Title: "Session store " + canary, Context: "Shared sessions " + canary,
		Chosen:         decision.Option{Key: "Redis", Summary: "Use Redis " + canary, Rationale: "Fast " + canary},
		Alternatives:   []decision.Alternative{{Key: "postgres", Summary: "Use PostgreSQL " + canary, RejectionReason: "Load " + canary}},
		References:     []decision.Reference{{Label: "Bench " + canary, URL: "https://example.com/" + canary}},
		IdempotencyKey: tenancytest.NewKey()}
}

// next is a valid proposal on top of revision expected.
func (f fixture) next(subject string, expected int) decision.ProposeInput {
	in := f.first(subject)
	in.OwnerID, in.ExpectedLatestRevision, in.Title = nil, expected, "Session store, revised "+canary
	return in
}

func (f fixture) propose(t testing.TB, actor tenancy.Actor, in decision.ProposeInput) decision.ProposeResult {
	t.Helper()
	res, err := f.decisions.Propose(postgrestest.Context(t), actor, in)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	return res
}

// rows counts decision rows and idempotency claims of a workspace: assertion-only SELECTs.
func (f fixture) rows(t testing.TB, ws uuid.UUID) (records, revisions, claims int) {
	t.Helper()
	err := postgrestest.In(f.env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM decision_records WHERE workspace_id = $1),
		(SELECT count(*) FROM decision_revisions WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).Scan(&records, &revisions, &claims)
	if err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return records, revisions, claims
}

func requireKind(t testing.TB, err error, kind errs.Kind, detail string) {
	t.Helper()
	if errs.KindOf(err) != kind {
		t.Fatalf("error = %v, want kind %q", err, kind)
	}
	if detail != "" && !strings.Contains(err.Error(), detail) {
		t.Errorf("error = %v, want %s", err, detail)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error = %v leaks content", err)
	}
}

func TestIntegrationProposeCreatesAndAdvancesARecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	first := f.propose(t, f.agent, f.first(subject))
	if first.RevisionNo != 1 || first.Reproposal != nil {
		t.Fatalf("first proposal = %+v, want revision 1 without a match", first)
	}
	second := f.propose(t, f.human, f.next(subject, 1))
	if second.RevisionNo != 2 || second.DecisionID != first.DecisionID {
		t.Fatalf("second proposal = %+v, want revision 2 of the same record", second)
	}

	v, err := f.decisions.Show(postgrestest.Context(t), f.service, subject)
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if v.Record.LatestRevisionNo != 2 || v.Record.OwnerID != f.human.PrincipalID || v.Record.AcceptedRevisionNo != nil || len(v.Revisions) != 2 {
		t.Fatalf("record = %+v with %d revisions, want latest 2, the human owner, none accepted", v.Record, len(v.Revisions))
	}
	r1, r2 := v.Revisions[0], v.Revisions[1]
	if r1.Status != decision.StatusBypassed || r2.Status != decision.StatusProposed {
		t.Errorf("statuses = %s, %s, want bypassed, proposed", r1.Status, r2.Status)
	}
	if r1.ProposedVia != decision.ProposedViaAgent || r2.ProposedVia != decision.ProposedViaHuman || r1.AuthorID != f.agent.PrincipalID {
		t.Errorf("proposed via = %s, %s by %s, want agent then human", r1.ProposedVia, r2.ProposedVia, r1.AuthorID)
	}
	if r1.Chosen.Key != "redis" || len(r1.Alternatives) != 1 || r1.Alternatives[0].RejectionReason != "Load "+canary || r1.References[0].URL != "https://example.com/"+canary {
		t.Errorf("revision 1 content = %+v, want the normalized proposal as stored", r1.Revision)
	}
	if r1.ContentHash != first.ContentHash || decision.ContentHash(subject, r1.Revision) != first.ContentHash {
		t.Errorf("content hash: stored %x, returned %x; both must equal the hash of the stored content", r1.ContentHash, first.ContentHash)
	}
}

func TestIntegrationProposeRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	existing := f.subject()
	f.propose(t, f.agent, f.first(existing))
	f.propose(t, f.agent, f.next(existing, 1))
	agentOwner, foreignOwner := f.agent.PrincipalID, f.otherHuman.PrincipalID
	tests := []struct {
		name   string
		in     decision.ProposeInput
		kind   errs.Kind
		detail string
	}{
		{"stale expected revision", f.next(existing, 1), errs.RevisionConflict, "latest_revision=2"},
		{"expected revision ahead", f.next(existing, 5), errs.RevisionConflict, "latest_revision=2"},
		{"first proposal for an existing subject", f.first(existing), errs.RevisionConflict, "rule=record_exists"},
		{"later proposal for a subject without a record", f.next(f.subject(), 1), errs.NotFound, "rule=no_record_for_subject"},
		{"agent as owner", func() decision.ProposeInput { in := f.first(f.subject()); in.OwnerID = &agentOwner; return in }(), errs.Invalid, "field=owner_id"},
		{"owner in another workspace", func() decision.ProposeInput { in := f.first(f.subject()); in.OwnerID = &foreignOwner; return in }(), errs.Invalid, "field=owner_id"},
		{"reconsidering an option never rejected", func() decision.ProposeInput {
			in := f.next(existing, 2)
			in.Reconsiders, in.WhatChanged = true, canary
			return in
		}(), errs.Invalid, "rule=option_never_rejected"},
		{"title with content canary too long", func() decision.ProposeInput {
			in := f.first(f.subject())
			in.Title = canary + strings.Repeat("é", 200)
			return in
		}(), errs.Invalid, "field=title"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r0, v0, c0 := f.rows(t, f.human.WorkspaceID)
			_, err := f.decisions.Propose(postgrestest.Context(t), f.agent, tt.in)
			requireKind(t, err, tt.kind, tt.detail)
			if r, v, c := f.rows(t, f.human.WorkspaceID); r != r0 || v != v0 || c != c0 {
				t.Errorf("rows = (%d, %d, %d), want (%d, %d, %d): nothing written, key unclaimed", r, v, c, r0, v0, c0)
			}
		})
	}
}

func TestIntegrationDecisionRecordsAreScopedToTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	mine := f.propose(t, f.agent, f.first(subject))

	_, err := f.decisions.Show(postgrestest.Context(t), f.otherHuman, subject)
	requireKind(t, err, errs.NotFound, "")
	mineBefore, theirsBefore := fmtRows(f.rows(t, f.human.WorkspaceID)), fmtRows(f.rows(t, f.otherHuman.WorkspaceID))
	_, err = f.decisions.Propose(postgrestest.Context(t), f.otherHuman, f.next(subject, 1))
	requireKind(t, err, errs.NotFound, "")
	if mine, theirs := fmtRows(f.rows(t, f.human.WorkspaceID)), fmtRows(f.rows(t, f.otherHuman.WorkspaceID)); mine != mineBefore || theirs != theirsBefore {
		t.Errorf("rows after a cross-workspace proposal = %s / %s, want %s / %s", mine, theirs, mineBefore, theirsBefore)
	}

	// The same subject in another workspace is another record.
	in := f.first(subject)
	owner := f.otherHuman.PrincipalID
	in.OwnerID = &owner
	theirs := f.propose(t, f.otherHuman, in)
	if theirs.DecisionID == mine.DecisionID || theirs.RevisionNo != 1 {
		t.Errorf("other workspace's proposal = %+v, want its own record at revision 1", theirs)
	}
	_, err = f.decisions.Show(postgrestest.Context(t), f.human, "Bad Subject")
	requireKind(t, err, errs.Invalid, "field=subject_key")
}

func TestIntegrationConcurrentProposalsHaveOneWinner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tt := range []struct {
		name     string
		expected int
		detail   string
	}{
		{"two first proposals", 0, "rule=record_exists"},
		{"two proposals on revision 1", 1, "latest_revision=2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			subject := f.subject()
			if tt.expected == 1 {
				f.propose(t, f.agent, f.first(subject))
			}
			in := func() decision.ProposeInput {
				if tt.expected == 0 {
					return f.first(subject)
				}
				return f.next(subject, 1)
			}
			a, b := in(), in()
			errA, errB := postgrestest.Race(
				func() error { _, err := f.decisions.Propose(postgrestest.Context(t), f.agent, a); return err },
				func() error { _, err := f.decisions.Propose(postgrestest.Context(t), f.human, b); return err })
			if (errA == nil) == (errB == nil) {
				t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
			}
			if errA == nil {
				errA = errB
			}
			requireKind(t, errA, errs.RevisionConflict, tt.detail)
			v, err := f.decisions.Show(postgrestest.Context(t), f.human, subject)
			if want := tt.expected + 1; err != nil || len(v.Revisions) != want || v.Record.LatestRevisionNo != want {
				t.Errorf("record = (%d revisions, latest %d, %v), want %d", len(v.Revisions), v.Record.LatestRevisionNo, err, want)
			}
		})
	}
}

func TestIntegrationProposeIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	in := f.first(subject)
	var mu sync.Mutex
	var got []decision.ProposeResult
	call := func() error {
		res, err := f.decisions.Propose(postgrestest.Context(t), f.agent, in)
		mu.Lock()
		got = append(got, res)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0] != got[1] {
		t.Errorf("results = %+v and %+v, want the same revision", got[0], got[1])
	}
	changed := in
	changed.Chosen.Rationale = "Different " + canary
	_, err := f.decisions.Propose(postgrestest.Context(t), f.agent, changed)
	requireKind(t, err, errs.IdempotencyConflict, "operation=decision.propose")
	v, err := f.decisions.Show(postgrestest.Context(t), f.agent, subject)
	if err != nil || len(v.Revisions) != 1 {
		t.Errorf("revisions = (%d, %v), want 1", len(v.Revisions), err)
	}
	// The same key by another principal is a separate claim: here a stale proposal.
	other := f.next(subject, 1)
	other.IdempotencyKey = in.IdempotencyKey
	if res, err := f.decisions.Propose(postgrestest.Context(t), f.service, other); err != nil || res.RevisionNo != 2 {
		t.Errorf("same key by another principal = (%+v, %v), want revision 2", res, err)
	}
}

func fmtRows(records, revisions, claims int) string { return fmt.Sprint(records, revisions, claims) }

func TestIntegrationProposeRefusesAnUnknownActorKind(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	robot := f.agent
	robot.Kind = "robot"
	before := fmtRows(f.rows(t, f.human.WorkspaceID))
	_, err := f.decisions.Propose(postgrestest.Context(t), robot, f.first(f.subject()))
	requireKind(t, err, errs.Forbidden, "")
	if after := fmtRows(f.rows(t, f.human.WorkspaceID)); after != before {
		t.Errorf("rows = %s, want %s", after, before)
	}
}
