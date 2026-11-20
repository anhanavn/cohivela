package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The generic bodies of a 500 and of a 503 without a rule, written out so that
// a change of either document is a change of this file too.
const (
	internalBody    = `{"schema":"cohivela.error.v1","error":{"code":"internal","message":"unexpected error","details":{}}}` + "\n"
	unavailableBody = `{"schema":"cohivela.error.v1","error":{"code":"unavailable","message":"service unavailable","details":{}}}` + "\n"
)

// issuerUnavailableBody is the body of every 503 for an ID token that arrives
// while discovery has not succeeded (§9.4).
const issuerUnavailableBody = `{"schema":"cohivela.error.v1","error":{"code":"unavailable","message":"service unavailable","details":{"rule":"issuer_unavailable"}}}` + "\n"

// fakeVerifier is an idTokenVerifier whose answers the test chooses and whose
// calls it counts.
type fakeVerifier struct {
	available func(ctx context.Context) error                                // nil: discovery has succeeded
	verify    func(ctx context.Context, raw string) (VerifiedIDToken, error) // nil: refuses with id_token_rejected

	availableCalls atomic.Int32
	verifyCalls    atomic.Int32
}

func (f *fakeVerifier) Available(ctx context.Context) error {
	f.availableCalls.Add(1)
	if f.available != nil {
		return f.available(ctx)
	}
	return nil
}

func (f *fakeVerifier) Verify(ctx context.Context, raw string) (VerifiedIDToken, error) {
	f.verifyCalls.Add(1)
	if f.verify != nil {
		return f.verify(ctx, raw)
	}
	return VerifiedIDToken{}, refuse(reasonIDTokenRejected, nil)
}

func (f *fakeVerifier) Discover(context.Context) error { return nil }

// caller sends requests to a handler, each from an address of its own, so the
// per-address limit never decides what a test is about.
type caller struct {
	h http.Handler
	n int
}

func (c *caller) get(target, credential string) *httptest.ResponseRecorder {
	c.n++
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.RemoteAddr = fmt.Sprintf("192.0.%d.%d:4000", c.n/250, c.n%250+1)
	if credential != "" {
		r.Header.Set("Authorization", "Bearer "+credential)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w
}

// me is a request for the workspace's /me with credential.
func (c *caller) me(slug, credential string) *httptest.ResponseRecorder {
	return c.get("/v1/workspaces/"+slug+"/me", credential)
}

// fakeVerifierAPI is an api without services whose ID tokens go to v.
func fakeVerifierAPI(v idTokenVerifier) (*caller, *syncBuffer) {
	a, logs, _ := newTestAPI(nil)
	a.verifier = v
	return &caller{h: a.handler()}, logs
}

// dotted returns a string of n bytes with exactly two dots: the shape of an
// ID token, whatever it holds.
func dotted(n int) string { return "a." + strings.Repeat("b", n-4) + ".c" }

func TestCredentialShapeTellsAgentTokensFromIDTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want credentialKind
	}{
		{"agent token", "chv_abc", credentialAgentToken},
		{"the prefix wins over three segments", "chv_a.b.c", credentialAgentToken},
		{"an agent token has no length bound here: tenancy parses it", "chv_" + strings.Repeat("a", 20000), credentialAgentToken},
		{"three segments", "a.b.c", credentialIDToken},
		{"three empty segments", "..", credentialIDToken},
		{"the prefix needs its underscore", "chv.a.b", credentialIDToken},
		{"exactly 16 KiB", dotted(maxIDTokenBytes), credentialIDToken},
		{"one byte over 16 KiB", dotted(maxIDTokenBytes + 1), credentialUnknown},
		{"two segments", "a.b", credentialUnknown},
		{"four segments", "a.b.c.d", credentialUnknown},
		{"no dot", "garbage", credentialUnknown},
		{"the prefix is case-sensitive", "CHV_abc", credentialUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := kindOfCredential(tt.raw); got != tt.want {
				t.Errorf("kindOfCredential = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestMalformedCredentialShapesAreTheOne401WithoutAnyWork(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"garbage", "a.b", "a.b.c.d", "...", dotted(maxIDTokenBytes + 1), "CHV_abc"} {
		t.Run(fmt.Sprintf("%.12s (%d bytes)", raw, len(raw)), func(t *testing.T) {
			t.Parallel()
			v := &fakeVerifier{}
			c, logs := fakeVerifierAPI(v)
			w := c.me("acme", raw)
			if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
				t.Errorf("response = %d %s, want the one 401", w.Code, w.Body)
			}
			if line := logs.lines(t)[0]; line["failure_reason"] != "malformed_credential" || line["status"] != float64(401) {
				t.Errorf("log line = %v, want failure_reason malformed_credential", line)
			}
			if v.availableCalls.Load() != 0 || v.verifyCalls.Load() != 0 {
				t.Errorf("the verifier was called (%d, %d times) for a credential of no known shape", v.availableCalls.Load(), v.verifyCalls.Load())
			}
		})
	}
}

func TestAnIDTokenOfExactly16KiBReachesTheVerifier(t *testing.T) {
	t.Parallel()
	v := &fakeVerifier{verify: func(context.Context, string) (VerifiedIDToken, error) {
		return VerifiedIDToken{}, refuse(reasonMalformedIDToken, nil)
	}}
	c, logs := fakeVerifierAPI(v)
	if w := c.me("acme", dotted(maxIDTokenBytes)); w.Code != 401 {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if line := logs.lines(t)[0]; line["failure_reason"] != "malformed_id_token" {
		t.Errorf("log line = %v, want the verifier's reason, not the shape's", line)
	}
	if v.verifyCalls.Load() != 1 {
		t.Errorf("verifier calls = %d, want 1", v.verifyCalls.Load())
	}
}

func TestAnIDTokenGets503BeforeTheSlugIsResolvedWhileDiscoveryHasNotSucceeded(t *testing.T) {
	t.Parallel()
	cause := errors.New("dial tcp 127.0.0.1:1: " + oidcCanary)
	v := &fakeVerifier{available: func(context.Context) error {
		return discoveryFailure(errIssuerUnreachable, "request_failed", cause)
	}}
	c, logs := fakeVerifierAPI(v) // no services: resolving a slug would panic
	slugs := []string{"acme", "no-such-" + oidcCanary, "Bad%20Slug", "x"}
	for _, slug := range slugs {
		w := c.me(slug, "a.b.c")
		if w.Code != 503 || w.Body.String() != issuerUnavailableBody {
			t.Errorf("slug %q: response = %d %s, want the one 503", slug, w.Code, w.Body)
		}
		if w.Header().Get("WWW-Authenticate") != "" {
			t.Errorf("slug %q: the 503 carries WWW-Authenticate", slug)
		}
	}
	for i, line := range logs.lines(t) {
		if line["failure_reason"] != "issuer_unavailable" || line["status"] != float64(503) || line["error"] != "unavailable" || line["level"] != "WARN" {
			t.Errorf("log line %d = %v, want a 503 with failure_reason issuer_unavailable", i, line)
		}
	}
	if v.availableCalls.Load() != int32(len(slugs)) || v.verifyCalls.Load() != 0 {
		t.Errorf("verifier calls: available %d, verify %d, want %d and 0", v.availableCalls.Load(), v.verifyCalls.Load(), len(slugs))
	}
	if strings.Contains(logs.String(), oidcCanary) {
		t.Errorf("log holds text of the failure:\n%s", logs)
	}
}

func TestALazyRetryThatFindsAnUnusableDocumentIsLoggedAndNotFatal(t *testing.T) {
	t.Parallel()
	v := &fakeVerifier{available: func(context.Context) error {
		return discoveryFailure(errIssuerUnusable, "issuer_mismatch", errors.New(oidcCanary))
	}}
	c, logs := fakeVerifierAPI(v)
	if w := c.me("acme", "a.b.c"); w.Code != 503 || w.Body.String() != issuerUnavailableBody {
		t.Errorf("response = %d %s, want the 503 issuer_unavailable", w.Code, w.Body)
	}
	lines := logs.lines(t)
	if len(lines) != 2 {
		t.Fatalf("log has %d lines, want the error line and the request line:\n%s", len(lines), logs)
	}
	unusable := lines[0]
	keys := slices.Sorted(maps.Keys(unusable))
	if unusable["level"] != "ERROR" || unusable["msg"] != "issuer discovery document unusable" || unusable["rule"] != "issuer_mismatch" ||
		!slices.Equal(keys, []string{"level", "msg", "rule", "time"}) {
		t.Errorf("error line = %v, want only the rule word", unusable)
	}
	if lines[1]["failure_reason"] != "issuer_unavailable" {
		t.Errorf("request line = %v", lines[1])
	}
	if strings.Contains(logs.String(), oidcCanary) {
		t.Errorf("log holds text of the failure:\n%s", logs)
	}
}

func TestEveryRefusalOfTheVerifierIsTheOne401WithItsReasonLogged(t *testing.T) {
	t.Parallel()
	for _, reason := range oidcReasons() {
		if reason == reasonIssuerUnavailable {
			continue
		}
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			v := &fakeVerifier{verify: func(context.Context, string) (VerifiedIDToken, error) {
				return VerifiedIDToken{}, refuse(reason, errors.New(oidcCanary))
			}}
			c, logs := fakeVerifierAPI(v) // no services: a refused token never reaches the database
			w := c.me("acme", "a.b.c")
			if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
				t.Errorf("response = %d %s, want the one 401", w.Code, w.Body)
			}
			if line := logs.lines(t)[0]; line["failure_reason"] != reason || line["actor_id"] != nil {
				t.Errorf("log line = %v, want failure_reason %s and no actor", line, reason)
			}
			if strings.Contains(logs.String(), oidcCanary) || strings.Contains(w.Body.String(), oidcCanary) {
				t.Errorf("the cause of the refusal reached the log or the response:\n%s", logs)
			}
		})
	}
}

func TestVerifierErrorsThatAreNotARefusalOfTheTokenAreNotA401(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		status     int
		wantReason string
		wantLevel  string
	}{
		{"the request deadline", fmt.Errorf("verify id token: %w", context.DeadlineExceeded), 503, "", "WARN"},
		{"the client went away", fmt.Errorf("verify id token: %w", context.Canceled), 503, "", "WARN"},
		{"discovery lost in between", refuse(reasonIssuerUnavailable, errors.New(oidcCanary)), 503, "issuer_unavailable", "WARN"},
		{"an unexpected error", errors.New(oidcCanary), 500, "", "ERROR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, logs := fakeVerifierAPI(&fakeVerifier{verify: func(context.Context, string) (VerifiedIDToken, error) {
				return VerifiedIDToken{}, tt.err
			}})
			w := c.me("acme", "a.b.c")
			if w.Code != tt.status || strings.Contains(w.Body.String(), oidcCanary) {
				t.Errorf("response = %d %s, want %d without the cause", w.Code, w.Body, tt.status)
			}
			line := logs.lines(t)[0]
			if reason, _ := line["failure_reason"].(string); reason != tt.wantReason || line["level"] != tt.wantLevel {
				t.Errorf("log line = %v, want reason %q at %s", line, tt.wantReason, tt.wantLevel)
			}
			if strings.Contains(logs.String(), oidcCanary) {
				t.Errorf("log holds the error's text:\n%s", logs)
			}
		})
	}
}

func TestWithoutAnIssuerAnIDTokenIsRefused(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(nil) // no OIDCIssuer: no verifier
	c := &caller{h: a.handler()}
	if w := c.me("acme", "a.b.c"); w.Code != 401 || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
		t.Errorf("response = %d %s, want the one 401", w.Code, w.Body)
	}
	if line := logs.lines(t)[0]; line["failure_reason"] != "unsupported_credential" {
		t.Errorf("log line = %v", line)
	}
}

// idFixture is an api without services in front of a fake issuer, on a clock
// the test moves. Its ID tokens get as far as verification and no further.
type idFixture struct {
	t    *testing.T
	iss  *httpapitest.Issuer
	clk  *manualClock
	c    *caller
	logs *syncBuffer
}

func newIDFixture(t *testing.T) *idFixture {
	t.Helper()
	iss := httpapitest.NewIssuer(t)
	logs, clk := &syncBuffer{}, newManualClock()
	h := NewHandler(t.Context(), Options{
		Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: clk, IDs: ids.UUIDv7{},
		OIDCIssuer: iss.URL(), OIDCClientID: iss.ClientID, OIDCTransport: iss.Transport(), StepUpMaxAge: DefaultStepUpMaxAge,
	})
	return &idFixture{t: t, iss: iss, clk: clk, c: &caller{h: h}, logs: logs}
}

func (f *idFixture) token(overrides map[string]any, opts ...httpapitest.MintOption) string {
	f.t.Helper()
	return f.iss.Mint(f.iss.Claims(f.clk.Now(), overrides), opts...)
}

// requestLines are the log lines of requests, in order.
func (f *idFixture) requestLines() []map[string]any {
	f.t.Helper()
	return linesWithMsg(f.t, f.logs, "request")
}

// outboundLines are the log lines of requests to the issuer, in order.
func (f *idFixture) outboundLines() []map[string]any {
	f.t.Helper()
	return linesWithMsg(f.t, f.logs, "issuer request")
}

// linesWithMsg returns the log lines with the message msg, in order.
func linesWithMsg(t *testing.T, logs *syncBuffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range logs.lines(t) {
		if l["msg"] == msg {
			out = append(out, l)
		}
	}
	return out
}

func TestDiscoveryIsCheckedBeforeTheTokenAndRetriedAtMostEveryTenSeconds(t *testing.T) {
	t.Parallel()
	f := newIDFixture(t)
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	// "a.b.c" is a token the verifier refuses on sight: with discovery down the
	// answer is still the 503, because discovery is checked first (§9.4).
	steps := []struct {
		name     string
		advance  time.Duration
		heal     bool
		wantCode int
		wantHits int
	}{
		{"the first ID token tries discovery and the issuer is down", 0, false, 503, 1},
		{"another at once makes no request", 0, false, 503, 1},
		{"nine seconds later still none", 9 * time.Second, false, 503, 1},
		{"just under ten seconds after the attempt, though the issuer is back", 999 * time.Millisecond, true, 503, 1},
		{"ten seconds after the attempt discovery succeeds and the token is judged", time.Millisecond, false, 401, 2},
		{"discovery is not fetched again", time.Hour, false, 401, 2},
	}
	for _, s := range steps {
		f.clk.advance(s.advance)
		if s.heal {
			f.iss.Override(httpapitest.DiscoveryPath, nil)
		}
		w := f.c.me("acme", "a.b.c")
		if w.Code != s.wantCode {
			t.Fatalf("%s: status = %d %s, want %d", s.name, w.Code, w.Body, s.wantCode)
		}
		if s.wantCode == 503 && w.Body.String() != issuerUnavailableBody {
			t.Fatalf("%s: body = %s, want the one 503", s.name, w.Body)
		}
		if got := f.iss.DiscoveryHits(); got != s.wantHits {
			t.Fatalf("%s: discovery hits = %d, want %d", s.name, got, s.wantHits)
		}
	}
	lines := f.requestLines()
	if got := lines[len(lines)-1]["failure_reason"]; got != "malformed_id_token" {
		t.Errorf("last request logged %v, want malformed_id_token once discovery succeeded", got)
	}
	// One line for each of the two attempts that reached the issuer.
	out := f.outboundLines()
	if len(out) != 2 || out[0]["target"] != "discovery" || out[0]["outcome"] != "status" ||
		out[1]["target"] != "discovery" || out[1]["outcome"] != "ok" {
		t.Errorf("outbound lines = %v, want discovery/status then discovery/ok", out)
	}
}

func TestATokenTheVerifierRefusesNeverReachesTheDatabase(t *testing.T) {
	t.Parallel()
	f := newIDFixture(t) // no services: a database call would panic, which is a 500
	now := f.clk.Now()
	canarySub := map[string]any{"sub": oidcCanary + "-subject"}
	tests := []struct {
		name   string
		raw    string
		reason string
	}{
		{"a signature of another key", f.token(canarySub, httpapitest.WithUnlistedKey()), reasonIDTokenRejected},
		{"an expired token", f.token(map[string]any{
			"sub": oidcCanary + "-subject", "iat": now.Add(-2 * time.Hour).Unix(), "exp": now.Add(-time.Hour).Unix(),
		}), reasonExpired},
		{"another audience", f.token(map[string]any{"sub": oidcCanary + "-subject", "aud": "another-client"}), reasonIDTokenRejected},
		{"another issuer", f.token(map[string]any{"sub": oidcCanary + "-subject", "iss": "https://other.example"}), reasonIDTokenRejected},
		{"alg none", f.token(canarySub, httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature(nil)), reasonAlgNotAllowed},
		{"no signature at all", f.token(canarySub, httpapitest.WithSignature(nil)), reasonIDTokenRejected},
	}
	for _, tt := range tests {
		w := f.c.me("acme", tt.raw)
		if w.Code != 401 || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
			t.Errorf("%s: response = %d %s, want the one 401", tt.name, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), oidcCanary) {
			t.Errorf("%s: the body holds a claim of the token", tt.name)
		}
	}
	lines := f.requestLines()
	if len(lines) != len(tests) {
		t.Fatalf("%d request lines, want %d", len(lines), len(tests))
	}
	for i, tt := range tests {
		if lines[i]["failure_reason"] != tt.reason || lines[i]["actor_id"] != nil || lines[i]["workspace_id"] != nil {
			t.Errorf("%s: log line = %v, want failure_reason %s and no actor", tt.name, lines[i], tt.reason)
		}
		for _, secret := range append(strings.Split(tt.raw, "."), tt.raw) {
			if secret != "" && strings.Contains(f.logs.String(), secret) {
				t.Errorf("%s: the log holds the token or a part of it", tt.name)
			}
		}
	}
	if strings.Contains(f.logs.String(), oidcCanary) {
		t.Errorf("the log holds a claim of a token:\n%s", f.logs)
	}
}

func TestEachRequestToTheIssuerLogsOneLineWithItsTargetAndOutcomeOnly(t *testing.T) {
	t.Parallel()
	f := newIDFixture(t)
	// The first token fetches the document and the key set; the second fails its
	// signature, which makes go-oidc ask for the key set again within the minute:
	// the egress refuses, and that attempt is logged too.
	f.c.me("acme", f.token(nil, httpapitest.WithUnlistedKey()))
	f.c.me("acme", f.token(nil, httpapitest.WithUnlistedKey()))
	want := []struct{ target, outcome, level string }{
		{"discovery", "ok", "INFO"},
		{"jwks", "ok", "INFO"},
		{"jwks", "refused", "WARN"},
	}
	out := f.outboundLines()
	if len(out) != len(want) {
		t.Fatalf("outbound lines = %v, want %d", out, len(want))
	}
	for i, w := range want {
		keys := slices.Sorted(maps.Keys(out[i]))
		if out[i]["target"] != w.target || out[i]["outcome"] != w.outcome || out[i]["level"] != w.level ||
			!slices.Equal(keys, []string{"level", "msg", "outcome", "target", "time"}) {
			t.Errorf("outbound line %d = %v, want target %s and outcome %s and nothing else", i, out[i], w.target, w.outcome)
		}
	}
	if got := f.iss.DiscoveryHits() + f.iss.JWKSHits(); got != 2 {
		t.Errorf("the issuer saw %d requests, want 2: a refused attempt sends nothing", got)
	}
	if strings.Contains(f.logs.String(), "127.0.0.1") || strings.Contains(f.logs.String(), httpapitest.JWKSPath) {
		t.Errorf("the log names the issuer's address or path:\n%s", f.logs)
	}
}

func TestRecentLoginAcceptsAnAgeUpToTheMaxAgeAndSkewUpToSixtySeconds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		authTime time.Time
		maxAge   time.Duration
		want     bool
	}{
		{"a login this instant", now, 10 * time.Minute, true},
		{"a login a second ago", now.Add(-time.Second), 10 * time.Minute, true},
		{"an age of exactly the max age", now.Add(-10 * time.Minute), 10 * time.Minute, true},
		{"one second over the max age", now.Add(-10*time.Minute - time.Second), 10 * time.Minute, false},
		{"one nanosecond over the max age", now.Add(-10*time.Minute - time.Nanosecond), 10 * time.Minute, false},
		{"an age of exactly the smallest max age", now.Add(-time.Minute), time.Minute, true},
		{"one second over the smallest max age", now.Add(-time.Minute - time.Second), time.Minute, false},
		{"an age of exactly the largest max age", now.Add(-time.Hour), time.Hour, true},
		{"one second over the largest max age", now.Add(-time.Hour - time.Second), time.Hour, false},
		{"a login exactly 60 seconds ahead", now.Add(60 * time.Second), 10 * time.Minute, true},
		{"a login one nanosecond beyond 60 seconds ahead", now.Add(60*time.Second + time.Nanosecond), 10 * time.Minute, false},
		{"a login 61 seconds ahead", now.Add(61 * time.Second), 10 * time.Minute, false},
		{"a login a day ahead", now.Add(24 * time.Hour), 10 * time.Minute, false},
		{"no auth_time at all", time.Time{}, 10 * time.Minute, false},
		{"an auth_time of the epoch", time.Unix(0, 0).UTC(), 10 * time.Minute, false},
		{"no auth_time even for the largest max age", time.Time{}, time.Hour, false},
		// Options.StepUpMaxAge left at zero: only from now to 60 seconds ahead.
		{"a zero max age admits a login this instant", now, 0, true},
		{"a zero max age admits a login 60 seconds ahead", now.Add(60 * time.Second), 0, true},
		{"a zero max age refuses a login a nanosecond ago", now.Add(-time.Nanosecond), 0, false},
		{"a zero max age refuses a login 61 seconds ahead", now.Add(61 * time.Second), 0, false},
		{"a zero max age refuses no auth_time", time.Time{}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := recentLogin(tt.authTime, now, tt.maxAge); got != tt.want {
				t.Errorf("recentLogin(%v, now, %v) = %t, want %t", tt.authTime.Sub(now), tt.maxAge, got, tt.want)
			}
		})
	}
}

func TestRequireStepUpAsksForAPersonBeforeItLooksAtTheLogin(t *testing.T) {
	t.Parallel()
	a, _, clk := newTestAPI(nil)
	a.stepUpMaxAge = 10 * time.Minute
	now := clk.Now()
	logins := []struct {
		name     string
		authTime time.Time
	}{
		{"a fresh login", now},
		{"a stale login", now.Add(-time.Hour)},
		{"no auth_time", time.Time{}},
	}
	for _, kind := range []tenancy.Kind{tenancy.KindAgent, tenancy.KindService, tenancy.Kind("")} {
		for _, login := range logins {
			t.Run(fmt.Sprintf("%q with %s is forbidden, not asked for a login", kind, login.name), func(t *testing.T) {
				t.Parallel()
				rec := &record{}
				err := a.requireStepUp(rec, tenancy.Actor{Kind: kind}, login.authTime)
				if errs.KindOf(err) != errs.Forbidden || errors.Is(err, errRecentLogin) {
					t.Errorf("requireStepUp = %v, want a forbidden error that is not errRecentLogin", err)
				}
				if rec.reason != "" {
					t.Errorf("failure_reason = %q, want none: a 403 is not a failed authentication", rec.reason)
				}
			})
		}
	}
	human := tenancy.Actor{Kind: tenancy.KindHuman}
	for _, login := range logins {
		t.Run("a human with "+login.name, func(t *testing.T) {
			t.Parallel()
			rec := &record{}
			err := a.requireStepUp(rec, human, login.authTime)
			if login.name == "a fresh login" {
				if err != nil || rec.reason != "" {
					t.Errorf("requireStepUp = %v (reason %q), want nil", err, rec.reason)
				}
				return
			}
			if !errors.Is(err, errRecentLogin) || rec.reason != "recent_login_required" {
				t.Errorf("requireStepUp = %v (reason %q), want errRecentLogin and reason recent_login_required", err, rec.reason)
			}
		})
	}
}

// failingDatabase starts a server that speaks enough of the PostgreSQL protocol
// for pgx to connect, to begin and roll back a transaction and to prepare a
// statement, and that answers every prepared statement with an error of the
// given SQLSTATE. It stands in for a refusal that no test role can cause (a
// grant that refuses a lookup, 42501), so the real driver, postgres.Classify and
// tenancy are what turn it into an errs.Error (TEST-DB-01 names this exception).
// The message and the constraint of the error are canaries. It returns the
// database URL. When the test ends it closes the listener and every connection
// and waits for the goroutines that served them, so none outlives the test.
func failingDatabase(t *testing.T, sqlstate string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex // guards closed and conns
		closed bool
		conns  []net.Conn
	)
	// track records conn so that the cleanup can close it, and reports false
	// when the cleanup has run already and the caller must close it itself.
	track := func(conn net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return false
		}
		conns = append(conns, conn)
		return true
	}
	t.Cleanup(func() {
		_ = ln.Close() // ends the accept loop
		mu.Lock()
		closed = true
		for _, conn := range conns {
			_ = conn.Close() // ends the goroutine that serves it
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !track(conn) {
				_ = conn.Close()
				return
			}
			wg.Go(func() { serveFailingDatabase(conn, sqlstate) })
		}
	})
	return "postgres://cohivela_app@" + ln.Addr().String() + "/cohivela?sslmode=disable"
}

func serveFailingDatabase(conn net.Conn, sqlstate string) {
	defer conn.Close()
	be := pgproto3.NewBackend(conn, conn)
	if _, err := be.ReceiveStartupMessage(); err != nil {
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query: // the ping, BEGIN and ROLLBACK
			if m.String == ";" {
				be.Send(&pgproto3.EmptyQueryResponse{})
			} else {
				tag, _, _ := strings.Cut(strings.ToUpper(m.String), " ")
				be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
			}
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Parse: // the first message of every statement: refuse it
			be.Send(&pgproto3.ErrorResponse{
				Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: sqlstate,
				Message: "refused: " + canaryCause, ConstraintName: canaryCause,
			})
		case *pgproto3.Sync: // the end of a refused statement
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Terminate:
			return
		}
		if be.Flush() != nil {
			return
		}
	}
}

// databaseFailureAPI is an api whose services run on failingDatabase(sqlstate)
// and whose ID tokens go to v.
func databaseFailureAPI(t *testing.T, sqlstate string, v idTokenVerifier) (*caller, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	svc, err := app.New(ctx, config.Config{DatabaseURL: failingDatabase(t, sqlstate)})
	if err != nil {
		t.Fatalf("app.New: %T", err)
	}
	t.Cleanup(svc.Close)
	logs := &syncBuffer{}
	a := newAPI(t.Context(), Options{
		Services: svc, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: newManualClock(), IDs: ids.UUIDv7{},
	})
	a.verifier = v
	return &caller{h: a.handler()}, logs
}

// TestAnErrorOfTheDatabaseWhileAuthenticatingIsAnInternalErrorUnlessItIsAnOutage
// runs both kinds of credential through the real driver, postgres.Classify and
// tenancy against a database that refuses the lookup of the credential. Before
// authentication succeeds the caller may be a stranger, so the answer is the
// generic 500 whatever kind Classify gave the refusal; the SQLSTATE and the type
// of the cause go only to the log line (§9.4, §9.7). An outage stays a 503.
func TestAnErrorOfTheDatabaseWhileAuthenticatingIsAnInternalErrorUnlessItIsAnOutage(t *testing.T) {
	t.Parallel()
	agentToken := tenancy.FormatToken(uuid.MustParse("0198a4c2-7d1e-7b3a-9c55-3f0a6e2b8d41"), [32]byte{1})
	idToken := &fakeVerifier{verify: func(context.Context, string) (VerifiedIDToken, error) {
		return VerifiedIDToken{Issuer: "https://issuer.example.com", Subject: "subject-1", AuthTime: time.Unix(1, 0).UTC()}, nil
	}}
	credentials := []struct {
		name       string
		credential string
	}{
		{"agent token", agentToken},
		{"ID token", "a.b.c"},
	}
	tests := []struct {
		name     string
		sqlstate string
		classify string // what postgres.Classify makes of it, for the failure message
		status   int
		level    string
	}{
		{"a grant refuses the lookup", "42501", "forbidden", 500, "ERROR"},
		{"a check constraint", "23514", "invalid", 500, "ERROR"},
		{"a foreign key", "23503", "invalid", 500, "ERROR"},
		{"a unique constraint", "23505", "conflict", 500, "ERROR"},
		{"too many connections", "53300", "unavailable", 503, "WARN"},
		{"a connection exception", "08006", "unavailable", 503, "WARN"},
	}
	for _, tt := range tests {
		for _, cred := range credentials {
			t.Run(tt.name+" for an "+cred.name, func(t *testing.T) {
				t.Parallel()
				c, logs := databaseFailureAPI(t, tt.sqlstate, idToken)
				w := c.me("acme", cred.credential)

				want := internalBody
				if tt.status == 503 {
					want = unavailableBody
				}
				if w.Code != tt.status || w.Body.String() != want {
					t.Errorf("response (Classify: %s) = %d %s, want %d %s", tt.classify, w.Code, w.Body, tt.status, want)
				}
				if w.Header().Get("WWW-Authenticate") != "" || w.Header().Get("Retry-After") != "" {
					t.Errorf("headers = %v, want neither WWW-Authenticate nor Retry-After", w.Header())
				}
				for _, leaked := range []string{canaryCause, tt.sqlstate, "sqlstate", "constraint", "forbidden", "conflict"} {
					if strings.Contains(w.Body.String(), leaked) {
						t.Errorf("body %s carries %q", w.Body, leaked)
					}
				}

				lines := logs.lines(t)
				if len(lines) != 1 {
					t.Fatalf("log has %d lines, want the one request line:\n%s", len(lines), logs)
				}
				line := lines[0]
				if line["status"] != float64(tt.status) || line["level"] != tt.level || line["sqlstate"] != tt.sqlstate {
					t.Errorf("log line = %v, want status %d at %s with sqlstate %s", line, tt.status, tt.level, tt.sqlstate)
				}
				if line["actor_id"] != nil || line["failure_reason"] != nil {
					t.Errorf("log line = %v, want no actor and no failure_reason: nothing was refused", line)
				}
				if tt.status == 500 && (line["error"] != "internal" || line["cause_type"] != "*errs.Error") {
					t.Errorf("log line = %v, want error internal and the type of the cause", line)
				}
				if strings.Contains(logs.String(), canaryCause) {
					t.Errorf("log holds the text or the constraint of the database error:\n%s", logs)
				}
			})
		}
	}
}

// TestAnErrorOfAnotherKindFromTheVerifierIsAnInternalError: whatever an
// errs.Error of another kind than a refusal or an outage means to the
// verifier's caller, it is the generic 500 before authentication, and the
// SQLSTATE it carries is in the log only.
func TestAnErrorOfAnotherKindFromTheVerifierIsAnInternalError(t *testing.T) {
	t.Parallel()
	for _, kind := range []errs.Kind{errs.Forbidden, errs.Invalid, errs.Conflict, errs.NotFound, errs.RevisionConflict, errs.IdempotencyConflict} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			cause := errors.New(canaryCause)
			c, logs := fakeVerifierAPI(&fakeVerifier{verify: func(context.Context, string) (VerifiedIDToken, error) {
				return VerifiedIDToken{}, errs.E(kind, "test.Verify", map[string]string{"sqlstate": "42501", "constraint": canaryCause}, cause)
			}})
			w := c.me("acme", "a.b.c")
			if w.Code != 500 || w.Body.String() != internalBody {
				t.Errorf("response = %d %s, want the generic 500", w.Code, w.Body)
			}
			line := logs.lines(t)[0]
			if line["sqlstate"] != "42501" || line["cause_type"] != "*errs.Error" || line["level"] != "ERROR" {
				t.Errorf("log line = %v, want sqlstate, cause type and level ERROR", line)
			}
			if strings.Contains(logs.String(), canaryCause) || strings.Contains(w.Body.String(), canaryCause) {
				t.Errorf("the error's text or constraint reached the log or the response:\n%s", logs)
			}
		})
	}
}
