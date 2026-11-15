package decision_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// decide builds a valid decision on revision no of subject with its hash.
func decide(subject string, no int, hash [32]byte, outcome decision.Outcome) decision.DecideInput {
	in := decision.DecideInput{SubjectKey: subject, RevisionNo: no, ContentHash: hash, Outcome: outcome, IdempotencyKey: tenancytest.NewKey()}
	if outcome == decision.OutcomeReject {
		in.Reason = "Rejected " + canary
	}
	return in
}

func (f fixture) decide(t testing.TB, actor tenancy.Actor, in decision.DecideInput) decision.DecideResult {
	t.Helper()
	res, err := f.decisions.Decide(postgrestest.Context(t), actor, in)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	return res
}

func (f fixture) show(t testing.TB, subject string) decision.View {
	t.Helper()
	v, err := f.decisions.Show(postgrestest.Context(t), f.human, subject)
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	return v
}

// decisionRows sums up a workspace's decision state: human decisions,
// idempotency claims and every record's (latest, accepted) pointers. Assertion-only SELECT.
func (f fixture) decisionRows(t testing.TB, ws uuid.UUID) string {
	t.Helper()
	var decisions, claims int
	var pointers string
	err := postgrestest.In(f.env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM human_decisions WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1),
		(SELECT coalesce(string_agg(latest_revision_no || '/' || coalesce(accepted_revision_no::text, '-'), ',' ORDER BY id), '')
		   FROM decision_records WHERE workspace_id = $1)`, ws).Scan(&decisions, &claims, &pointers)
	if err != nil {
		t.Fatalf("count decision rows: %v", err)
	}
	return fmt.Sprintf("decisions=%d claims=%d pointers=%s", decisions, claims, pointers)
}

// acceptedNo returns the record's accepted revision, -1 for none.
func acceptedNo(v decision.View) int {
	if v.Record.AcceptedRevisionNo == nil {
		return -1
	}
	return *v.Record.AcceptedRevisionNo
}

func statuses(v decision.View) []decision.Status {
	out := make([]decision.Status, len(v.Revisions))
	for i, r := range v.Revisions {
		out[i] = r.Status
	}
	return out
}

func sameDecision(a, b decision.HumanDecision) bool {
	return a.ID == b.ID && a.RevisionNo == b.RevisionNo && a.ContentHash == b.ContentHash && a.Outcome == b.Outcome &&
		a.Reason == b.Reason && a.DecidedBy == b.DecidedBy && a.DecidedAt.Equal(b.DecidedAt)
}

func TestIntegrationDecideAcceptsAndRejectsTheLatestRevision(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	r1 := f.propose(t, f.agent, f.first(subject))

	accepted := f.decide(t, f.human, decide(subject, 1, r1.ContentHash, decision.OutcomeAccept))
	d := accepted.Decision
	if accepted.DecisionID != r1.DecisionID || d.RevisionNo != 1 || d.ContentHash != r1.ContentHash || d.Outcome != decision.OutcomeAccept ||
		d.Reason != "" || d.DecidedBy != f.human.PrincipalID || d.ID == uuid.Nil || d.DecidedAt.IsZero() {
		t.Fatalf("accept = %+v, want an accept of revision 1 with its hash, by the human, without a reason", accepted)
	}
	v := f.show(t, subject)
	if acceptedNo(v) != 1 || v.Revisions[0].Status != decision.StatusAccepted ||
		v.Revisions[0].Decision == nil || !sameDecision(*v.Revisions[0].Decision, d) {
		t.Fatalf("after accept: record %+v, revision 1 %+v, want revision 1 accepted with the returned decision", v.Record, v.Revisions[0])
	}

	r2 := f.propose(t, f.agent, f.next(subject, 1))
	rejected := f.decide(t, f.human, decide(subject, 2, r2.ContentHash, decision.OutcomeReject))
	if rejected.Decision.Outcome != decision.OutcomeReject || rejected.Decision.Reason != "Rejected "+canary {
		t.Errorf("reject = %+v, want a reject with its reason", rejected.Decision)
	}
	if v := f.show(t, subject); acceptedNo(v) != 1 || fmt.Sprint(statuses(v)) != "[accepted rejected]" {
		t.Errorf("after reject: accepted %d, statuses %v, want 1, [accepted rejected]", acceptedNo(v), statuses(v))
	}

	r3 := f.propose(t, f.agent, f.next(subject, 2))
	f.decide(t, f.human, decide(subject, 3, r3.ContentHash, decision.OutcomeAccept))
	if v := f.show(t, subject); acceptedNo(v) != 3 || fmt.Sprint(statuses(v)) != "[superseded rejected accepted]" {
		t.Errorf("after second accept: accepted %d, statuses %v, want 3, [superseded rejected accepted]", acceptedNo(v), statuses(v))
	}
}

func TestIntegrationDecideRefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	open := f.subject()
	r1 := f.propose(t, f.agent, f.first(open))
	r2 := f.propose(t, f.agent, f.next(open, 1))
	decided := f.subject()
	d1 := f.propose(t, f.agent, f.first(decided))
	f.decide(t, f.human, decide(decided, 1, d1.ContentHash, decision.OutcomeAccept))
	forged := f.agent
	forged.Kind = tenancy.KindHuman // an actor claiming a kind its principal does not have

	tests := []struct {
		name   string
		actor  tenancy.Actor
		in     decision.DecideInput
		kind   errs.Kind
		detail string
	}{
		{"revision no longer the latest", f.human, decide(open, 1, r1.ContentHash, decision.OutcomeAccept), errs.RevisionConflict, "latest_revision=2"},
		{"revision beyond the latest", f.human, decide(open, 3, r2.ContentHash, decision.OutcomeAccept), errs.NotFound, "rule=no_such_revision"},
		{"subject without a record", f.human, decide(f.subject(), 1, r1.ContentHash, decision.OutcomeAccept), errs.NotFound, "rule=no_record_for_subject"},
		{"content hash of another revision", f.human, decide(open, 2, r1.ContentHash, decision.OutcomeAccept), errs.RevisionConflict, "rule=content_changed"},
		{"reject with a hash that matches nothing", f.human, decide(open, 2, [32]byte{9}, decision.OutcomeReject), errs.RevisionConflict, "rule=content_changed"},
		{"accept an accepted revision", f.human, decide(decided, 1, d1.ContentHash, decision.OutcomeAccept), errs.RevisionConflict, "rule=already_decided"},
		{"reject an accepted revision", f.human, decide(decided, 1, d1.ContentHash, decision.OutcomeReject), errs.RevisionConflict, "rule=already_decided"},
		{"actor whose principal is not human", forged, decide(open, 2, r2.ContentHash, decision.OutcomeAccept), errs.Invalid, "rule=human_principal_in_workspace"},
		{"reject without a reason", f.human, func() decision.DecideInput {
			in := decide(open, 2, r2.ContentHash, decision.OutcomeReject)
			in.Reason = ""
			return in
		}(), errs.Invalid, "field=reason"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := f.decisionRows(t, f.human.WorkspaceID)
			_, err := f.decisions.Decide(postgrestest.Context(t), tt.actor, tt.in)
			requireKind(t, err, tt.kind, tt.detail)
			if after := f.decisionRows(t, f.human.WorkspaceID); after != before {
				t.Errorf("rows = %s, want %s: nothing written, key unclaimed", after, before)
			}
		})
	}
}

// TestIntegrationOnlyHumansDecide covers the authority matrix cells that deny
// accept and reject to agents and services (TEST-NEG-02).
func TestIntegrationOnlyHumansDecide(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	r1 := f.propose(t, f.agent, f.first(subject))
	robot := f.agent
	robot.Kind = "robot"
	for _, actor := range []tenancy.Actor{f.agent, f.service, robot} {
		for _, outcome := range []decision.Outcome{decision.OutcomeAccept, decision.OutcomeReject} {
			t.Run(string(actor.Kind)+" "+string(outcome), func(t *testing.T) {
				before := f.decisionRows(t, f.human.WorkspaceID)
				_, err := f.decisions.Decide(postgrestest.Context(t), actor, decide(subject, 1, r1.ContentHash, outcome))
				requireKind(t, err, errs.Forbidden, "")
				if after := f.decisionRows(t, f.human.WorkspaceID); after != before {
					t.Errorf("rows = %s, want %s", after, before)
				}
			})
		}
	}
	if v := f.show(t, subject); v.Revisions[0].Status != decision.StatusProposed {
		t.Errorf("status = %s, want proposed", v.Revisions[0].Status)
	}
}

func TestIntegrationDecideIsScopedToTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	r1 := f.propose(t, f.agent, f.first(subject))
	mine, theirs := f.decisionRows(t, f.human.WorkspaceID), f.decisionRows(t, f.otherHuman.WorkspaceID)
	_, err := f.decisions.Decide(postgrestest.Context(t), f.otherHuman, decide(subject, 1, r1.ContentHash, decision.OutcomeAccept))
	requireKind(t, err, errs.NotFound, "rule=no_record_for_subject")
	if m, o := f.decisionRows(t, f.human.WorkspaceID), f.decisionRows(t, f.otherHuman.WorkspaceID); m != mine || o != theirs {
		t.Errorf("rows after a cross-workspace decision = %s / %s, want %s / %s", m, o, mine, theirs)
	}
}

// TestIntegrationConcurrentDecisionsHaveOneWinner races two humans on one
// revision, and a decision against a newer proposal (TEST-CONC-01, TEST-CONC-02).
func TestIntegrationConcurrentDecisionsHaveOneWinner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	second := f.env.Principal(t, f.human, tenancy.KindHuman)
	for _, tt := range []struct {
		name string
		a, b decision.Outcome
	}{
		{"accept and accept", decision.OutcomeAccept, decision.OutcomeAccept},
		{"accept and reject", decision.OutcomeAccept, decision.OutcomeReject},
		{"reject and reject", decision.OutcomeReject, decision.OutcomeReject},
	} {
		t.Run(tt.name, func(t *testing.T) {
			subject := f.subject()
			r1 := f.propose(t, f.agent, f.first(subject))
			var won decision.DecideResult
			var mu sync.Mutex
			call := func(actor tenancy.Actor, outcome decision.Outcome) func() error {
				return func() error {
					res, err := f.decisions.Decide(postgrestest.Context(t), actor, decide(subject, 1, r1.ContentHash, outcome))
					if err == nil {
						mu.Lock()
						won = res
						mu.Unlock()
					}
					return err
				}
			}
			errA, errB := postgrestest.Race(call(f.human, tt.a), call(second, tt.b))
			if (errA == nil) == (errB == nil) {
				t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
			}
			if errA == nil {
				errA = errB
			}
			requireKind(t, errA, errs.RevisionConflict, "rule=already_decided")
			var n int
			if err := postgrestest.In(f.env.Pool, f.human.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM human_decisions
				WHERE workspace_id = $1 AND decision_id = $2`, f.human.WorkspaceID, r1.DecisionID).Scan(&n); err != nil || n != 1 {
				t.Fatalf("human decisions on the record = (%d, %v), want 1", n, err)
			}
			v := f.show(t, subject)
			got := v.Revisions[0].Decision
			if got == nil || !sameDecision(*got, won.Decision) {
				t.Fatalf("stored decision = %+v, want the winner's %+v", got, won.Decision)
			}
			if want := map[decision.Outcome]int{decision.OutcomeAccept: 1, decision.OutcomeReject: -1}[won.Decision.Outcome]; acceptedNo(v) != want {
				t.Errorf("accepted revision = %d, want %d for a winning %s", acceptedNo(v), want, won.Decision.Outcome)
			}
		})
	}

	// A reject of revision 1 (chosen redis) races a proposal that chooses redis
	// again. Serial orders differ visibly: decision first, the proposal is
	// flagged against it; proposal first, the decision is refused. A decision
	// that slipped past the proposal's lock would leave revision 2 unflagged
	// beside a rejection of revision 1, which no serial order produces.
	t.Run("reject and a newer proposal of the same option", func(t *testing.T) {
		subject := f.subject()
		r1 := f.propose(t, f.agent, f.first(subject))
		var r2 decision.ProposeResult
		errDecide, errPropose := postgrestest.Race(
			func() error {
				_, err := f.decisions.Decide(postgrestest.Context(t), f.human, decide(subject, 1, r1.ContentHash, decision.OutcomeReject))
				return err
			},
			func() error {
				var err error
				r2, err = f.decisions.Propose(postgrestest.Context(t), f.agent, f.next(subject, 1))
				return err
			})
		if errPropose != nil {
			t.Fatalf("propose: %v, want success in every order", errPropose)
		}
		v := f.show(t, subject)
		if errDecide == nil {
			m := r2.Reproposal
			if m == nil || m.OptionKey != "redis" || m.Acknowledged || m.MatchedRevisionNo != 1 || m.MatchedSource != decision.MatchedSourceRejectedRevision {
				t.Errorf("decision first: revision 2 match = %+v, want redis flagged against revision 1's rejection", m)
			}
			if fmt.Sprint(statuses(v)) != "[rejected proposed]" {
				t.Errorf("decision first: statuses = %v, want [rejected proposed]", statuses(v))
			}
			return
		}
		requireKind(t, errDecide, errs.RevisionConflict, "latest_revision=2")
		if r2.Reproposal != nil || fmt.Sprint(statuses(v)) != "[bypassed proposed]" || acceptedNo(v) != -1 {
			t.Errorf("proposal first: match %+v, statuses %v, accepted %d, want none, [bypassed proposed], -1", r2.Reproposal, statuses(v), acceptedNo(v))
		}
	})
}

func TestIntegrationDecideIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	r1 := f.propose(t, f.agent, f.first(subject))
	in := decide(subject, 1, r1.ContentHash, decision.OutcomeReject)
	var mu sync.Mutex
	var got []decision.DecideResult
	call := func() error {
		res, err := f.decisions.Decide(postgrestest.Context(t), f.human, in)
		mu.Lock()
		got = append(got, res)
		mu.Unlock()
		return err
	}
	if errA, errB := postgrestest.Race(call, call); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0].DecisionID != got[1].DecisionID || !sameDecision(got[0].Decision, got[1].Decision) {
		t.Errorf("results = %+v and %+v, want the same decision", got[0], got[1])
	}

	before := f.decisionRows(t, f.human.WorkspaceID)
	changed := in
	changed.Reason = "Different " + canary
	_, err := f.decisions.Decide(postgrestest.Context(t), f.human, changed)
	requireKind(t, err, errs.IdempotencyConflict, "operation=decision.decide")
	if after := f.decisionRows(t, f.human.WorkspaceID); after != before {
		t.Errorf("rows = %s, want %s", after, before)
	}

	// The key is scoped to the principal and the operation: another human, or
	// the same human proposing, with this key is a separate claim.
	second := f.env.Principal(t, f.human, tenancy.KindHuman)
	other := f.subject()
	o1 := f.propose(t, f.agent, f.first(other))
	theirs := decide(other, 1, o1.ContentHash, decision.OutcomeReject)
	theirs.IdempotencyKey = in.IdempotencyKey
	if res, err := f.decisions.Decide(postgrestest.Context(t), second, theirs); err != nil || res.Decision.DecidedBy != second.PrincipalID || res.DecisionID != o1.DecisionID {
		t.Errorf("same key by another human = (%+v, %v), want that human's own decision", res, err)
	}
	proposal := f.next(other, 1)
	proposal.IdempotencyKey = in.IdempotencyKey
	if res, err := f.decisions.Propose(postgrestest.Context(t), f.human, proposal); err != nil || res.RevisionNo != 2 {
		t.Errorf("same key for a proposal = (%+v, %v), want revision 2", res, err)
	}

	// A replay still returns the original result after newer history.
	f.propose(t, f.agent, f.next(subject, 1))
	replay := f.decide(t, f.human, in)
	if replay.DecisionID != got[0].DecisionID || !sameDecision(replay.Decision, got[0].Decision) {
		t.Errorf("replay after a newer revision = %+v, want %+v", replay, got[0])
	}
}

// TestIntegrationReproposalMatchesRealDecisions runs re-proposal matching
// over decisions recorded by Decide (§3.3): the most recent verdict counts,
// and each of the five statuses appears.
func TestIntegrationReproposalMatchesRealDecisions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	choose := func(expected int, chosen, alternative string) decision.ProposeInput {
		in := f.next(subject, expected)
		in.Chosen.Key = decision.OptionKey(chosen)
		in.Alternatives[0].Key = decision.OptionKey(alternative)
		return in
	}
	match := func(m *decision.ReproposalMatch) string {
		if m == nil {
			return "none"
		}
		return fmt.Sprintf("%s ack=%t rev=%d %s", m.OptionKey, m.Acknowledged, m.MatchedRevisionNo, m.MatchedSource)
	}

	r1 := f.propose(t, f.agent, f.first(subject)) // chooses redis over postgres
	f.decide(t, f.human, decide(subject, 1, r1.ContentHash, decision.OutcomeAccept))

	r2 := f.propose(t, f.agent, choose(1, "postgres", "redis"))
	if got := match(r2.Reproposal); got != "postgres ack=false rev=1 alternative" {
		t.Errorf("revision 2 match = %s, want postgres flagged against revision 1's alternative", got)
	}
	f.decide(t, f.human, decide(subject, 2, r2.ContentHash, decision.OutcomeReject))

	in3 := choose(2, "postgres", "redis")
	in3.Reconsiders, in3.WhatChanged = true, "Load halved "+canary
	r3 := f.propose(t, f.agent, in3)
	if got := match(r3.Reproposal); got != "postgres ack=true rev=2 rejected_revision" {
		t.Errorf("revision 3 match = %s, want an acknowledged reconsideration of revision 2's rejection", got)
	}
	f.decide(t, f.human, decide(subject, 3, r3.ContentHash, decision.OutcomeAccept))

	r4 := f.propose(t, f.agent, choose(3, "redis", "postgres"))
	if got := match(r4.Reproposal); got != "redis ack=false rev=3 alternative" {
		t.Errorf("revision 4 match = %s, want redis flagged against revision 3's alternative", got)
	}
	// postgres was rejected in revisions 1 and 2, then accepted in revision 3: no longer rejected.
	r5 := f.propose(t, f.agent, choose(4, "postgres", "redis"))
	if got := match(r5.Reproposal); got != "none" {
		t.Errorf("revision 5 match = %s, want none: the most recent verdict on postgres is accepted", got)
	}

	v := f.show(t, subject)
	if got := fmt.Sprint(statuses(v)); got != "[superseded rejected accepted bypassed proposed]" {
		t.Errorf("statuses = %s, want [superseded rejected accepted bypassed proposed]", got)
	}
	if got := match(v.Revisions[2].Reproposal); got != match(r3.Reproposal) {
		t.Errorf("stored match of revision 3 = %s, want %s", got, match(r3.Reproposal))
	}
}

// TestIntegrationReproposalFlagIsWrittenOnce checks that a flag records what
// the proposer could see at proposal time: later decisions never rewrite it,
// and matching is an exact option key (§3.3).
func TestIntegrationReproposalFlagIsWrittenOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	subject := f.subject()
	choose := func(expected int, chosen, alternative string) decision.ProposeInput {
		in := f.next(subject, expected)
		in.Chosen.Key, in.Alternatives[0].Key = decision.OptionKey(chosen), decision.OptionKey(alternative)
		return in
	}
	r1 := f.propose(t, f.agent, f.first(subject)) // redis over postgres
	f.decide(t, f.human, decide(subject, 1, r1.ContentHash, decision.OutcomeAccept))

	// A similar option under another key is not a re-proposal (lexical matching is an M2 candidate).
	r2 := f.propose(t, f.agent, choose(1, "postgres-ha", "redis"))
	if r2.Reproposal != nil {
		t.Errorf("revision 2 match = %+v, want none: postgres-ha is not postgres", r2.Reproposal)
	}
	f.decide(t, f.human, decide(subject, 2, r2.ContentHash, decision.OutcomeReject))
	// The exact key, written differently, normalizes to the rejected key and is flagged.
	r3 := f.propose(t, f.agent, choose(2, "  PostgreS ", "redis"))
	if m := r3.Reproposal; m == nil || m.OptionKey != "postgres" || m.Acknowledged || m.MatchedRevisionNo != 1 {
		t.Fatalf("revision 3 match = %+v, want postgres flagged against revision 1", m)
	}
	// Accepting revision 3 makes postgres accepted; revision 3's stored flag stays as it was.
	f.decide(t, f.human, decide(subject, 3, r3.ContentHash, decision.OutcomeAccept))
	r4 := f.propose(t, f.agent, choose(3, "postgres", "redis"))
	if r4.Reproposal != nil {
		t.Errorf("revision 4 match = %+v, want none: postgres is accepted now", r4.Reproposal)
	}
	v := f.show(t, subject)
	if m := v.Revisions[2].Reproposal; m == nil || *m != *r3.Reproposal {
		t.Errorf("stored match of revision 3 after later decisions = %+v, want %+v unchanged", m, r3.Reproposal)
	}
	if v.Revisions[1].Reproposal != nil {
		t.Errorf("revision 2 gained a match later: %+v", v.Revisions[1].Reproposal)
	}

	// Matching stays within one subject: redis, rejected here (revision 3's alternative),
	// is new in another subject that has decisions of its own.
	other := f.first(f.subject())
	other.Chosen.Key, other.Alternatives[0].Key = "kafka", "nats"
	o1 := f.propose(t, f.agent, other)
	f.decide(t, f.human, decide(other.SubjectKey, 1, o1.ContentHash, decision.OutcomeAccept))
	elsewhere := f.next(other.SubjectKey, 1)
	elsewhere.Chosen.Key, elsewhere.Alternatives[0].Key = "redis", "kafka"
	if r := f.propose(t, f.agent, elsewhere); r.Reproposal != nil {
		t.Errorf("another subject choosing redis = %+v, want no match", r.Reproposal)
	}
}
