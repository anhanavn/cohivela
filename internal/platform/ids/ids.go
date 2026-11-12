// Package ids generates identifiers (ADR-0008). Services get a Generator
// injected, so unit tests of pure code can use deterministic IDs while
// production and database tests use UUIDv7.
package ids

import "github.com/google/uuid"

// Generator returns new identifiers.
type Generator interface {
	New() uuid.UUID
}

// UUIDv7 is the production generator: time-ordered UUIDs (RFC 9562), so new
// rows land at the end of primary key indexes.
type UUIDv7 struct{}

// New returns a fresh UUIDv7. uuid.NewV7 fails only when the system random
// source fails, which leaves nothing safe to do but stop.
func (UUIDv7) New() uuid.UUID {
	return uuid.Must(uuid.NewV7())
}
