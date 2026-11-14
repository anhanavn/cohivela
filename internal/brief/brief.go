// Package brief composes what an agent reads before working on a task: for
// each subject the task depends on, the accepted decision, the rejected
// options with their reasons, validity, a pending proposal and open
// revalidation items, plus explicit omissions (architecture/03-domain-model.md
// §3.6). It owns no tables; a brief is a view built from one snapshot.
package brief

import (
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// Schema versions the brief's shape for its readers.
const Schema = "cohivela.brief.v1"

// Brief is the read model of one task.
type Brief struct {
	Schema      string
	GeneratedAt time.Time
	Task        TaskSummary
	Subjects    []SubjectSection // subjects with a decision record, in subject-key order
	Omissions   []Omission       // subjects the brief cannot answer, in subject-key order
}

// TaskSummary is the task the brief is for. Its title and objective were
// written by CreatedBy, which agents and services may be (§3.7).
type TaskSummary struct {
	ID        uuid.UUID
	Title     string
	Objective string
	CreatedBy Written // ProposedVia is empty: tasks are not proposals
	Kind      task.Kind
	State     task.State
	Revision  int64
}

// Written labels who wrote a free-text field, so a reading agent can treat
// proposal text as data rather than instructions (§3.6). Kind is the
// author's principal kind. ProposedVia is the revision's channel for text
// from a proposal; it is empty for the reason of a human decision, whose
// author is always a human.
type Written struct {
	By          uuid.UUID
	Kind        tenancy.Kind
	ProposedVia decision.ProposedVia // "" for a human decision's reason
}

// SubjectSection is everything the brief says about one decision record.
type SubjectSection struct {
	SubjectKey string
	DecisionID uuid.UUID
	// LatestRevision is what a proposer passes as expected_latest_revision.
	LatestRevision  int
	Accepted        *AcceptedView // nil: no accepted revision (also listed as an omission)
	RejectedOptions []RejectedOption
	Pending         *PendingView // the latest revision while it is proposed
	Validity        validity.Assessment
	OpenItems       []validity.Item
}

// AcceptedView is the accepted revision and the human decision that accepted it.
type AcceptedView struct {
	RevisionNo  int
	Title       string
	Context     string
	Chosen      decision.Option
	ContentHash [32]byte
	Proposal    Written
	AcceptedBy  uuid.UUID
	AcceptedAt  time.Time
	Reason      string // "" when the accept gave none; written by AcceptedBy, a human principal (structural)
}

// Rejection is one rejection of an option: where it happened and why. The
// summary was always written by the revision's proposer; the reason by the
// proposer for an alternative, by the deciding human for a reject.
type Rejection struct {
	OptionKey  decision.OptionKey
	Summary    string
	SummaryBy  Written
	Reason     string
	ReasonBy   Written
	RevisionNo int
	Source     decision.MatchedSource
	// DecidedBy and DecidedAt name the human decision that made it a verdict:
	// the accept of the revision whose alternative it was, or the reject.
	DecidedBy uuid.UUID
	DecidedAt time.Time
}

// RejectedOption is an option whose most recent verdict is rejected (§3.3),
// with the later revisions that brought it back.
type RejectedOption struct {
	Rejection
	Reconsiderations []Reconsideration
}

// Reconsideration is a later revision whose chosen option matched this
// rejection, acknowledged or not.
type Reconsideration struct {
	RevisionNo   int
	Status       decision.Status
	Acknowledged bool
	WhatChanged  string
	Proposal     Written
}

// PendingView is a proposed latest revision. When its chosen option was
// rejected before, Reproposal is set and EarlierRejection shows that
// rejection beside it.
type PendingView struct {
	RevisionNo       int
	Title            string
	Context          string
	Chosen           decision.Option
	Alternatives     []decision.Alternative
	ContentHash      [32]byte
	Proposal         Written
	Reproposal       *decision.ReproposalMatch
	EarlierRejection *Rejection
	WhatChanged      string // set when the revision declares a reconsideration
}

// OmissionReason says why a subject has no answer in the brief.
type OmissionReason string

// The omission reasons.
const (
	OmissionNoDecisionRecord   OmissionReason = "no_decision_record"
	OmissionNoAcceptedRevision OmissionReason = "no_accepted_revision"
)

// Omission is a subject the brief states it cannot answer.
type Omission struct {
	SubjectKey string
	Reason     OmissionReason
}
