// Package errs defines the domain error kinds that every service returns.
//
// Adapters map a kind to a transport error (exit code, HTTP status, MCP tool
// error) without parsing messages; see architecture/06-interfaces.md §6.4.
package errs

import (
	"errors"
	"maps"
	"slices"
	"strings"
)

// Kind classifies a domain error. The values are the codes printed by the CLI
// and returned in JSON, so they never change once released.
type Kind string

// The error kinds of architecture/06-interfaces.md §6.4.
const (
	Invalid             Kind = "invalid"
	NotFound            Kind = "not_found"
	Forbidden           Kind = "forbidden"
	RevisionConflict    Kind = "revision_conflict"
	IdempotencyConflict Kind = "idempotency_conflict"
	Conflict            Kind = "conflict"
	Unavailable         Kind = "unavailable"
	// Unauthenticated: no valid credential for the workspace, or a step-up
	// operation without a recent login (ADR-0016). Never says which case.
	Unauthenticated Kind = "unauthenticated"
)

// Error is a domain error: one kind, the operation that failed, identifiers or
// conflicting values in Detail, and an optional cause.
//
// Detail holds validated identifiers and values only, never content such as
// titles or reasons and never raw caller input, so that an error can be shown
// or logged without leaking content. For a rejected input, Detail names the
// field and the rule it broke instead of echoing the value.
type Error struct {
	Kind   Kind
	Op     string
	Detail map[string]string
	Err    error
}

// E builds an *Error. op has the form "<package>.<Method>".
func E(kind Kind, op string, detail map[string]string, cause error) error {
	return &Error{Kind: kind, Op: op, Detail: detail, Err: cause}
}

// InvalidField reports a rejected input by field and rule, never echoing the
// value, which may be arbitrary caller text (GO-ERR-06).
func InvalidField(op, field, rule string) error {
	return E(Invalid, op, map[string]string{"field": field, "rule": rule}, nil)
}

// Error returns "op: kind (key=value ...)" with keys in sorted order.
//
// The cause is deliberately left out: a database error can carry SQL text or
// values, and the edge prints this string. The cause stays reachable through
// errors.Unwrap for retry detection and debugging.
func (e *Error) Error() string {
	return e.Op + ": " + string(e.Kind) + e.details()
}

// Message returns "op (key=value ...)", what the edge prints after the kind
// (architecture/06-interfaces.md §6.1).
func (e *Error) Message() string {
	return e.Op + e.details()
}

// details renders " (key=value ...)" with keys in sorted order, or "".
func (e *Error) details() string {
	if len(e.Detail) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(e.Detail))
	for _, k := range slices.Sorted(maps.Keys(e.Detail)) {
		pairs = append(pairs, k+"="+e.Detail[k])
	}
	return " (" + strings.Join(pairs, " ") + ")"
}

// Unwrap returns the cause, so errors.Is and errors.As see through an *Error.
func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the kind of the first *Error in err's chain, or "" when the
// chain has none. Adapters treat "" as an unexpected failure.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}
