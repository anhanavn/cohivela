package brief

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

var human = uuid.MustParse("01890000-0000-7000-8000-000000000001")

// rev is a revision choosing chosen over alt, decided with outcome ("" for none).
func rev(no int, chosen, alt string, outcome decision.Outcome, status decision.Status) decision.RevisionView {
	r := decision.RevisionView{Status: status, Revision: decision.Revision{RevisionNo: no, Title: "T", ProposedVia: decision.ProposedViaAgent,
		Chosen:       decision.Option{Key: decision.OptionKey(chosen), Summary: "Use " + chosen},
		Alternatives: []decision.Alternative{{Key: decision.OptionKey(alt), Summary: "Use " + alt, RejectionReason: "Not " + alt}}}}
	if outcome != "" {
		r.Decision = &decision.HumanDecision{RevisionNo: no, Outcome: outcome, Reason: "Human says " + string(outcome), DecidedBy: human}
	}
	return r
}

func view(key string, accepted *int, revs ...decision.RevisionView) *decision.View {
	return &decision.View{Record: decision.Record{SubjectKey: key, LatestRevisionNo: len(revs), AcceptedRevisionNo: accepted}, Revisions: revs}
}

func intp(n int) *int { return &n }

func TestBuildListsOnlyOptionsWhoseLatestVerdictIsRejected(t *testing.T) {
	t.Parallel()
	// 1 accepts redis over postgres; 2 rejects memcached (alt redis); 3 accepts postgres (alt memcached) — postgres is accepted again.
	v := view("s", intp(3),
		rev(1, "redis", "postgres", decision.OutcomeAccept, decision.StatusSuperseded),
		rev(2, "memcached", "redis", decision.OutcomeReject, decision.StatusRejected),
		rev(3, "postgres", "memcached", decision.OutcomeAccept, decision.StatusAccepted))
	b := build(task.Task{}, "", []subject{{Key: "s", View: v}}, time.Time{})
	var got []string
	for _, ro := range b.Subjects[0].RejectedOptions {
		got = append(got, fmt.Sprintf("%s@%d/%s:%s", ro.OptionKey, ro.RevisionNo, ro.Source, ro.Reason))
	}
	// redis was accepted in 1 (a reject gives its alternatives no verdict); memcached's latest verdict is
	// revision 3's alternative; postgres, rejected in 1, was accepted in 3.
	if want := "[memcached@3/alternative:Not memcached]"; fmt.Sprint(got) != want {
		t.Errorf("rejected options = %v, want %s", got, want)
	}
	if b.Subjects[0].Pending != nil || b.Subjects[0].Accepted.RevisionNo != 3 || len(b.Omissions) != 0 {
		t.Errorf("section = %+v, want revision 3 accepted, nothing pending, no omission", b.Subjects[0])
	}
}

func TestBuildSortsSectionsAndOmissionsAndNeverReturnsNilLists(t *testing.T) {
	t.Parallel()
	b := build(task.Task{Title: "T"}, "", []subject{
		{Key: "z"},
		{Key: "b", View: view("b", nil, rev(1, "x", "y", "", decision.StatusProposed))},
		{Key: "a", View: view("a", nil, rev(1, "x", "y", "", decision.StatusProposed))},
		{Key: "c"},
	}, time.Unix(0, 0))
	var keys []string
	for _, s := range b.Subjects {
		keys = append(keys, s.SubjectKey)
		if s.RejectedOptions == nil || s.OpenItems == nil || s.Pending == nil || s.Pending.Alternatives == nil {
			t.Errorf("section %s has nil lists or no pending: %+v", s.SubjectKey, s)
		}
	}
	if fmt.Sprint(keys) != "[a b]" || fmt.Sprint(b.Omissions) != "[{a no_accepted_revision} {b no_accepted_revision} {c no_decision_record} {z no_decision_record}]" {
		t.Errorf("sections %v, omissions %v, want sorted by subject key", keys, b.Omissions)
	}
	if empty := build(task.Task{}, "", nil, time.Time{}); empty.Subjects == nil || empty.Omissions == nil || empty.Schema != Schema {
		t.Errorf("empty brief = %+v, want empty lists and the schema", empty)
	}
}

func TestBuildShowsTheEarlierRejectionBesideAFlaggedProposal(t *testing.T) {
	t.Parallel()
	pending := rev(2, "memcached", "redis", "", decision.StatusProposed)
	pending.Reproposal = &decision.ReproposalMatch{OptionKey: "memcached", MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision}
	v := view("s", nil, rev(1, "memcached", "redis", decision.OutcomeReject, decision.StatusRejected), pending)
	p := build(task.Task{}, "", []subject{{Key: "s", View: v}}, time.Time{}).Subjects[0].Pending
	if p == nil || p.EarlierRejection == nil || p.EarlierRejection.Reason != "Human says reject" || p.EarlierRejection.ReasonBy != (Written{By: human, Kind: tenancy.KindHuman}) ||
		p.EarlierRejection.Summary != "Use memcached" || p.EarlierRejection.SummaryBy.Kind != tenancy.KindAgent {
		t.Errorf("pending = %+v, want the human's reject reason beside it", p)
	}
}
