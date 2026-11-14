package brief

import (
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// Subject is what one snapshot read for one subject key. View is nil when the
// subject has no decision record.
type Subject struct {
	Key       string
	View      *decision.View
	Validity  validity.Assessment
	OpenItems []validity.Item
}

// Build assembles a brief from what the snapshot read (pure). Subjects come in
// any order; sections and omissions are sorted by subject key.
func Build(t task.Task, subjects []Subject, generatedAt time.Time) Brief {
	b := Brief{Schema: Schema, GeneratedAt: generatedAt, Subjects: []SubjectSection{}, Omissions: []Omission{},
		Task: TaskSummary{ID: t.ID, Title: t.Title, Objective: t.Objective, Kind: t.Kind, State: t.State, Revision: t.Revision}}
	sorted := slices.Clone(subjects)
	slices.SortFunc(sorted, func(a, c Subject) int { return strings.Compare(a.Key, c.Key) })
	for _, s := range sorted {
		if s.View == nil {
			b.Omissions = append(b.Omissions, Omission{SubjectKey: s.Key, Reason: OmissionNoDecisionRecord})
			continue
		}
		sec := section(s)
		if sec.Accepted == nil {
			b.Omissions = append(b.Omissions, Omission{SubjectKey: s.Key, Reason: OmissionNoAcceptedRevision})
		}
		b.Subjects = append(b.Subjects, sec)
	}
	return b
}

func section(s Subject) SubjectSection {
	v := *s.View
	byNo := make(map[int]decision.RevisionView, len(v.Revisions))
	for _, r := range v.Revisions {
		byNo[r.RevisionNo] = r
	}
	sec := SubjectSection{SubjectKey: v.Record.SubjectKey, DecisionID: v.Record.ID, LatestRevision: v.Record.LatestRevisionNo,
		Validity: s.Validity, OpenItems: s.OpenItems, RejectedOptions: []RejectedOption{}}
	if s.OpenItems == nil {
		sec.OpenItems = []validity.Item{}
	}
	if n := v.Record.AcceptedRevisionNo; n != nil {
		if r, ok := byNo[*n]; ok && r.Decision != nil {
			sec.Accepted = &AcceptedView{RevisionNo: r.RevisionNo, Title: r.Title, Context: r.Context, Chosen: r.Chosen,
				ContentHash: r.ContentHash, Proposal: proposal(r.Revision), AcceptedBy: r.Decision.DecidedBy, AcceptedAt: r.Decision.DecidedAt,
				Reason: r.Decision.Reason}
		}
	}

	var decided []decision.DecidedRevision
	for _, r := range v.Revisions {
		if r.Decision == nil {
			continue
		}
		d := decision.DecidedRevision{RevisionNo: r.RevisionNo, Chosen: r.Chosen.Key, Outcome: r.Decision.Outcome}
		for _, a := range r.Alternatives {
			d.Alternatives = append(d.Alternatives, a.Key)
		}
		decided = append(decided, d)
	}
	rejected := decision.RejectedOptions(decided)
	keys := make([]decision.OptionKey, 0, len(rejected))
	for k := range rejected {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		rej := rejectionOf(byNo, k, rejected[k])
		ro := RejectedOption{Rejection: rej, Reconsiderations: []Reconsideration{}}
		for _, r := range v.Revisions {
			if m := r.Reproposal; m != nil && m.OptionKey == k && m.MatchedRevisionNo == rej.RevisionNo {
				ro.Reconsiderations = append(ro.Reconsiderations, Reconsideration{RevisionNo: r.RevisionNo, Status: r.Status,
					Acknowledged: m.Acknowledged, WhatChanged: r.WhatChanged, Proposal: proposal(r.Revision)})
			}
		}
		sec.RejectedOptions = append(sec.RejectedOptions, ro)
	}

	if latest, ok := byNo[v.Record.LatestRevisionNo]; ok && latest.Status == decision.StatusProposed {
		p := &PendingView{RevisionNo: latest.RevisionNo, Title: latest.Title, Context: latest.Context, Chosen: latest.Chosen,
			Alternatives: latest.Alternatives, ContentHash: latest.ContentHash, Proposal: proposal(latest.Revision),
			Reproposal: latest.Reproposal, WhatChanged: latest.WhatChanged}
		if p.Alternatives == nil {
			p.Alternatives = []decision.Alternative{}
		}
		if m := latest.Reproposal; m != nil {
			r := rejectionOf(byNo, m.OptionKey, decision.Rejection{RevisionNo: m.MatchedRevisionNo, Source: m.MatchedSource})
			p.EarlierRejection = &r
		}
		sec.Pending = p
	}
	return sec
}

func proposal(r decision.Revision) Written {
	return Written{By: r.AuthorID, Kind: authorKind(r.ProposedVia), ProposedVia: r.ProposedVia}
}

// authorKind maps the channel of a revision back to its author's kind; an
// import is written by a service principal (§3.2).
func authorKind(via decision.ProposedVia) tenancy.Kind {
	switch via {
	case decision.ProposedViaHuman:
		return tenancy.KindHuman
	case decision.ProposedViaAgent:
		return tenancy.KindAgent
	default:
		return tenancy.KindService
	}
}

func humanDecision(by uuid.UUID) Written { return Written{By: by, Kind: tenancy.KindHuman} }

// rejectionOf reads a rejection at its source: an alternative's reason,
// written by the proposer, or a human reject's reason.
func rejectionOf(byNo map[int]decision.RevisionView, key decision.OptionKey, at decision.Rejection) Rejection {
	r := byNo[at.RevisionNo]
	out := Rejection{OptionKey: key, RevisionNo: at.RevisionNo, Source: at.Source}
	if r.Decision != nil {
		out.DecidedBy, out.DecidedAt = r.Decision.DecidedBy, r.Decision.DecidedAt
	}
	switch at.Source {
	case decision.MatchedSourceAlternative:
		for _, a := range r.Alternatives {
			if a.Key == key {
				out.Summary, out.Reason, out.ReasonBy = a.Summary, a.RejectionReason, proposal(r.Revision)
			}
		}
	case decision.MatchedSourceRejectedRevision:
		out.Summary = r.Chosen.Summary
		if r.Decision != nil {
			out.Reason, out.ReasonBy = r.Decision.Reason, humanDecision(r.Decision.DecidedBy)
		}
	}
	return out
}
