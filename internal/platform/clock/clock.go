// Package clock provides the time source injected into every service
// (architecture/07-cross-cutting.md §7.6).
package clock

import "time"

// Clock returns the current instant in UTC, truncated to microseconds, the
// precision of PostgreSQL timestamptz, so a value read back equals the value
// written.
type Clock interface {
	Now() time.Time
}

// System is the production clock.
type System struct{}

// Now returns the wall-clock time in UTC, truncated to microseconds.
func (System) Now() time.Time {
	return Normalize(time.Now())
}

// Normalize converts t to UTC and truncates it to microseconds.
func Normalize(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}
