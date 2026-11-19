package wire

import (
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Reproposal is a re-proposal flag with the earlier rejection it matched, so
// the human deciding sees the flag and the reason together (§3.3).
type Reproposal struct {
	OptionKey         string `json:"option_key"`
	Acknowledged      bool   `json:"acknowledged"`
	MatchedRevisionNo int    `json:"matched_revision_no"`
	MatchedSource     string `json:"matched_source"`
	EarlierReason     string `json:"earlier_reason"`
}

func reproposal(m *decision.ReproposalMatch, earlierReason string) *Reproposal {
	if m == nil {
		return nil
	}
	return &Reproposal{OptionKey: string(m.OptionKey), Acknowledged: m.Acknowledged, MatchedRevisionNo: m.MatchedRevisionNo,
		MatchedSource: string(m.MatchedSource), EarlierReason: earlierReason}
}

// Proposed is cohivela.decision.proposed.v1.
type Proposed struct {
	Schema         string      `json:"schema"`
	IdempotencyKey string      `json:"idempotency_key,omitempty"`
	DecisionID     uuid.UUID   `json:"decision_id"`
	RevisionNo     int         `json:"revision_no"`
	ContentHash    string      `json:"content_hash"`
	Reproposal     *Reproposal `json:"reproposal"`
}

// NewProposed renders a proposal result. The earlier reason is not part of
// the result; decision show prints it.
func NewProposed(r decision.ProposeResult, key string) Proposed {
	return Proposed{Schema: "cohivela.decision.proposed.v1", IdempotencyKey: key, DecisionID: r.DecisionID, RevisionNo: r.RevisionNo,
		ContentHash: Hex(r.ContentHash), Reproposal: reproposal(r.Reproposal, "")}
}

// Option is a chosen option.
type Option struct {
	Key       string `json:"key"`
	Summary   string `json:"summary"`
	Rationale string `json:"rationale"`
}

// Alternative is a rejected alternative.
type Alternative struct {
	Key             string `json:"key"`
	Summary         string `json:"summary"`
	RejectionReason string `json:"rejection_reason"`
}

// Reference is a labeled link; it is never fetched.
type Reference struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// HumanDecision is the accept or reject of a revision.
type HumanDecision struct {
	ID          uuid.UUID `json:"id"`
	RevisionNo  int       `json:"revision_no"`
	ContentHash string    `json:"content_hash"`
	Outcome     string    `json:"outcome"`
	Reason      string    `json:"reason"`
	DecidedBy   uuid.UUID `json:"decided_by"`
	DecidedAt   time.Time `json:"decided_at"`
}

func humanDecision(d decision.HumanDecision) HumanDecision {
	return HumanDecision{ID: d.ID, RevisionNo: d.RevisionNo, ContentHash: Hex(d.ContentHash), Outcome: string(d.Outcome), Reason: d.Reason,
		DecidedBy: d.DecidedBy, DecidedAt: d.DecidedAt}
}

// Revision is one revision with its status, decision and flag.
type Revision struct {
	RevisionNo   int            `json:"revision_no"`
	Status       string         `json:"status"`
	Title        string         `json:"title"`
	Context      string         `json:"context"`
	Chosen       Option         `json:"chosen"`
	Alternatives []Alternative  `json:"alternatives"`
	References   []Reference    `json:"references"`
	Reconsiders  bool           `json:"reconsiders"`
	WhatChanged  string         `json:"what_changed"`
	ProposedVia  string         `json:"proposed_via"`
	AuthorID     uuid.UUID      `json:"author_id"`
	CreatedAt    time.Time      `json:"created_at"`
	ContentHash  string         `json:"content_hash"`
	Decision     *HumanDecision `json:"decision"`
	Reproposal   *Reproposal    `json:"reproposal"`
}

// Decision is cohivela.decision.v1: a record with its whole history.
type Decision struct {
	Schema             string     `json:"schema"`
	DecisionID         uuid.UUID  `json:"decision_id"`
	SubjectKey         string     `json:"subject_key"`
	OwnerID            uuid.UUID  `json:"owner_id"`
	LatestRevisionNo   int        `json:"latest_revision_no"`
	AcceptedRevisionNo *int       `json:"accepted_revision_no"`
	CreatedAt          time.Time  `json:"created_at"`
	Revisions          []Revision `json:"revisions"`
}

// NewDecision renders a record view.
func NewDecision(v decision.View) Decision {
	d := Decision{Schema: "cohivela.decision.v1", DecisionID: v.Record.ID, SubjectKey: v.Record.SubjectKey, OwnerID: v.Record.OwnerID,
		LatestRevisionNo: v.Record.LatestRevisionNo, AcceptedRevisionNo: v.Record.AcceptedRevisionNo, CreatedAt: v.Record.CreatedAt,
		Revisions: []Revision{}}
	for _, r := range v.Revisions {
		w := Revision{RevisionNo: r.RevisionNo, Status: string(r.Status), Title: r.Title, Context: r.Context,
			Chosen:       Option{Key: string(r.Chosen.Key), Summary: r.Chosen.Summary, Rationale: r.Chosen.Rationale},
			Alternatives: []Alternative{}, References: []Reference{}, Reconsiders: r.Reconsiders, WhatChanged: r.WhatChanged,
			ProposedVia: string(r.ProposedVia), AuthorID: r.AuthorID, CreatedAt: r.CreatedAt, ContentHash: Hex(r.ContentHash),
			Reproposal: reproposal(r.Reproposal, EarlierReason(v, r.Reproposal))}
		for _, a := range r.Alternatives {
			w.Alternatives = append(w.Alternatives, Alternative{Key: string(a.Key), Summary: a.Summary, RejectionReason: a.RejectionReason})
		}
		for _, ref := range r.References {
			w.References = append(w.References, Reference{Label: ref.Label, URL: ref.URL})
		}
		if r.Decision != nil {
			hd := humanDecision(*r.Decision)
			w.Decision = &hd
		}
		d.Revisions = append(d.Revisions, w)
	}
	return d
}

// OnlyRevision returns doc with revision n as the only one of its history, for
// `decision show --revision` and for ?revision_no=n over HTTP, so that the two
// choose the same way (09 §9.4). doc comes from NewDecision on the whole view, so
// that the earlier reasons of a flag still resolve. The history of doc itself is
// not changed. A record without revision n is errs.NotFound with rule
// no_such_revision, reported under op.
func OnlyRevision(op string, doc Decision, n int) (Decision, error) {
	for _, r := range doc.Revisions {
		if r.RevisionNo == n {
			doc.Revisions = []Revision{r}
			return doc, nil
		}
	}
	return Decision{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_revision"}, nil)
}

// EarlierReason reads, at its source, the reason of the rejection a flag
// matched: an alternative's rejection reason, or a human reject's reason.
func EarlierReason(v decision.View, m *decision.ReproposalMatch) string {
	if m == nil {
		return ""
	}
	for _, r := range v.Revisions {
		if r.RevisionNo != m.MatchedRevisionNo {
			continue
		}
		if m.MatchedSource == decision.MatchedSourceRejectedRevision && r.Decision != nil {
			return r.Decision.Reason
		}
		for _, a := range r.Alternatives {
			if a.Key == m.OptionKey {
				return a.RejectionReason
			}
		}
	}
	return ""
}

// Decided is cohivela.decision.decided.v1.
type Decided struct {
	Schema         string        `json:"schema"`
	IdempotencyKey string        `json:"idempotency_key,omitempty"`
	DecisionID     uuid.UUID     `json:"decision_id"`
	Decision       HumanDecision `json:"decision"`
}

// NewDecided renders a human decision.
func NewDecided(r decision.DecideResult, key string) Decided {
	return Decided{Schema: "cohivela.decision.decided.v1", IdempotencyKey: key, DecisionID: r.DecisionID, Decision: humanDecision(r.Decision)}
}
