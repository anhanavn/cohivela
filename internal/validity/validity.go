// Package validity owns declared dependencies, recorded dependency versions
// and human validations of accepted revisions (architecture/03-domain-model.md
// §3.4). Versions are recorded by a command, never detected.
package validity

import (
	"time"

	"github.com/google/uuid"
)

// Kind is the kind of a dependency; M1 supports contracts only.
type Kind string

// KindContract is the only dependency kind of M1.
const KindContract Kind = "contract"

// Source tells how a dependency version was recorded.
type Source string

// The sources of a dependency version.
const (
	SourceManual  Source = "manual"
	SourceFixture Source = "fixture"
)

// Result is what a human validation concluded.
type Result string

// The results of a validation.
const (
	ResultSupported   Result = "supported"
	ResultUncertain   Result = "uncertain"
	ResultUnsupported Result = "unsupported"
)

// Declaration links a decision record to a dependency key.
type Declaration struct {
	DecisionID    uuid.UUID
	DependencyKey string
	DeclaredBy    uuid.UUID
	DeclaredAt    time.Time
}

// Version is one recorded version of a dependency. Seq numbers are gap-free
// per key; the same hash may repeat under a new seq.
type Version struct {
	DependencyKey string
	Seq           int
	Label         string
	ContentHash   [32]byte // plain SHA-256 of the external artifact
	ObservedAt    time.Time
	Source        Source
	RecordedBy    uuid.UUID
	RecordedAt    time.Time
}

// Check is the exact version of one declared dependency a validation checked.
type Check struct {
	DependencyKey string
	Seq           int
	ContentHash   [32]byte
}

// Validation is an immutable human observation about an accepted revision.
type Validation struct {
	ID          uuid.UUID
	DecisionID  uuid.UUID
	RevisionNo  int
	ContentHash [32]byte // the revision's content hash
	Result      Result
	Rationale   string
	ValidatedBy uuid.UUID
	ValidatedAt time.Time
	Checks      []Check // in dependency-key order
}

// State is the derived validity of a record's accepted revision; it is never
// stored (architecture/03-domain-model.md §3.4).
type State string

// The validity states, in the order of the derivation table.
const (
	StateNotApplicable     State = "not_applicable"
	StateNotTracked        State = "not_tracked"
	StateUnknown           State = "unknown"
	StateInvalidated       State = "invalidated"
	StateUncertain         State = "uncertain"
	StateCurrent           State = "current"
	StateNeedsRevalidation State = "needs_revalidation"
)

// LatestVersion is a declared dependency with its latest recorded version.
// Seq is 0 and ContentHash zero when no version is recorded.
type LatestVersion struct {
	DependencyKey string
	Seq           int
	ContentHash   [32]byte
}

// Fingerprint identifies one change that makes a record need revalidation:
// what the latest validation checked against what is recorded now. A nil
// sequence means "not checked" or "no version".
type Fingerprint struct {
	DependencyKey string
	ValidatedSeq  *int
	LatestSeq     *int
	Hash          [32]byte
}

// Assessment is the derived validity of a record with what it was derived
// from. Fingerprints is set only for needs_revalidation.
type Assessment struct {
	State          State
	LastValidation *Validation // the latest validation of the accepted revision, if any
	Latest         []LatestVersion
	Fingerprints   []Fingerprint
}

// ItemState is the stored state of a revalidation item.
type ItemState string

// The states of a revalidation item.
const (
	ItemStateOpen     ItemState = "open"
	ItemStateResolved ItemState = "resolved"
	ItemStateObsolete ItemState = "obsolete"
)

// CloseRule names the ordered rule that closed an item.
type CloseRule string

// The closing rules of §3.4, in the order they are applied.
const (
	CloseRuleNewAcceptedRevision CloseRule = "new_accepted_revision" // 1 → obsolete
	CloseRuleValidated           CloseRule = "validated"             // 2 → resolved
	CloseRuleFingerprintGone     CloseRule = "fingerprint_gone"      // 3 → obsolete
)

// Item routes one change to the record's owner.
type Item struct {
	ID                 uuid.UUID
	DecisionID         uuid.UUID
	DependencyKey      string
	AcceptedRevisionNo int
	Fingerprint        [32]byte
	ValidatedSeq       *int
	LatestSeq          *int
	OwnerID            uuid.UUID
	State              ItemState
	OpenedAt           time.Time
	ClosedAt           *time.Time
	CloseRule          CloseRule // "" while open
}
