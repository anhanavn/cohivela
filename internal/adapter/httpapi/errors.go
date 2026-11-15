package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Rules of errs.Unavailable that the HTTP API answers specially.
const (
	ruleRateLimited = "rate_limited" // 429 with Retry-After
	ruleOverloaded  = "overloaded"   // 503 with Retry-After: too many requests in flight
)

// unauthenticatedDoc is the one body of every 401: the client learns nothing
// about which part of its credential or which slug was wrong (§9.4, ADR-0016).
var unauthenticatedDoc = wire.NewError(string(errs.Unauthenticated), "authentication failed", nil)

// response maps an error to its HTTP status and cohivela.error.v1 document:
// the single mapping of architecture/09-server-mode.md §9.4. An error that is
// not an errs.Error is internal (500) unless the request deadline caused it.
// The document never carries the cause chain (GO-ERR-06).
func response(err error) (int, wire.Error) {
	var e *errs.Error
	if !errors.As(err, &e) {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return http.StatusServiceUnavailable, wire.NewError(string(errs.Unavailable), "request deadline exceeded", map[string]string{"rule": "deadline"})
		}
		return http.StatusInternalServerError, wire.NewError("internal", "unexpected error", nil)
	}
	switch e.Kind {
	case errs.Invalid:
		return http.StatusBadRequest, wire.FromErr(e)
	case errs.Unauthenticated:
		return http.StatusUnauthorized, unauthenticatedDoc
	case errs.Forbidden:
		return http.StatusForbidden, wire.FromErr(e)
	case errs.NotFound:
		return http.StatusNotFound, wire.FromErr(e)
	case errs.RevisionConflict, errs.IdempotencyConflict, errs.Conflict:
		return http.StatusConflict, wire.FromErr(e)
	case errs.Unavailable:
		if e.Detail["rule"] == ruleRateLimited {
			return http.StatusTooManyRequests, wire.FromErr(e)
		}
		return http.StatusServiceUnavailable, wire.FromErr(e)
	default:
		return http.StatusInternalServerError, wire.NewError("internal", "unexpected error", nil)
	}
}

// fail writes err as its status and document, with the headers §9.4 requires,
// and records the error kind for the request's log line.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	status, doc := response(err)
	rec := recordOf(r.Context())
	rec.errKind = doc.Error.Code
	if status == http.StatusInternalServerError {
		rec.internal = err
	}
	switch {
	case status == http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", "Bearer")
	case status == http.StatusTooManyRequests, doc.Error.Details["rule"] == ruleOverloaded:
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, status, doc)
}

// writeJSON writes v as the response body. Responses may hold workspace data,
// so no cache may keep them.
func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client went away; the status is already logged
}
