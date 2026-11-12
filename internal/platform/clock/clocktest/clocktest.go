// Package clocktest provides deterministic clocks for tests.
package clocktest

import (
	"sync"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/clock"
)

// Stepping is a clock that starts at a fixed instant and advances by Step on
// every call, so consecutive writes get distinct, predictable times. It is
// safe for concurrent use.
type Stepping struct {
	mu   sync.Mutex
	next time.Time
	step time.Duration
}

// NewStepping returns a clock whose first Now is start (normalized) and that
// advances by step after each call.
func NewStepping(start time.Time, step time.Duration) *Stepping {
	return &Stepping{next: clock.Normalize(start), step: step}
}

// Now returns the current instant and advances the clock.
func (s *Stepping) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.next
	s.next = clock.Normalize(s.next.Add(s.step))
	return now
}
