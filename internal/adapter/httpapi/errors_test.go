package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// canaryCause stands for text a cause may hold; no response may carry it.
const canaryCause = "canary-cause-58"

func TestFailMapsEveryKindToItsStatus(t *testing.T) {
	t.Parallel()
	cause := errors.New(canaryCause)
	tests := []struct {
		name    string
		err     error
		status  int
		code    string
		headers map[string]string
	}{
		{"invalid", errs.E(errs.Invalid, "op", map[string]string{"field": "title"}, cause), 400, "invalid", nil},
		{"unauthenticated", errs.E(errs.Unauthenticated, "tenancy.AuthenticateToken", map[string]string{"reason": "x"}, cause), 401, "unauthenticated", map[string]string{"WWW-Authenticate": "Bearer"}},
		{"recent login required", errRecentLogin, 401, "unauthenticated", map[string]string{"WWW-Authenticate": "Bearer"}},
		{"forbidden", errs.E(errs.Forbidden, "op", nil, cause), 403, "forbidden", nil},
		{"not found", errs.E(errs.NotFound, "op", nil, cause), 404, "not_found", nil},
		{"revision conflict", errs.E(errs.RevisionConflict, "op", nil, cause), 409, "revision_conflict", nil},
		{"idempotency conflict", errs.E(errs.IdempotencyConflict, "op", nil, cause), 409, "idempotency_conflict", nil},
		{"conflict", errs.E(errs.Conflict, "op", nil, cause), 409, "conflict", nil},
		{"rate limited", errRateLimited(), 429, "unavailable", map[string]string{"Retry-After": "1"}},
		{"overloaded", errs.E(errs.Unavailable, "op", map[string]string{"rule": ruleOverloaded}, nil), 503, "unavailable", map[string]string{"Retry-After": "1"}},
		{"unavailable", errs.E(errs.Unavailable, "op", nil, cause), 503, "unavailable", map[string]string{"Retry-After": ""}},
		{"issuer unavailable", errIssuerUnavailable(), 503, "unavailable", map[string]string{"Retry-After": "", "WWW-Authenticate": ""}},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), 503, "unavailable", nil},
		{"canceled", fmt.Errorf("query: %w", context.Canceled), 503, "unavailable", nil},
		{"unknown kind", errs.E(errs.Kind("new_kind"), "op", nil, cause), 500, "internal", nil},
		{"error while authenticating", authInternalError{cause: errs.E(errs.Forbidden, "op", map[string]string{"sqlstate": "42501"}, cause)}, 500, "internal", nil},
		{"plain error", cause, 500, "internal", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			fail(w, httptest.NewRequest(http.MethodGet, "/", nil), tt.err)
			if w.Code != tt.status {
				t.Errorf("status = %d, want %d", w.Code, tt.status)
			}
			var doc wire.Error
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.Schema != "cohivela.error.v1" || doc.Error.Code != tt.code {
				t.Errorf("body = %s (%v), want a cohivela.error.v1 with code %s", w.Body, err, tt.code)
			}
			if strings.Contains(w.Body.String(), canaryCause) {
				t.Errorf("body %s carries the cause", w.Body)
			}
			for k, v := range tt.headers {
				if got := w.Header().Get(k); got != v {
					t.Errorf("header %s = %q, want %q", k, got, v)
				}
			}
			if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("headers = %v, want no-store and nosniff", w.Header())
			}
		})
	}
}

// TestASuccessDocumentKeepsHTMLCharactersAndAnErrorDocumentEscapesThem: the body of
// a success is the CLI's --json bytes, which write <, > and & as they are, and an
// error document is written as the CLI writes its own, with the escapes of
// encoding/json's default (09 §9.4).
func TestASuccessDocumentKeepsHTMLCharactersAndAnErrorDocumentEscapesThem(t *testing.T) {
	t.Parallel()
	const text = "a <b> & c"
	var cliBytes strings.Builder
	enc := json.NewEncoder(&cliBytes)
	enc.SetEscapeHTML(false) // what cli.print does for --json
	doc := map[string]string{"schema": "x", "text": text}
	if err := enc.Encode(doc); err != nil {
		t.Fatal(err)
	}

	ok := httptest.NewRecorder()
	writeJSON(ok, http.StatusOK, doc)
	if got := ok.Body.String(); got != cliBytes.String() || !strings.Contains(got, text) {
		t.Errorf("success body = %q, want the CLI's %q", got, cliBytes.String())
	}

	bad := httptest.NewRecorder()
	writeErrorJSON(bad, http.StatusBadRequest, wire.NewError("invalid", text, nil))
	var want strings.Builder
	if err := json.NewEncoder(&want).Encode(wire.NewError("invalid", text, nil)); err != nil { // cli.report
		t.Fatal(err)
	}
	if got := bad.Body.String(); got != want.String() || strings.Contains(got, text) || !strings.Contains(got, `a \u003cb\u003e \u0026 c`) {
		t.Errorf("error body = %q, want the CLI's %q", got, want.String())
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{"success": ok, "error": bad} {
		if rec.Header().Get("Content-Type") != "application/json; charset=utf-8" || rec.Header().Get("Cache-Control") != "no-store" ||
			rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s headers = %v", name, rec.Header())
		}
	}
}

func TestUnavailableBodyNeverCarriesTheDatabaseState(t *testing.T) {
	t.Parallel()
	cause := errors.New(canaryCause)
	const head = `{"schema":"cohivela.error.v1","error":`
	tests := []struct {
		name       string
		err        error
		status     int
		body       string
		retryAfter string
	}{
		{
			"a SQLSTATE is not shown",
			errs.E(errs.Unavailable, "postgres.Classify", map[string]string{"sqlstate": "53300"}, cause),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{}}}` + "\n", "",
		},
		{
			"only the rule of a schema that is behind is shown",
			errs.E(errs.Unavailable, "migrations.CheckCurrent", map[string]string{"rule": "schema_behind", "sqlstate": "42P01", "have": "0"}, cause),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{"rule":"schema_behind"}}}` + "\n", "",
		},
		{
			"only the rule of exhausted retries is shown",
			errs.E(errs.Unavailable, "postgres.InTx", map[string]string{"rule": "retries_exhausted", "sqlstate": "40001", "constraint": "decisions_pkey"}, cause),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{"rule":"retries_exhausted"}}}` + "\n", "",
		},
		{
			"the details of an unavailable error without a rule are dropped",
			errs.E(errs.Unavailable, "postgres.Classify", map[string]string{"constraint": "decisions_pkey", "latest_revision": "4"}, cause),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{}}}` + "\n", "",
		},
		{
			"overloaded keeps its rule and Retry-After",
			errs.E(errs.Unavailable, "httpapi.limit", map[string]string{"rule": ruleOverloaded}, nil),
			503, head + `{"code":"unavailable","message":"httpapi.limit (rule=overloaded)","details":{"rule":"overloaded"}}}` + "\n", "1",
		},
		{
			"rate limited stays a 429 with Retry-After",
			errRateLimited(),
			429, head + `{"code":"unavailable","message":"httpapi.limit (rule=rate_limited)","details":{"rule":"rate_limited"}}}` + "\n", "1",
		},
		{
			"an unavailable issuer shows its rule and nothing of the failure",
			errs.E(errs.Unavailable, "httpapi.authenticate", map[string]string{"rule": ruleIssuerUnavailable, "reason": "request_failed", "sqlstate": "53300"}, cause),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{"rule":"issuer_unavailable"}}}` + "\n", "",
		},
		{
			"the answer to an ID token while discovery has not succeeded",
			errIssuerUnavailable(),
			503, head + `{"code":"unavailable","message":"service unavailable","details":{"rule":"issuer_unavailable"}}}` + "\n", "",
		},
		{
			"a deadline keeps its own message and rule",
			fmt.Errorf("query: %w", context.DeadlineExceeded),
			503, head + `{"code":"unavailable","message":"request deadline exceeded","details":{"rule":"deadline"}}}` + "\n", "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			fail(w, httptest.NewRequest(http.MethodGet, "/", nil), tt.err)
			if w.Code != tt.status {
				t.Errorf("status = %d, want %d", w.Code, tt.status)
			}
			if got := w.Body.String(); got != tt.body {
				t.Errorf("body = %q, want %q", got, tt.body)
			}
			if got := w.Header().Get("Retry-After"); got != tt.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tt.retryAfter)
			}
		})
	}
}

func TestEveryUnauthenticatedResponseIsTheSame(t *testing.T) {
	t.Parallel()
	var bodies []string
	for _, err := range []error{
		errs.E(errs.Unauthenticated, "httpapi.authenticate", nil, nil),
		errs.E(errs.Unauthenticated, "tenancy.AuthenticateToken", nil, errors.New("authentication failed: unknown_workspace")),
		errs.E(errs.Unauthenticated, "tenancy.AuthenticateIdentity", map[string]string{"x": "y"}, nil),
		// The rule alone does not make the step-up answer: only the sentinel does.
		errs.E(errs.Unauthenticated, "tenancy.AuthenticateIdentity", map[string]string{"rule": ruleRecentLoginRequired}, nil),
		errs.E(errs.Unauthenticated, "httpapi.requireStepUp", map[string]string{"rule": ruleRecentLoginRequired}, nil),
	} {
		w := httptest.NewRecorder()
		fail(w, httptest.NewRequest(http.MethodGet, "/", nil), err)
		bodies = append(bodies, w.Body.String())
	}
	want := `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"authentication failed","details":{}}}` + "\n"
	for i, b := range bodies {
		if b != want {
			t.Errorf("body %d = %q, want %q", i, b, want)
		}
	}
}

func TestOnlyTheRecentLoginSentinelIsAnotherUnauthenticatedBody(t *testing.T) {
	t.Parallel()
	const want = `{"schema":"cohivela.error.v1","error":{"code":"unauthenticated","message":"recent login required","details":{"rule":"recent_login_required"}}}` + "\n"
	for name, err := range map[string]error{
		"the sentinel":         errRecentLogin,
		"the sentinel wrapped": fmt.Errorf("step-up: %w", errRecentLogin),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			fail(w, httptest.NewRequest(http.MethodPost, "/", nil), err)
			if w.Code != 401 || w.Body.String() != want || w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("response = %d %q (WWW-Authenticate %q), want 401 %q with Bearer", w.Code, w.Body, w.Header().Get("WWW-Authenticate"), want)
			}
			if w.Body.String() == mustJSON(t, unauthenticatedDoc) {
				t.Errorf("the step-up 401 is the fixed 401")
			}
		})
	}
}

// TestPreAuthErrorKeepsOnlyARefusalAnOutageAndTheDeadline: before authentication
// succeeds the answer may be a 401, the limits, unavailable or internal and
// nothing else (§9.4), so any other kind of error is the generic 500, its
// SQLSTATE and the type of its cause go only to the log line, and nothing of the
// error (text, constraint, operation) reaches the body or the log.
func TestPreAuthErrorKeepsOnlyARefusalAnOutageAndTheDeadline(t *testing.T) {
	t.Parallel()
	cause := errors.New(canaryCause)
	database := map[string]string{"sqlstate": "42501", "constraint": canaryCause}
	tests := []struct {
		name      string
		err       error
		status    int
		sqlstate  string // "" when the line must not carry the attribute
		causeType string // "" when the line must not carry the attribute
	}{
		{"a refusal of the credential", errs.E(errs.Unauthenticated, "tenancy.AuthenticateToken", map[string]string{"sqlstate": "23505"}, cause), 401, "", ""},
		{"an outage of the database", errs.E(errs.Unavailable, "postgres.Classify", map[string]string{"sqlstate": "53300", "constraint": canaryCause}, cause), 503, "53300", ""},
		{"an issuer that is unavailable", errIssuerUnavailable(), 503, "", ""},
		{"the request deadline", fmt.Errorf("verify: %w", context.DeadlineExceeded), 503, "", ""},
		{"the client went away", fmt.Errorf("verify: %w", context.Canceled), 503, "", ""},
		{"an error that is not an errs.Error is already internal", cause, 500, "", "*errors.errorString"},

		{"forbidden by a grant (42501)", errs.E(errs.Forbidden, "postgres.Classify", database, cause), 500, "42501", "*errs.Error"},
		{"forbidden without a SQLSTATE", errs.E(errs.Forbidden, "tenancy.RequireKind", nil, cause), 500, "", "*errs.Error"},
		{"invalid by a check constraint (23514)", errs.E(errs.Invalid, "postgres.Classify", map[string]string{"sqlstate": "23514", "constraint": canaryCause}, cause), 500, "23514", "*errs.Error"},
		{"conflict by a unique constraint (23505)", errs.E(errs.Conflict, "postgres.Classify", map[string]string{"sqlstate": "23505", "constraint": canaryCause}, cause), 500, "23505", "*errs.Error"},
		{"not found", errs.E(errs.NotFound, "tenancy.target", map[string]string{"rule": "no_such_principal"}, cause), 500, "", "*errs.Error"},
		{"revision conflict", errs.E(errs.RevisionConflict, "op", map[string]string{"latest_revision": "4"}, cause), 500, "", "*errs.Error"},
		{"idempotency conflict", errs.E(errs.IdempotencyConflict, "op", nil, cause), 500, "", "*errs.Error"},
		{"a kind that does not exist yet", errs.E(errs.Kind("new_kind"), "op", database, cause), 500, "42501", "*errs.Error"},
		{"a refusal of another kind wrapped further in", fmt.Errorf("authenticate: %w", errs.E(errs.Forbidden, "op", database, cause)), 500, "42501", "*fmt.wrapError"},
	}
	const internal = `{"schema":"cohivela.error.v1","error":{"code":"internal","message":"unexpected error","details":{}}}` + "\n"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := preAuthError(tt.err)
			if tt.status != 500 && got != tt.err {
				t.Errorf("preAuthError changed an error that keeps its mapping: %v", got)
			}
			if tt.status == 500 && !errors.Is(got, cause) {
				t.Errorf("preAuthError(%v) lost the cause: the log needs it", tt.err)
			}

			a, logs, _ := newTestAPI(nil)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) { fail(w, r, preAuthError(tt.err)) })
			w := do(a.observe(a.limit(mux)), http.MethodGet, "/fail", nil, nil)
			if w.Code != tt.status {
				t.Errorf("status = %d, want %d", w.Code, tt.status)
			}
			if tt.status == 500 && w.Body.String() != internal {
				t.Errorf("body = %q, want the generic internal document %q", w.Body, internal)
			}
			if tt.status != 500 {
				_, doc := response(tt.err)
				if w.Body.String() != mustJSON(t, doc) {
					t.Errorf("body = %q, want the one the error had without preAuthError: %q", w.Body, mustJSON(t, doc))
				}
			}
			for _, leaked := range []string{canaryCause, "sqlstate", "constraint", "42501", "23514", "23505", "forbidden", "conflict", "RequireKind", "Classify"} {
				if tt.status == 500 && strings.Contains(w.Body.String(), leaked) {
					t.Errorf("body %s carries %q", w.Body, leaked)
				}
			}
			if strings.Contains(logs.String(), canaryCause) {
				t.Errorf("log holds text of the error:\n%s", logs)
			}
			lines := logs.lines(t)
			if len(lines) != 1 {
				t.Fatalf("log has %d lines, want the one request line:\n%s", len(lines), logs)
			}
			if got, has := lines[0]["sqlstate"]; has != (tt.sqlstate != "") || (has && got != tt.sqlstate) {
				t.Errorf("log line sqlstate = %v (present: %v), want %q", got, has, tt.sqlstate)
			}
			if got, has := lines[0]["cause_type"]; has != (tt.causeType != "") || (has && got != tt.causeType) {
				t.Errorf("log line cause_type = %v (present: %v), want %q", got, has, tt.causeType)
			}
		})
	}
}
