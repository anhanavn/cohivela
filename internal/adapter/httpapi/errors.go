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
	// ruleIssuerUnavailable is the 503 of an ID token that arrives while the
	// issuer's discovery has not succeeded (§9.3). It is also the failure_reason
	// logged for that request.
	ruleIssuerUnavailable = reasonIssuerUnavailable
	// ruleRecentLoginRequired is the rule of the 401 of a person whose ID token
	// verified but whose login is not recent enough for a step-up route (§9.3).
	// It is also the failure_reason logged for that request.
	ruleRecentLoginRequired = reasonRecentLoginRequired
)

// unauthenticatedDoc is the one body of every 401: the client learns nothing
// about which part of its credential or which slug was wrong (§9.4, ADR-0016).
var unauthenticatedDoc = wire.NewError(string(errs.Unauthenticated), "authentication failed", nil)

// internalDoc is the body of every 500: no kind of the error, no operation, no
// detail (§9.4).
var internalDoc = wire.NewError("internal", "unexpected error", nil)

// recentLoginDoc is the body of the one 401 that is not unauthenticatedDoc
// (§9.4). It is given only to a person who has authenticated, so it tells a
// stranger nothing, and it names no reason beyond the rule: not whether auth_time
// was missing, too old or too far ahead.
var recentLoginDoc = wire.NewError(string(errs.Unauthenticated), "recent login required",
	map[string]string{"rule": ruleRecentLoginRequired})

// errRecentLogin is the answer to a person on a step-up route whose auth_time is
// missing, older than COHIVELA_STEP_UP_MAX_AGE or too far in the future
// (requireStepUp). response maps this sentinel, and nothing else, to
// recentLoginDoc: another unauthenticated error that carries the same rule is
// still the one fixed 401.
var errRecentLogin = errs.E(errs.Unauthenticated, "httpapi.requireStepUp", map[string]string{"rule": ruleRecentLoginRequired}, nil)

// response maps an error to its HTTP status and cohivela.error.v1 document:
// the single mapping of architecture/09-server-mode.md §9.4. An error that is
// not an errs.Error is internal (500) unless the request deadline caused it, and
// so is an authInternalError whatever its kind.
// The document never carries the cause chain (GO-ERR-06), a 503 that is
// neither overloaded nor rate-limited carries no detail of the database
// (unavailableDoc), and every 401 is unauthenticatedDoc except errRecentLogin.
func response(err error) (int, wire.Error) {
	if _, ok := errors.AsType[authInternalError](err); ok {
		return http.StatusInternalServerError, internalDoc
	}
	var e *errs.Error
	if !errors.As(err, &e) {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return http.StatusServiceUnavailable, wire.NewError(string(errs.Unavailable), "request deadline exceeded", map[string]string{"rule": "deadline"})
		}
		return http.StatusInternalServerError, internalDoc
	}
	switch e.Kind {
	case errs.Invalid:
		return http.StatusBadRequest, wire.FromErr(e)
	case errs.Unauthenticated:
		if errors.Is(err, errRecentLogin) {
			return http.StatusUnauthorized, recentLoginDoc
		}
		return http.StatusUnauthorized, unauthenticatedDoc
	case errs.Forbidden:
		return http.StatusForbidden, wire.FromErr(e)
	case errs.NotFound:
		return http.StatusNotFound, wire.FromErr(e)
	case errs.RevisionConflict, errs.IdempotencyConflict, errs.Conflict:
		return http.StatusConflict, wire.FromErr(e)
	case errs.Unavailable:
		switch e.Detail["rule"] {
		case ruleRateLimited:
			return http.StatusTooManyRequests, wire.FromErr(e)
		case ruleOverloaded:
			return http.StatusServiceUnavailable, wire.FromErr(e)
		}
		return http.StatusServiceUnavailable, unavailableDoc(e)
	default:
		return http.StatusInternalServerError, internalDoc
	}
}

// errIssuerUnavailable is the answer to an ID token while discovery has not
// succeeded: a 503 whose body, like every 503 but the two above, shows its rule
// only (unavailableDoc), though the caller is not authenticated and the slug is
// not resolved yet (§9.4). It carries no cause: the issuer's address and the
// text of the failure stay out of every response and log line.
func errIssuerUnavailable() error {
	return errs.E(errs.Unavailable, "httpapi.authenticate", map[string]string{"rule": ruleIssuerUnavailable}, nil)
}

// unavailableDoc is the body of a 503 that has no meaning of its own for the
// client. Its details hold the rule at most (a fixed word such as
// schema_behind), never a SQLSTATE, constraint or any other key: the caller may
// be unauthenticated, and the database's state is the operator's business. The
// SQLSTATE goes to the log line instead (§9.4, §9.7).
func unavailableDoc(e *errs.Error) wire.Error {
	var details map[string]string
	if rule := e.Detail["rule"]; rule != "" {
		details = map[string]string{"rule": rule}
	}
	return wire.NewError(string(errs.Unavailable), "service unavailable", details)
}

// sqlStateOf returns the SQLSTATE in the Detail of err's errs.Error, or "" when
// there is none or the value is not a SQLSTATE (five characters of 0-9 and
// A-Z): only the 5-character SQLSTATE code reaches the log, never another text
// (GO-LOG-02).
func sqlStateOf(err error) string {
	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		return ""
	}
	code := e.Detail["sqlstate"]
	if len(code) != 5 {
		return ""
	}
	for i := range len(code) {
		if c := code[i]; (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return ""
		}
	}
	return code
}

// fail writes err as its status and document, with the headers §9.4 requires,
// and records the error kind, and for a 5xx the SQLSTATE, for the request's
// log line.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	status, doc := response(err)
	rec := recordOf(r.Context())
	rec.errKind = doc.Error.Code
	if status >= http.StatusInternalServerError {
		rec.sqlstate = sqlStateOf(err)
	}
	if status == http.StatusInternalServerError {
		rec.internal = err
		if wrapped, ok := errors.AsType[authInternalError](err); ok {
			rec.internal = wrapped.cause // the type of the wrapper says nothing; the log wants the cause's
		}
	}
	switch {
	case status == http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", "Bearer")
	case status == http.StatusTooManyRequests, doc.Error.Details["rule"] == ruleOverloaded:
		w.Header().Set("Retry-After", "1")
	}
	writeErrorJSON(w, status, doc)
}

// writeJSON writes the document v of a success as the response body, in the bytes
// the CLI's --json writes: a string keeps <, > and & as they are, where
// encoding/json's default would write them as \u003c and so on. So the body of a
// success is byte for byte the CLI's document (09 §9.4). Responses may hold
// workspace data, so no cache may keep them.
func writeJSON(w http.ResponseWriter, status int, v any) { writeDocument(w, status, v, false) }

// writeErrorJSON writes an error document with the escapes of encoding/json's
// default, which is how the CLI writes its own error document (cli.report), so
// the two stay byte for byte alike here as well.
func writeErrorJSON(w http.ResponseWriter, status int, doc wire.Error) {
	writeDocument(w, status, doc, true)
}

func writeDocument(w http.ResponseWriter, status int, v any, escapeHTML bool) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(escapeHTML)
	_ = enc.Encode(v) // the client went away; the status is already logged
}
