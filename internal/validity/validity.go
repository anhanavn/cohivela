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
