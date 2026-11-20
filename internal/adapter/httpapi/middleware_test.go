package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
)

// syncBuffer is a log sink that handlers may write from many goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// lines returns the JSON log lines written so far.
func (s *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(s.b.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newTestAPI returns an api without services, for the layers that need none,
// and its log sink.
func newTestAPI(ready func(context.Context) error) (*api, *syncBuffer, *manualClock) {
	logs := &syncBuffer{}
	clk := newManualClock()
	return newAPI(context.Background(), Options{
		Ready: ready, Logger: slog.New(slog.NewJSONHandler(logs, nil)), Clock: clk, IDs: ids.UUIDv7{},
	}), logs, clk
}

func do(h http.Handler, method, target string, header http.Header, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = "192.0.2.1:4000"
	for k, vs := range header {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func code(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var doc struct {
		Error struct {
			Code    string            `json:"code"`
			Details map[string]string `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body %q is not an error document: %v", w.Body, err)
	}
	return doc.Error.Code
}

func TestHealthReadyAndUnknownPaths(t *testing.T) {
	t.Parallel()
	var notReady error
	var mu sync.Mutex
	a, logs, _ := newTestAPI(func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		return notReady
	})
	h := a.handler()
	if w := do(h, http.MethodGet, "/healthz", nil, nil); w.Code != 200 || w.Body.String() != "{\"status\":\"ok\"}\n" {
		t.Errorf("healthz = %d %s", w.Code, w.Body)
	}
	if w := do(h, http.MethodGet, "/readyz", nil, nil); w.Code != 200 {
		t.Errorf("readyz = %d %s", w.Code, w.Body)
	}
	mu.Lock()
	notReady = errs.E(errs.Unavailable, "migrations.CheckCurrent", map[string]string{"rule": "schema_behind", "have": "12"}, nil)
	mu.Unlock()
	w := do(h, http.MethodGet, "/readyz", nil, nil)
	if w.Code != 503 || w.Body.String() != `{"schema":"cohivela.error.v1","error":{"code":"unavailable","message":"not ready","details":{}}}`+"\n" {
		t.Errorf("readyz when not ready = %d %s, want 503 without details", w.Code, w.Body)
	}
	for _, target := range []string{"/", "/v2/anything", "/healthz/x"} {
		if w := do(h, http.MethodGet, target, nil, nil); w.Code != 404 || code(t, w) != "not_found" {
			t.Errorf("GET %s = %d %s, want 404 not_found", target, w.Code, w.Body)
		}
	}
	if w := do(h, http.MethodPost, "/healthz", nil, nil); w.Code != 404 || code(t, w) != "not_found" {
		t.Errorf("POST /healthz = %d %s, want a JSON 404", w.Code, w.Body)
	}
	lines := logs.lines(t)
	if len(lines) != 7 {
		t.Fatalf("log has %d lines, want one per request (7):\n%s", len(lines), logs)
	}
	notReadyLine := lines[2]
	if notReadyLine["route"] != "GET /readyz" || notReadyLine["status"] != float64(503) || notReadyLine["failure_reason"] != "schema_behind" {
		t.Errorf("not-ready log line = %v, want route, status 503 and reason", notReadyLine)
	}
	if lines[3]["route"] != "unmatched" {
		t.Errorf("unmatched log line = %v", lines[3])
	}
}

func TestEveryWorkspaceRouteNeedsACredentialFirst(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(nil)
	h := a.handler()
	for _, tc := range []struct {
		method, target, auth, reason string
	}{
		{http.MethodGet, "/v1/workspaces/acme/me", "", "no_bearer_credential"},
		{http.MethodGet, "/v1/workspaces/acme/no-such-route", "", "no_bearer_credential"},
		{http.MethodPost, "/v1/workspaces/acme/me", "Basic dXNlcg==", "no_bearer_credential"},
		{http.MethodGet, "/v1/workspaces/acme/me", "Bearer eyJhbGciOiJSUzI1NiJ9.e30.sig", "unsupported_credential"},
	} {
		header := http.Header{}
		if tc.auth != "" {
			header.Set("Authorization", tc.auth)
		}
		w := do(h, tc.method, tc.target, header, nil)
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
			t.Errorf("%s %s = %d %s, want the one 401", tc.method, tc.target, w.Code, w.Body)
		}
	}
	lines := logs.lines(t)
	if lines[0]["route"] != "GET /v1/workspaces/{ws}/me" || lines[0]["failure_reason"] != "no_bearer_credential" || lines[0]["error"] != "unauthenticated" {
		t.Errorf("log line = %v", lines[0])
	}
	if lines[3]["failure_reason"] != "unsupported_credential" {
		t.Errorf("log line = %v", lines[3])
	}
	if strings.Contains(logs.String(), "eyJhbGciOiJSUzI1NiJ9") || strings.Contains(logs.String(), "dXNlcg") {
		t.Errorf("log holds a credential:\n%s", logs)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestObserveGivesEachRequestAnIDAndRecoversPanics(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("canary-panic-value") })
	mux.HandleFunc("GET /late-panic", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		panic("canary-panic-value")
	})
	h := a.observe(a.limit(mux))
	w := do(h, http.MethodGet, "/panic", nil, nil)
	if w.Code != 500 || code(t, w) != "internal" {
		t.Errorf("panic = %d %s, want a 500 internal document", w.Code, w.Body)
	}
	func() {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler {
				t.Errorf("panic after the header: recovered %v, want http.ErrAbortHandler to abort the connection", v)
			}
		}()
		do(h, http.MethodGet, "/late-panic", nil, nil)
	}()
	id1 := w.Header().Get("X-Request-Id")
	id2 := do(h, http.MethodGet, "/panic", nil, nil).Header().Get("X-Request-Id")
	if len(id1) != 36 || id1 == id2 {
		t.Errorf("request IDs %q, %q, want distinct UUIDs", id1, id2)
	}
	r := httptest.NewRequest(http.MethodGet, "/panic", nil)
	r.Header.Set("X-Request-Id", "forged")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got := w.Header().Get("X-Request-Id"); got == "forged" || uuid.Validate(got) != nil || len(got) != 36 {
		t.Errorf("request ID %q, want a generated UUID, never the client's", got)
	}
	if strings.Contains(logs.String(), "canary-panic-value") {
		t.Errorf("log holds the panic value:\n%s", logs)
	}
	var panics, requests int
	for _, l := range logs.lines(t) {
		switch l["msg"] {
		case "panic":
			panics++
		case "request":
			requests++
			if l["status"] == float64(500) && (l["level"] != "ERROR" || l["cause_type"] != "*errors.errorString") {
				t.Errorf("500 log line = %v, want level ERROR and the cause type", l)
			}
		}
	}
	if panics != 4 || requests != 4 {
		t.Errorf("log has %d panic and %d request lines, want 4 and 4", panics, requests)
	}
}

// TestRequestLogCarriesTheSQLStateOfAServerError: the body of a 503 hides the
// SQLSTATE from the caller, so the operator's log line has it (GO-LOG-02 allows
// a SQLSTATE: it is the 5-character SQLSTATE code, never content).
func TestRequestLogCarriesTheSQLStateOfAServerError(t *testing.T) {
	t.Parallel()
	cause := errors.New(canaryCause)
	tests := []struct {
		name     string
		err      error
		status   int
		level    string
		sqlstate string // empty when the line must not carry the attribute
	}{
		{
			"a database outage logs its SQLSTATE",
			errs.E(errs.Unavailable, "postgres.Classify", map[string]string{"sqlstate": "53300"}, cause),
			503, "WARN", "53300",
		},
		{
			"a SQLSTATE next to a rule is logged",
			errs.E(errs.Unavailable, "migrations.CheckCurrent", map[string]string{"rule": "schema_behind", "sqlstate": "42P01"}, cause),
			503, "WARN", "42P01",
		},
		{
			"an internal error logs its SQLSTATE",
			errs.E(errs.Kind("new_kind"), "op", map[string]string{"sqlstate": "XX000"}, cause),
			500, "ERROR", "XX000",
		},
		{
			"an unavailable error without a SQLSTATE logs none",
			errs.E(errs.Unavailable, "op", map[string]string{"rule": "deadline"}, cause),
			503, "WARN", "",
		},
		{
			"a value that is not a SQLSTATE is never logged",
			errs.E(errs.Unavailable, "op", map[string]string{"sqlstate": canaryCause}, nil),
			503, "WARN", "",
		},
		{
			"a client error logs no SQLSTATE",
			errs.E(errs.Conflict, "op", map[string]string{"sqlstate": "23505"}, cause),
			409, "INFO", "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, logs, _ := newTestAPI(nil)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) { fail(w, r, tt.err) })
			w := do(a.observe(a.limit(mux)), http.MethodGet, "/fail", nil, nil)
			if w.Code != tt.status {
				t.Errorf("status = %d, want %d", w.Code, tt.status)
			}
			if body := w.Body.String(); tt.status >= 500 && strings.Contains(body, "sqlstate") {
				t.Errorf("body %s carries the SQLSTATE", body)
			}
			if strings.Contains(logs.String(), canaryCause) {
				t.Errorf("log holds a cause or a value that is not a SQLSTATE:\n%s", logs)
			}
			lines := logs.lines(t)
			if len(lines) != 1 {
				t.Fatalf("log has %d lines, want the one request line:\n%s", len(lines), logs)
			}
			line := lines[0]
			if line["status"] != float64(tt.status) || line["level"] != tt.level {
				t.Errorf("log line = %v, want status %d at level %s", line, tt.status, tt.level)
			}
			got, has := line["sqlstate"]
			switch {
			case tt.sqlstate == "" && has:
				t.Errorf("log line has sqlstate %v, want none", got)
			case tt.sqlstate != "" && got != tt.sqlstate:
				t.Errorf("log line sqlstate = %v, want %q", got, tt.sqlstate)
			}
		})
	}
}

func TestLogFieldsStayClasses(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(func(context.Context) error { return nil })
	h := a.handler()
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.Method = "CHV_CANARY_METHOD"
	h.ServeHTTP(httptest.NewRecorder(), r)
	lines := logs.lines(t)
	if lines[0]["method"] != "other" || strings.Contains(logs.String(), "CANARY") {
		t.Errorf("log line = %v, want method other and no client token", lines[0])
	}
}

// TestNoPathIsRedirected: the mux would redirect a non-canonical path before
// authentication and without the API's headers; the API answers instead.
func TestNoPathIsRedirected(t *testing.T) {
	t.Parallel()
	a, logs, clk := newTestAPI(func(context.Context) error { return nil })
	h := a.handler()
	for _, target := range []string{
		"/v1/workspaces/acme//me", "/v1/workspaces/acme/../other/me", "/v1/workspaces/acme/./me",
		"//healthz", "/healthz/.", "/v1/workspaces/acme/me/..",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			clk.advance(time.Second) // stay under the per-address limit
			w := do(h, method, target, nil, nil)
			if w.Code != 404 || code(t, w) != "not_found" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" {
				t.Errorf("%s %s = %d %v %s, want the JSON 404 without a redirect", method, target, w.Code, w.Header(), w.Body)
			}
		}
	}
	// Without the final slash, a workspace path authenticates like any other,
	// and so does a percent-encoded key, which is one segment whatever it holds.
	for _, target := range []string{
		"/v1/workspaces/acme",
		"/v1/workspaces/acme/decisions/a%2F%2Fb", "/v1/workspaces/acme/decisions/docs%2F..%2Fx",
		"/v1/workspaces/acme/decisions/a%2F/revisions", "/v1/workspaces/acme/decisions/%2Fabs",
		"/v1/workspaces/acme/decisions/a%2Fb", "/v1/workspaces/acme/%2E%2E/other/me", "/v1/workspaces/%2E%2E/me",
		"/v1/workspaces/acme/%2e%2E/other/me",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			clk.advance(time.Second)
			if w := do(h, method, target, nil, nil); w.Code != 401 || w.Header().Get("Location") != "" {
				t.Errorf("%s %s = %d, want 401 without a redirect", method, target, w.Code)
			}
		}
	}
	for _, l := range logs.lines(t) {
		if l["route"] == "" {
			t.Errorf("log line without a route: %v", l)
		}
	}
}

func TestIsCanonical(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]bool{
		"/": true, "/healthz": true, "/v1/workspaces/a/": true, "/v1/workspaces/a/me": true,
		"": false, "healthz": false, "//": false, "/a//b": false, "/a/./b": false, "/a/../b": false, "/a/.": false, "/a/..": false,
		// The escaped path is checked, where an encoded dot or slash is part of one segment.
		"/v1/workspaces/a/%2E%2E": true, "/a/%2F%2F/b": true, "/a%2F/": true,
	} {
		if got := isCanonical(p); got != want {
			t.Errorf("isCanonical(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestAbortHandlerPanicIsNotSwallowed(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestAPI(nil)
	h := a.observe(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler re-panicked", v)
		}
	}()
	do(h, http.MethodGet, "/", nil, nil)
}

func TestLimitCapsInFlightRequestsButNotHealthz(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(func(context.Context) error { return nil })
	h := a.handler()
	for range maxInFlight {
		a.inFlight <- struct{}{}
	}
	w := do(h, http.MethodGet, "/readyz", nil, nil)
	if w.Code != 503 || w.Header().Get("Retry-After") != "1" {
		t.Errorf("readyz at the cap = %d %s, want 503 with Retry-After", w.Code, w.Body)
	}
	if lines := logs.lines(t); lines[len(lines)-1]["route"] != routeRefused {
		t.Errorf("refused request logged as %v", lines[len(lines)-1])
	}
	if w := do(h, http.MethodGet, "/healthz", nil, nil); w.Code != 200 {
		t.Errorf("healthz at the cap = %d, want 200", w.Code)
	}
	<-a.inFlight
	if w := do(h, http.MethodGet, "/readyz", nil, nil); w.Code != 200 {
		t.Errorf("readyz below the cap = %d, want 200", w.Code)
	}
	if len(a.inFlight) != maxInFlight-1 {
		t.Errorf("in flight = %d after the request, want the slot released", len(a.inFlight))
	}
}

func TestLimitRateLimitsEachClientBeforeAuthentication(t *testing.T) {
	t.Parallel()
	a, logs, clk := newTestAPI(func(context.Context) error { return nil })
	h := a.handler()
	codes := map[int]int{}
	for range perClientRate + 5 {
		codes[do(h, http.MethodGet, "/v1/workspaces/acme/me", nil, nil).Code]++
	}
	if codes[401] != perClientRate || codes[429] != 5 {
		t.Errorf("statuses = %v, want %d x 401 then 5 x 429", codes, perClientRate)
	}
	w := do(h, http.MethodGet, "/readyz", nil, nil)
	if w.Code != 429 || w.Header().Get("Retry-After") != "1" || code(t, w) != "unavailable" {
		t.Errorf("readyz over the limit = %d %s, want 429 with Retry-After", w.Code, w.Body)
	}
	if lines := logs.lines(t); lines[len(lines)-1]["route"] != routeRefused {
		t.Errorf("refused request logged as %v", lines[len(lines)-1])
	}
	if w := do(h, http.MethodGet, "/healthz", nil, nil); w.Code != 200 {
		t.Errorf("healthz over the limit = %d, want 200 (exempt)", w.Code)
	}
	other := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	other.RemoteAddr = "192.0.2.2:4000"
	ow := httptest.NewRecorder()
	h.ServeHTTP(ow, other)
	if ow.Code != 200 {
		t.Errorf("another client = %d, want its own bucket", ow.Code)
	}
	clk.advance(time.Second)
	if w := do(h, http.MethodGet, "/readyz", nil, nil); w.Code != 200 {
		t.Errorf("after a second = %d, want 200", w.Code)
	}
}

func TestLimitSetsTheDeadlineAndTheBodyLimit(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestAPI(nil)
	var deadline time.Time
	var readErr error
	h := a.observe(a.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline, _ = r.Context().Deadline()
		_, readErr = io.ReadAll(r.Body)
	})))
	start := time.Now()
	do(h, http.MethodPost, "/x", nil, strings.NewReader(strings.Repeat("a", maxBody+1)))
	if d := deadline.Sub(start); d <= requestDeadline-time.Second || d > requestDeadline+time.Second {
		t.Errorf("deadline in %v, want about %v", d, requestDeadline)
	}
	if _, ok := errors.AsType[*http.MaxBytesError](readErr); !ok {
		t.Errorf("reading %d bytes = %v, want the 1 MiB limit", maxBody+1, readErr)
	}
}
