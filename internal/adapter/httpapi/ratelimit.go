package httpapi

import (
	"sync"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/clock"
)

// limiter is a token bucket per key with bounded memory (§9.7). A bucket that
// has refilled completely is the same as no bucket, so a sweep may drop it.
// When the table is full and a sweep frees nothing, a new key is refused:
// memory stays bounded and the server fails closed.
type limiter struct {
	clock   clock.Clock
	rate    float64 // tokens per second
	burst   float64
	maxKeys int

	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// sweepEvery bounds how often a full table is swept, so a flood of new keys
// costs one O(n) pass per interval, not one per request.
const sweepEvery = time.Second

func newLimiter(clk clock.Clock, rate, burst float64, maxKeys int) *limiter {
	return &limiter{clock: clk, rate: rate, burst: burst, maxKeys: maxKeys, buckets: make(map[string]*bucket)}
}

// take spends one token of key and reports whether there was one.
func (l *limiter) take(key string) bool {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys && !l.sweep(now) {
			return false
		}
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	l.refill(b, now)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// refund gives back a token spent by take, for a request that turned out not
// to count (an authenticated one, for the pre-authentication limiter).
func (l *limiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.buckets[key]; ok {
		b.tokens = min(l.burst, b.tokens+1)
	}
}

func (l *limiter) refill(b *bucket, now time.Time) {
	if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
	}
	b.at = now
}

// sweep drops every full bucket and reports whether there is room for a new
// key. It runs at most once per sweepEvery. l.mu is held.
func (l *limiter) sweep(now time.Time) bool {
	if now.Sub(l.lastSweep) >= sweepEvery {
		l.lastSweep = now
		for k, b := range l.buckets {
			if l.refill(b, now); b.tokens >= l.burst {
				delete(l.buckets, k)
			}
		}
	}
	return len(l.buckets) < l.maxKeys
}
