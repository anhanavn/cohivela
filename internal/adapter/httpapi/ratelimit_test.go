package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// manualClock moves only when the test says so.
type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func newManualClock() *manualClock {
	return &manualClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func takeN(l *limiter, key string, n int) int {
	ok := 0
	for range n {
		if l.take(key) {
			ok++
		}
	}
	return ok
}

func TestLimiterAllowsTheBurstThenTheRate(t *testing.T) {
	t.Parallel()
	clk := newManualClock()
	l := newLimiter(clk, perPrincipalRate, perPrincipalBurst, 10)
	if got := takeN(l, "a", 50); got != perPrincipalBurst {
		t.Fatalf("burst allowed %d, want %d", got, perPrincipalBurst)
	}
	if got := takeN(l, "b", 1); got != 1 {
		t.Errorf("another key allowed %d, want its own bucket", got)
	}
	clk.advance(100 * time.Millisecond) // 2 tokens at 20/s
	if got := takeN(l, "a", 5); got != 2 {
		t.Errorf("after 100ms allowed %d, want 2", got)
	}
	clk.advance(time.Hour)
	if got := takeN(l, "a", 50); got != perPrincipalBurst {
		t.Errorf("after an hour allowed %d, want the burst %d, never more", got, perPrincipalBurst)
	}
}

func TestLimiterRefundGivesBackOneTokenUpToTheBurst(t *testing.T) {
	t.Parallel()
	l := newLimiter(newManualClock(), perClientRate, perClientRate, 10)
	takeN(l, "a", perClientRate)
	if l.take("a") {
		t.Fatal("empty bucket allowed a request")
	}
	l.refund("a")
	if !l.take("a") || l.take("a") {
		t.Error("refund did not give back exactly one token")
	}
	l.refund("missing") // no bucket: nothing to refund, no panic
	full := newLimiter(newManualClock(), 1, 2, 10)
	full.take("a")
	full.refund("a")
	full.refund("a")
	if got := takeN(full, "a", 5); got != 2 {
		t.Errorf("refunds raised the bucket to %d tokens, want at most the burst 2", got)
	}
}

func TestLimiterMemoryIsBounded(t *testing.T) {
	t.Parallel()
	clk := newManualClock()
	l := newLimiter(clk, 1, 1, 3)
	for i := range 3 {
		l.take(fmt.Sprint(i))
	}
	if l.take("new") {
		t.Fatal("a fourth key was admitted into a table of three busy buckets")
	}
	clk.advance(2 * time.Second) // every bucket refills: a sweep may drop them
	if !l.take("new") {
		t.Fatal("after the buckets refilled, a new key was refused")
	}
	if len(l.buckets) > 3 {
		t.Errorf("table has %d keys, want at most 3", len(l.buckets))
	}
	// A full table of busy buckets is swept at most once per second.
	for i := range 3 {
		l.take(fmt.Sprint("busy", i))
	}
	clk.advance(500 * time.Millisecond)
	before := l.lastSweep
	l.take("again")
	if l.lastSweep != before {
		t.Error("swept twice within one second")
	}
}

func TestClientAddrTrustsForwardedForOnlyFromTrustedProxies(t *testing.T) {
	t.Parallel()
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	tests := []struct {
		name, peer string
		xff        []string
		want       string
	}{
		{"direct client", "192.0.2.1:5000", nil, "192.0.2.1"},
		{"untrusted peer cannot forge", "192.0.2.1:5000", []string{"198.51.100.9"}, "192.0.2.1"},
		{"trusted proxy", "10.0.0.2:5000", []string{"198.51.100.9"}, "198.51.100.9"},
		{"rightmost untrusted wins", "10.0.0.2:5000", []string{"203.0.113.5, 198.51.100.9, 10.0.0.3"}, "198.51.100.9"},
		{"several headers", "10.0.0.2:5000", []string{"203.0.113.5", "198.51.100.9"}, "198.51.100.9"},
		{"all trusted", "10.0.0.2:5000", []string{"10.0.0.7, 10.0.0.3"}, "10.0.0.7"},
		{"garbage stops at the last trusted hop", "10.0.0.2:5000", []string{"198.51.100.9, nonsense, 10.0.0.3"}, "10.0.0.3"},
		{"entry with a port", "10.0.0.2:5000", []string{"198.51.100.9:443"}, "198.51.100.9"},
		{"bracketed IPv6 entry", "10.0.0.2:5000", []string{"[2001:db8::1]"}, "2001:db8::1"},
		{"bracketed IPv6 entry with a port", "10.0.0.2:5000", []string{"[2001:db8::1]:443"}, "2001:db8::1"},
		{"trusted peer without header", "10.0.0.2:5000", nil, "10.0.0.2"},
		{"mapped peer", "[::ffff:192.0.2.1]:5000", nil, "192.0.2.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.peer
			for _, v := range tt.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := clientAddr(r, trusted); got.String() != tt.want {
				t.Errorf("clientAddr = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestLimitKeyGroupsIPv6By64(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"192.0.2.1":            "192.0.2.1",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2::9":      "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
	} {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			if got := limitKey(netip.MustParseAddr(in)); got != want {
				t.Errorf("limitKey(%s) = %s, want %s", in, got, want)
			}
		})
	}
}

func TestBearerAcceptsExactlyOneWellFormedHeader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		headers []string
		want    string
		ok      bool
	}{
		{"bearer", []string{"Bearer chv_x"}, "chv_x", true},
		{"scheme is case-insensitive", []string{"bearer chv_x"}, "chv_x", true},
		{"missing", nil, "", false},
		{"two headers", []string{"Bearer a", "Bearer b"}, "", false},
		{"basic", []string{"Basic dXNlcg=="}, "", false},
		{"no credential", []string{"Bearer "}, "", false},
		{"no space", []string{"Bearerchv_x"}, "", false},
		{"two spaces", []string{"Bearer  chv_x"}, "", false},
		{"inner space", []string{"Bearer chv x"}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, h := range tt.headers {
				r.Header.Add("Authorization", h)
			}
			if got, ok := bearer(r); got != tt.want || ok != tt.ok {
				t.Errorf("bearer = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}
