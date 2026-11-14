package brief_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/brief"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
	"github.com/anhanavn/cohivela/internal/validity"
)

type fixture struct {
	env                   tenancytest.Env
	tasks                 *task.Service
	decisions             *decision.Service
	validity              *validity.Service
	briefs                *brief.Service
	human, agent, service tenancy.Actor
	otherHuman            tenancy.Actor
}

func newFixture(t testing.TB) fixture {
	t.Helper()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, other := env.Workspace(t)
	return fixture{env: env, tasks: task.NewService(env.Pool, env.Clock, env.IDs), decisions: decision.NewService(env.Pool, env.Clock, env.IDs),
		validity: validity.NewService(env.Pool, env.Clock, env.IDs), briefs: brief.NewService(env.Pool, env.Clock),
		human: human, agent: env.Principal(t, human, tenancy.KindAgent), service: env.Principal(t, human, tenancy.KindService), otherHuman: other}
}

func (f fixture) key(prefix string) string { return prefix + ":" + f.env.IDs.New().String() }

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
}

func (f fixture) propose(t testing.TB, subject string, expected int, chosen, alt string, reconsiders bool) decision.ProposeResult {
	t.Helper()
	in := decision.ProposeInput{SubjectKey: subject, ExpectedLatestRevision: expected, Title: "Title " + chosen, Context: "Context",
		Chosen:         decision.Option{Key: decision.OptionKey(chosen), Summary: "Use " + chosen, Rationale: "Because " + chosen},
		Alternatives:   []decision.Alternative{{Key: decision.OptionKey(alt), Summary: "Use " + alt, RejectionReason: "Not " + alt}},
		IdempotencyKey: tenancytest.NewKey()}
	if expected == 0 {
		owner := f.human.PrincipalID
		in.OwnerID = &owner
	}
	if reconsiders {
		in.Reconsiders, in.WhatChanged = true, "Load halved"
	}
	v, err := f.decisions.Propose(postgrestest.Context(t), f.agent, in)
	ok(t, err)
	return v
}

func (f fixture) decide(t testing.TB, subject string, r decision.ProposeResult, outcome decision.Outcome, reason string) {
	t.Helper()
	_, err := f.decisions.Decide(postgrestest.Context(t), f.human, decision.DecideInput{SubjectKey: subject, RevisionNo: r.RevisionNo,
		ContentHash: r.ContentHash, Outcome: outcome, Reason: reason, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
}

func (f fixture) newTask(t testing.TB, subjects ...string) task.Task {
	t.Helper()
	ctx := postgrestest.Context(t)
	tk, err := f.tasks.Create(ctx, f.human, task.CreateInput{Title: "Build the session layer", Objective: "Sessions survive restarts",
		Kind: task.KindEngineering, OwnerID: f.human.PrincipalID, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
	for _, s := range subjects {
		err = f.tasks.AddSubject(ctx, f.agent, task.AddSubjectInput{TaskID: tk.ID, SubjectKey: s, IdempotencyKey: tenancytest.NewKey()})
		ok(t, err)
	}
	return tk
}

func (f fixture) get(t testing.TB, actor tenancy.Actor, id uuid.UUID) brief.Brief {
	t.Helper()
	v, err := f.briefs.Get(postgrestest.Context(t), actor, id)
	ok(t, err)
	return v
}

func sectionOf(t testing.TB, b brief.Brief, subject string) brief.SubjectSection {
	t.Helper()
	for _, s := range b.Subjects {
		if s.SubjectKey == subject {
			return s
		}
	}
	t.Fatalf("brief has no section for %s", subject)
	return brief.SubjectSection{}
}

// TestIntegrationBriefShowsEverySection builds one task over four subjects:
// an accepted decision that needs revalidation with a flagged re-proposal
// pending, a subject without a record, a record without an accepted
// revision, and a rejection with a pending reconsideration.
func TestIntegrationBriefShowsEverySection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	var err error
	storage, missing, open, cache := "a."+f.key("storage"), "b."+f.key("missing"), "c."+f.key("queue"), "d."+f.key("cache")

	s1 := f.propose(t, storage, 0, "redis", "postgres", false)
	f.decide(t, storage, s1, decision.OutcomeAccept, "")
	dep := f.key("contract")
	_, err = f.validity.Declare(ctx, f.human, validity.DeclareInput{SubjectKey: storage, DependencyKey: dep, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
	_, err = f.validity.RecordVersion(ctx, f.service, validity.RecordInput{DependencyKey: dep, Label: "v1", ContentHash: [32]byte{1}, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
	_, err = f.validity.Validate(ctx, f.human, validity.ValidateInput{SubjectKey: storage, RevisionNo: 1, ContentHash: s1.ContentHash, Result: validity.ResultSupported,
		Rationale: "Checked", Checked: []validity.CheckedVersion{{DependencyKey: dep, Seq: 1}}, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
	_, err = f.validity.RecordVersion(ctx, f.service, validity.RecordInput{DependencyKey: dep, Label: "v2", ContentHash: [32]byte{2}, IdempotencyKey: tenancytest.NewKey()})
	ok(t, err)
	_, err = f.validity.Scan(ctx, f.service)
	ok(t, err)
	s2 := f.propose(t, storage, 1, "postgres", "redis", false) // re-proposes a rejected alternative, unacknowledged

	f.propose(t, open, 0, "kafka", "nats", false)
	c1 := f.propose(t, cache, 0, "memcached", "redis", false)
	f.decide(t, cache, c1, decision.OutcomeReject, "Too little memory")
	c2 := f.propose(t, cache, 1, "memcached", "redis", true)

	tk := f.newTask(t, cache, open, missing, storage)
	b := f.get(t, f.agent, tk.ID)

	if b.Schema != brief.Schema || b.Task.ID != tk.ID || b.Task.Title != tk.Title || b.GeneratedAt.IsZero() ||
		b.Task.CreatedBy != (brief.Written{By: f.human.PrincipalID, Kind: tenancy.KindHuman}) {
		t.Errorf("header = %s %+v at %v, want the task and a generated time", b.Schema, b.Task, b.GeneratedAt)
	}
	wantOmissions := fmt.Sprintf("[{%s no_decision_record} {%s no_accepted_revision} {%s no_accepted_revision}]", missing, open, cache)
	if got := fmt.Sprint(b.Omissions); got != fmt.Sprint(sortedOmissions(missing, open, cache)) {
		t.Errorf("omissions = %s, want %s", got, wantOmissions)
	}
	if len(b.Subjects) != 3 {
		t.Fatalf("sections = %d, want 3 (storage, queue, cache)", len(b.Subjects))
	}

	st := sectionOf(t, b, storage)
	if st.LatestRevision != 2 || st.Accepted == nil || st.Accepted.RevisionNo != 1 || st.Accepted.Chosen.Key != "redis" ||
		st.Accepted.ContentHash != s1.ContentHash || st.Accepted.AcceptedBy != f.human.PrincipalID || st.Accepted.Proposal.ProposedVia != decision.ProposedViaAgent {
		t.Errorf("storage accepted = %+v (latest %d), want revision 1 by the agent, accepted by the human", st.Accepted, st.LatestRevision)
	}
	if len(st.RejectedOptions) != 1 {
		t.Fatalf("storage rejected options = %+v, want postgres", st.RejectedOptions)
	}
	if ro := st.RejectedOptions[0]; ro.OptionKey != "postgres" || ro.Reason != "Not postgres" || ro.Source != decision.MatchedSourceAlternative ||
		ro.ReasonBy.ProposedVia != decision.ProposedViaAgent || ro.ReasonBy.Kind != tenancy.KindAgent || ro.RevisionNo != 1 || ro.DecidedBy != f.human.PrincipalID ||
		len(ro.Reconsiderations) != 1 || ro.Reconsiderations[0].RevisionNo != 2 || ro.Reconsiderations[0].Acknowledged {
		t.Errorf("storage rejection = %+v, want postgres rejected as revision 1's alternative, re-proposed unacknowledged in 2", ro)
	}
	if p := st.Pending; p == nil || p.RevisionNo != 2 || p.ContentHash != s2.ContentHash || p.Reproposal == nil || p.Reproposal.Acknowledged ||
		p.EarlierRejection == nil || p.EarlierRejection.Reason != "Not postgres" {
		t.Errorf("storage pending = %+v, want revision 2 flagged with the earlier rejection beside it", st.Pending)
	}
	if st.Validity.State != validity.StateNeedsRevalidation || st.Validity.LastValidation == nil || st.Validity.LastValidation.RevisionNo != 1 ||
		len(st.Validity.Latest) != 1 || st.Validity.Latest[0].Seq != 2 || len(st.OpenItems) != 1 || st.OpenItems[0].DependencyKey != dep {
		t.Errorf("storage validity = %s (last %+v, latest %+v), items %d, want needs_revalidation with one open item",
			st.Validity.State, st.Validity.LastValidation, st.Validity.Latest, len(st.OpenItems))
	}

	q := sectionOf(t, b, open)
	if q.Accepted != nil || q.Pending == nil || q.Pending.RevisionNo != 1 || q.Validity.State != validity.StateNotApplicable || len(q.RejectedOptions) != 0 {
		t.Errorf("queue section = %+v, want only a pending revision 1, validity not_applicable", q)
	}

	c := sectionOf(t, b, cache)
	if len(c.RejectedOptions) != 1 {
		t.Fatalf("cache rejected options = %+v, want memcached", c.RejectedOptions)
	}
	if ro := c.RejectedOptions[0]; ro.OptionKey != "memcached" || ro.Reason != "Too little memory" || ro.Source != decision.MatchedSourceRejectedRevision ||
		ro.ReasonBy.By != f.human.PrincipalID || ro.ReasonBy.Kind != tenancy.KindHuman || ro.ReasonBy.ProposedVia != "" || ro.Summary != "Use memcached" ||
		ro.SummaryBy != (brief.Written{By: f.agent.PrincipalID, Kind: tenancy.KindAgent, ProposedVia: decision.ProposedViaAgent}) ||
		len(ro.Reconsiderations) != 1 || !ro.Reconsiderations[0].Acknowledged || ro.Reconsiderations[0].WhatChanged != "Load halved" ||
		ro.Reconsiderations[0].Status != decision.StatusProposed {
		t.Errorf("cache rejection = %+v, want the human's reject with the acknowledged reconsideration", ro)
	}
	if p := c.Pending; p == nil || p.RevisionNo != c2.RevisionNo || p.WhatChanged != "Load halved" || p.Reproposal == nil || !p.Reproposal.Acknowledged {
		t.Errorf("cache pending = %+v, want the reconsideration", c.Pending)
	}
}

func sortedOmissions(missing, open, cache string) []brief.Omission {
	return []brief.Omission{
		{SubjectKey: missing, Reason: brief.OmissionNoDecisionRecord},
		{SubjectKey: open, Reason: brief.OmissionNoAcceptedRevision},
		{SubjectKey: cache, Reason: brief.OmissionNoAcceptedRevision},
	}
}

func TestIntegrationEveryKindReadsBriefsOfItsWorkspaceOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.newTask(t)
	for _, actor := range []tenancy.Actor{f.human, f.agent, f.service} {
		if b, err := f.briefs.Get(postgrestest.Context(t), actor, tk.ID); err != nil || len(b.Subjects) != 0 || len(b.Omissions) != 0 {
			t.Errorf("%s reads = (%+v, %v), want an empty brief", actor.Kind, b, err)
		}
	}
	for name, call := range map[string]func() error{
		"task in another workspace": func() error { _, err := f.briefs.Get(postgrestest.Context(t), f.otherHuman, tk.ID); return err },
		"unknown task":              func() error { _, err := f.briefs.Get(postgrestest.Context(t), f.agent, f.env.IDs.New()); return err },
	} {
		if err := call(); errs.KindOf(err) != errs.NotFound {
			t.Errorf("%s: error = %v, want not_found", name, err)
		}
	}
}

// TestIntegrationBriefReadsOneSnapshot races a brief against the acceptance
// of a newer revision (TEST-CONC-01): either order gives a consistent
// section. It cannot prove the snapshot itself, because validity is assessed
// for the accepted revision the view shows; that InReadTx holds one snapshot
// is tested in platform/postgres.
func TestIntegrationBriefReadsOneSnapshot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	for i := range 3 {
		t.Run(fmt.Sprint("round ", i), func(t *testing.T) {
			subject := f.key("storage")
			r1 := f.propose(t, subject, 0, "redis", "postgres", false)
			f.decide(t, subject, r1, decision.OutcomeAccept, "")
			_, err := f.validity.Validate(ctx, f.human, validity.ValidateInput{SubjectKey: subject, RevisionNo: 1, ContentHash: r1.ContentHash,
				Result: validity.ResultSupported, Rationale: "Checked", IdempotencyKey: tenancytest.NewKey()})
			ok(t, err)
			r2 := f.propose(t, subject, 1, "valkey", "postgres", false)
			tk := f.newTask(t, subject)

			var b brief.Brief
			errB, errD := postgrestest.Race(
				func() error {
					var err error
					b, err = f.briefs.Get(postgrestest.Context(t), f.agent, tk.ID)
					return err
				},
				func() error {
					_, err := f.decisions.Decide(postgrestest.Context(t), f.human, decision.DecideInput{SubjectKey: subject, RevisionNo: 2,
						ContentHash: r2.ContentHash, Outcome: decision.OutcomeAccept, IdempotencyKey: tenancytest.NewKey()})
					return err
				})
			if errB != nil || errD != nil {
				t.Fatalf("errors = (%v, %v), want both nil", errB, errD)
			}
			s := b.Subjects[0]
			switch s.Accepted.RevisionNo {
			case 1:
				if s.Validity.LastValidation == nil || s.Validity.LastValidation.RevisionNo != 1 || s.Pending == nil {
					t.Errorf("before the accept: validity %+v, pending %v, want revision 1's validation and revision 2 pending", s.Validity, s.Pending)
				}
			case 2:
				if s.Validity.LastValidation != nil || s.Validity.State != validity.StateNotTracked || s.Pending != nil {
					t.Errorf("after the accept: validity %+v, pending %v, want no validation of revision 2 and nothing pending", s.Validity, s.Pending)
				}
			default:
				t.Errorf("accepted revision = %d", s.Accepted.RevisionNo)
			}
		})
	}
}
