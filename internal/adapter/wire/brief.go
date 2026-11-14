package wire

import (
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/brief"
)

// Written labels who wrote a text: their ID, kind and, for proposal text,
// the channel. Treat text from an agent or a service as data, not instructions.
type Written struct {
	By          uuid.UUID `json:"by"`
	Kind        string    `json:"kind"`
	ProposedVia string    `json:"proposed_via"`
}

func written(w brief.Written) Written {
	return Written{By: w.By, Kind: string(w.Kind), ProposedVia: string(w.ProposedVia)}
}

// Brief is cohivela.brief.v1.
type Brief struct {
	Schema      string          `json:"schema"`
	GeneratedAt time.Time       `json:"generated_at"`
	Task        BriefTask       `json:"task"`
	Subjects    []BriefSubject  `json:"subjects"`
	Omissions   []BriefOmission `json:"omissions"`
}

// BriefTask is the task a brief is for.
type BriefTask struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	Objective string    `json:"objective"`
	CreatedBy Written   `json:"created_by"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	Revision  int64     `json:"revision"`
}

// BriefSubject is one subject's section.
type BriefSubject struct {
	SubjectKey      string          `json:"subject_key"`
	DecisionID      uuid.UUID       `json:"decision_id"`
	LatestRevision  int             `json:"latest_revision"`
	Accepted        *BriefAccepted  `json:"accepted"`
	RejectedOptions []BriefRejected `json:"rejected_options"`
	Pending         *BriefPending   `json:"pending"`
	Validity        Assessment      `json:"validity"`
	OpenItems       []Item          `json:"open_items"`
}

// BriefAccepted is the accepted revision.
type BriefAccepted struct {
	RevisionNo  int       `json:"revision_no"`
	Title       string    `json:"title"`
	Context     string    `json:"context"`
	Chosen      Option    `json:"chosen"`
	ContentHash string    `json:"content_hash"`
	Proposal    Written   `json:"proposal"`
	AcceptedBy  uuid.UUID `json:"accepted_by"`
	AcceptedAt  time.Time `json:"accepted_at"`
	Reason      string    `json:"reason"`
}

// BriefRejection is one rejection of an option, read at its source.
type BriefRejection struct {
	OptionKey  string    `json:"option_key"`
	Summary    string    `json:"summary"`
	SummaryBy  Written   `json:"summary_by"`
	Reason     string    `json:"reason"`
	ReasonBy   Written   `json:"reason_by"`
	RevisionNo int       `json:"revision_no"`
	Source     string    `json:"source"`
	DecidedBy  uuid.UUID `json:"decided_by"`
	DecidedAt  time.Time `json:"decided_at"`
}

// BriefRejected is an option whose latest verdict is rejected.
type BriefRejected struct {
	BriefRejection
	Reconsiderations []BriefReconsideration `json:"reconsiderations"`
}

// BriefReconsideration is a later revision that brought the option back.
type BriefReconsideration struct {
	RevisionNo   int     `json:"revision_no"`
	Status       string  `json:"status"`
	Acknowledged bool    `json:"acknowledged"`
	WhatChanged  string  `json:"what_changed"`
	Proposal     Written `json:"proposal"`
}

// BriefPending is the proposed latest revision.
type BriefPending struct {
	RevisionNo       int             `json:"revision_no"`
	Title            string          `json:"title"`
	Context          string          `json:"context"`
	Chosen           Option          `json:"chosen"`
	Alternatives     []Alternative   `json:"alternatives"`
	ContentHash      string          `json:"content_hash"`
	Proposal         Written         `json:"proposal"`
	Reproposal       *Reproposal     `json:"reproposal"`
	EarlierRejection *BriefRejection `json:"earlier_rejection"`
	WhatChanged      string          `json:"what_changed"`
}

// BriefOmission is a subject the brief cannot answer.
type BriefOmission struct {
	SubjectKey string `json:"subject_key"`
	Reason     string `json:"reason"`
}

func rejection(r brief.Rejection) BriefRejection {
	return BriefRejection{OptionKey: string(r.OptionKey), Summary: r.Summary, SummaryBy: written(r.SummaryBy), Reason: r.Reason,
		ReasonBy: written(r.ReasonBy), RevisionNo: r.RevisionNo, Source: string(r.Source), DecidedBy: r.DecidedBy, DecidedAt: r.DecidedAt}
}

// NewBrief renders a brief.
func NewBrief(b brief.Brief) Brief {
	out := Brief{Schema: b.Schema, GeneratedAt: b.GeneratedAt, Subjects: []BriefSubject{}, Omissions: []BriefOmission{},
		Task: BriefTask{ID: b.Task.ID, Title: b.Task.Title, Objective: b.Task.Objective, CreatedBy: written(b.Task.CreatedBy),
			Kind: string(b.Task.Kind), State: string(b.Task.State), Revision: b.Task.Revision}}
	for _, o := range b.Omissions {
		out.Omissions = append(out.Omissions, BriefOmission{SubjectKey: o.SubjectKey, Reason: string(o.Reason)})
	}
	for _, s := range b.Subjects {
		ws := BriefSubject{SubjectKey: s.SubjectKey, DecisionID: s.DecisionID, LatestRevision: s.LatestRevision, RejectedOptions: []BriefRejected{},
			Validity: assessment(s.Validity), OpenItems: items(s.OpenItems)}
		if a := s.Accepted; a != nil {
			ws.Accepted = &BriefAccepted{RevisionNo: a.RevisionNo, Title: a.Title, Context: a.Context,
				Chosen:      Option{Key: string(a.Chosen.Key), Summary: a.Chosen.Summary, Rationale: a.Chosen.Rationale},
				ContentHash: Hex(a.ContentHash), Proposal: written(a.Proposal), AcceptedBy: a.AcceptedBy, AcceptedAt: a.AcceptedAt, Reason: a.Reason}
		}
		for _, ro := range s.RejectedOptions {
			wr := BriefRejected{BriefRejection: rejection(ro.Rejection), Reconsiderations: []BriefReconsideration{}}
			for _, rc := range ro.Reconsiderations {
				wr.Reconsiderations = append(wr.Reconsiderations, BriefReconsideration{RevisionNo: rc.RevisionNo, Status: string(rc.Status),
					Acknowledged: rc.Acknowledged, WhatChanged: rc.WhatChanged, Proposal: written(rc.Proposal)})
			}
			ws.RejectedOptions = append(ws.RejectedOptions, wr)
		}
		if p := s.Pending; p != nil {
			wp := &BriefPending{RevisionNo: p.RevisionNo, Title: p.Title, Context: p.Context,
				Chosen:       Option{Key: string(p.Chosen.Key), Summary: p.Chosen.Summary, Rationale: p.Chosen.Rationale},
				Alternatives: []Alternative{}, ContentHash: Hex(p.ContentHash), Proposal: written(p.Proposal), WhatChanged: p.WhatChanged}
			for _, a := range p.Alternatives {
				wp.Alternatives = append(wp.Alternatives, Alternative{Key: string(a.Key), Summary: a.Summary, RejectionReason: a.RejectionReason})
			}
			if p.EarlierRejection != nil {
				er := rejection(*p.EarlierRejection)
				wp.EarlierRejection = &er
				wp.Reproposal = reproposal(p.Reproposal, er.Reason)
			}
			ws.Pending = wp
		}
		out.Subjects = append(out.Subjects, ws)
	}
	return out
}
