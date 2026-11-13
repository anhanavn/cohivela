// Package decision owns decision records: one question per subject key, its
// immutable revisions with chosen and rejected options, and the human
// decisions on them (architecture/03-domain-model.md §3.2, §3.3).
package decision

import (
	"time"

	"github.com/google/uuid"
)

// OptionKey identifies an option across revisions; it is always normalized
// (NormalizeOptionKey).
type OptionKey string

// ProposedVia records how a revision entered the system.
type ProposedVia string

// The ways a revision is proposed.
const (
	ProposedViaAgent  ProposedVia = "agent"
	ProposedViaHuman  ProposedVia = "human"
	ProposedViaImport ProposedVia = "import"
)

// Outcome is a human decision on one revision.
type Outcome string

// The outcomes of a human decision.
const (
	OutcomeAccept Outcome = "accept"
	OutcomeReject Outcome = "reject"
)

// Status is the derived status of a revision; it is never stored.
type Status string

// The revision statuses of architecture/03-domain-model.md §3.2.
const (
	StatusProposed   Status = "proposed"
	StatusAccepted   Status = "accepted"
	StatusSuperseded Status = "superseded"
	StatusRejected   Status = "rejected"
	StatusBypassed   Status = "bypassed"
)

// MatchedSource tells where a re-proposed option was rejected.
type MatchedSource string

// The sources of a rejection.
const (
	MatchedSourceAlternative      MatchedSource = "alternative"       // an alternative of an accepted revision
	MatchedSourceRejectedRevision MatchedSource = "rejected_revision" // the chosen option of a rejected revision
)

// Record is one decision record.
type Record struct {
	WorkspaceID        uuid.UUID
	ID                 uuid.UUID
	SubjectKey         string
	OwnerID            uuid.UUID
	LatestRevisionNo   int
	AcceptedRevisionNo *int
	CreatedBy          uuid.UUID
	CreatedAt          time.Time
}

// Option is the chosen option of a revision.
type Option struct {
	Key       OptionKey
	Summary   string
	Rationale string
}

// Alternative is an option a revision rejected, with the reason.
type Alternative struct {
	Key             OptionKey
	Summary         string
	RejectionReason string
}

// Reference is a labeled link supplied by the author. It is stored as text and
// never fetched.
type Reference struct {
	Label string
	URL   string
}

// Revision is one immutable proposed answer.
type Revision struct {
	RevisionNo   int
	Title        string
	Context      string
	Chosen       Option
	Alternatives []Alternative
	References   []Reference
	Reconsiders  bool
	WhatChanged  string // "" unless Reconsiders
	ProposedVia  ProposedVia
	AuthorID     uuid.UUID
	CreatedAt    time.Time
	ContentHash  [32]byte
}

// HumanDecision is the accept or reject of one exact revision.
type HumanDecision struct {
	ID          uuid.UUID
	RevisionNo  int
	ContentHash [32]byte
	Outcome     Outcome
	Reason      string // "" when an accept gives none
	DecidedBy   uuid.UUID
	DecidedAt   time.Time
}

// ReproposalMatch records, at proposal time, that the chosen option had been
// rejected before. It refers to the rejection; it never copies its reason.
type ReproposalMatch struct {
	OptionKey         OptionKey
	Acknowledged      bool // the proposer declared a reconsideration
	MatchedRevisionNo int
	MatchedSource     MatchedSource
}
