package wire

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// history is a record of three revisions: the second was rejected for a reason,
// and the third brings its chosen option back, so that a flag in revision 3 reads
// its earlier reason from revision 2.
func history() decision.View {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rev := func(n int) decision.RevisionView {
		return decision.RevisionView{
			Revision: decision.Revision{RevisionNo: n, Title: "Title", Chosen: decision.Option{Key: "valkey"}, ProposedVia: decision.ProposedViaAgent, CreatedAt: at},
			Status:   decision.StatusProposed,
		}
	}
	r1, r2, r3 := rev(1), rev(2), rev(3)
	r2.Status = decision.StatusRejected
	r2.Decision = &decision.HumanDecision{ID: uuid.New(), RevisionNo: 2, Outcome: decision.OutcomeReject, Reason: "Too slow", DecidedAt: at}
	r3.Reproposal = &decision.ReproposalMatch{OptionKey: "valkey", Acknowledged: true, MatchedRevisionNo: 2, MatchedSource: decision.MatchedSourceRejectedRevision}
	return decision.View{
		Record:    decision.Record{ID: uuid.New(), SubjectKey: "cache/engine", LatestRevisionNo: 3, CreatedAt: at},
		Revisions: []decision.RevisionView{r1, r2, r3},
	}
}

func TestOnlyRevisionKeepsTheOneRevisionAndTheRestOfTheDocument(t *testing.T) {
	t.Parallel()
	full := NewDecision(history())
	for _, n := range []int{1, 2, 3} {
		got, err := OnlyRevision("op", full, n)
		if err != nil || len(got.Revisions) != 1 || got.Revisions[0].RevisionNo != n {
			t.Fatalf("OnlyRevision(%d) = (%v, %v), want revision %d alone", n, got.Revisions, err, n)
		}
		if !reflect.DeepEqual(got.Revisions[0], full.Revisions[n-1]) {
			t.Errorf("OnlyRevision(%d) changed the revision:\n got %+v\nwant %+v", n, got.Revisions[0], full.Revisions[n-1])
		}
		rest, wantRest := got, full
		rest.Revisions, wantRest.Revisions = nil, nil
		if !reflect.DeepEqual(rest, wantRest) {
			t.Errorf("OnlyRevision(%d) changed the record's own fields:\n got %+v\nwant %+v", n, rest, wantRest)
		}
	}
	if len(full.Revisions) != 3 {
		t.Errorf("the document given has %d revisions after the calls, want its 3", len(full.Revisions))
	}
	// The flag of revision 3 still reads its earlier reason, which lives in revision 2.
	only, err := OnlyRevision("op", full, 3)
	if err != nil || only.Revisions[0].Reproposal == nil || only.Revisions[0].Reproposal.EarlierReason != "Too slow" {
		t.Errorf("revision 3 alone = (%+v, %v), want its flag to carry the earlier reason", only.Revisions, err)
	}
}

func TestOnlyRevisionOfARevisionTheRecordLacksIsNotFound(t *testing.T) {
	t.Parallel()
	full := NewDecision(history())
	for _, n := range []int{0, -1, 4, 1 << 30} {
		got, err := OnlyRevision("httpapi.showDecision", full, n)
		e, ok := errors.AsType[*errs.Error](err)
		if !ok || e.Kind != errs.NotFound || e.Op != "httpapi.showDecision" || !reflect.DeepEqual(e.Detail, map[string]string{"rule": "no_such_revision"}) {
			t.Errorf("OnlyRevision(%d) = %v, want not_found under the given op with the rule no_such_revision and no other detail", n, err)
		}
		if len(got.Revisions) != 0 {
			t.Errorf("OnlyRevision(%d) returned revisions %v with its error", n, got.Revisions)
		}
	}
}
