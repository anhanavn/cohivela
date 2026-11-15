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
		{"forbidden", errs.E(errs.Forbidden, "op", nil, cause), 403, "forbidden", nil},
		{"not found", errs.E(errs.NotFound, "op", nil, cause), 404, "not_found", nil},
		{"revision conflict", errs.E(errs.RevisionConflict, "op", nil, cause), 409, "revision_conflict", nil},
		{"idempotency conflict", errs.E(errs.IdempotencyConflict, "op", nil, cause), 409, "idempotency_conflict", nil},
		{"conflict", errs.E(errs.Conflict, "op", nil, cause), 409, "conflict", nil},
		{"rate limited", errRateLimited(), 429, "unavailable", map[string]string{"Retry-After": "1"}},
		{"overloaded", errs.E(errs.Unavailable, "op", map[string]string{"rule": ruleOverloaded}, nil), 503, "unavailable", map[string]string{"Retry-After": "1"}},
		{"unavailable", errs.E(errs.Unavailable, "op", nil, cause), 503, "unavailable", map[string]string{"Retry-After": ""}},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), 503, "unavailable", nil},
		{"canceled", fmt.Errorf("query: %w", context.Canceled), 503, "unavailable", nil},
		{"unknown kind", errs.E(errs.Kind("new_kind"), "op", nil, cause), 500, "internal", nil},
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

func TestEveryUnauthenticatedResponseIsTheSame(t *testing.T) {
	t.Parallel()
	var bodies []string
	for _, err := range []error{
		errs.E(errs.Unauthenticated, "httpapi.authenticate", nil, nil),
		errs.E(errs.Unauthenticated, "tenancy.AuthenticateToken", nil, errors.New("authentication failed: unknown_workspace")),
		errs.E(errs.Unauthenticated, "tenancy.AuthenticateIdentity", map[string]string{"x": "y"}, nil),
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
