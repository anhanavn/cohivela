package httpapi

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The request plumbing the routes share. A handler reads its request in the
// order of 09 §9.4 ("Order of checks"), after authed has let it through: path
// parameters, then the query, then Idempotency-Key, then the body, then the
// handles. Each helper here is one of those steps, and returns an errs.Invalid
// that names a field and a rule and never echoes what the client sent
// (GO-ERR-06).

// idempotencyKeyHeader carries the key of an operation of 07 §7.4.
const idempotencyKeyHeader = "Idempotency-Key"

// pathUUID returns the path parameter name as a UUID, or errs.Invalid with
// field and rule uuid. Only the canonical form is a UUID here: 36 characters,
// 8-4-4-4-12 hexadecimal digits in lower case, which is the form uuid.UUID
// prints. The library also takes braces, a "urn:uuid:" prefix, no hyphens and
// upper-case digits, which would give one resource several paths.
func pathUUID(r *http.Request, name, field string) (uuid.UUID, error) {
	s := r.PathValue(name)
	if id, err := uuid.Parse(s); err == nil && id.String() == s {
		return id, nil
	}
	return uuid.Nil, errs.InvalidField("httpapi.pathUUID", field, "uuid")
}

// queryParams checks the query of a route against the parameters it lists and
// returns them. A parameter the route does not list is errs.Invalid with field
// query and rule unknown_parameter (the name is not echoed); one it lists that
// is given twice is invalid with its own name and rule repeated; a query that
// does not parse is invalid with rule malformed (09 §9.4).
func queryParams(r *http.Request, allowed ...string) (url.Values, error) {
	const op = "httpapi.queryParams"
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errs.InvalidField(op, "query", "malformed")
	}
	for name := range q {
		if !slices.Contains(allowed, name) {
			return nil, errs.InvalidField(op, "query", "unknown_parameter")
		}
	}
	for _, name := range allowed {
		if len(q[name]) > 1 {
			return nil, errs.InvalidField(op, name, "repeated")
		}
	}
	return q, nil
}

// idempotencyKey returns the one Idempotency-Key header of a route that takes a
// key. A missing header is errs.Invalid with field idempotency_key and rule
// required, and a repeated one rule repeated. The key's format is the
// service's check (09 §9.4).
func idempotencyKey(r *http.Request) (string, error) {
	const op = "httpapi.idempotencyKey"
	values := r.Header.Values(idempotencyKeyHeader)
	switch len(values) {
	case 0:
		return "", errs.InvalidField(op, "idempotency_key", "required")
	case 1:
		return values[0], nil
	default:
		return "", errs.InvalidField(op, "idempotency_key", "repeated")
	}
}

// requireNoBody refuses a body on a route that takes no document: any byte is
// errs.Invalid with field body and rule unexpected (09 §9.4). A body that cannot
// be read is malformed.
func requireNoBody(r *http.Request) error {
	const op = "httpapi.requireNoBody"
	var first [1]byte
	n, err := io.ReadFull(r.Body, first[:])
	switch {
	case n > 0:
		return errs.InvalidField(op, "body", "unexpected")
	case err != nil && !errors.Is(err, io.EOF):
		return errs.E(errs.Invalid, op, map[string]string{"field": "body", "rule": decodeRule(err)}, err)
	}
	return nil
}

// readKeyed reads the request of a route that lists no query parameter and
// takes an Idempotency-Key and a request document: the query, then the key, then
// the body into doc, the first failure being the one reported (09 §9.4).
func readKeyed(r *http.Request, doc any) (string, error) {
	if _, err := queryParams(r); err != nil {
		return "", err
	}
	key, err := idempotencyKey(r)
	if err != nil {
		return "", err
	}
	if err := decodeJSON(r, doc); err != nil {
		return "", err
	}
	return key, nil
}

// textField is a text field of a request document and its value.
type textField struct{ field, value string }

// requireText returns errs.Invalid with the first of fields whose value is
// empty, rule required. A required text field that is absent from the document
// and one that is empty are the same to the CLI, which takes both for a flag
// that was not given.
func requireText(op string, fields ...textField) error {
	for _, f := range fields {
		if f.value == "" {
			return errs.InvalidField(op, f.field, "required")
		}
	}
	return nil
}

// principalByHandle resolves the handle a request names in field to its
// principal through tenancy, as the CLI does (06 §6.1; 09 §9.4, step 4). The
// service reports the lookup under the field name handle; it is renamed to the
// document's own field, so that an error names a field the client sent.
func (a *api) principalByHandle(r *http.Request, actor tenancy.Actor, field, handle string) (tenancy.Principal, error) {
	p, err := a.svc.Tenancy.PrincipalByHandle(r.Context(), actor, handle)
	if err != nil {
		return tenancy.Principal{}, withField(err, field)
	}
	return p, nil
}

// withField returns err with the field "handle" of its errs.Error renamed to
// field. An error that is not an errs.Error, or that names no such field, is
// returned as it is. The kind, the operation, the other details and the cause
// stay.
func withField(err error, field string) error {
	return renameFields(err, map[string]string{"handle": field})
}

// renameFields returns err with the "field" detail of its errs.Error renamed as
// names says: from a field a service names to the field of the request document
// the client sent, so that an error speaks the one vocabulary of the request
// (09 §9.4). Only that detail changes; the kind, the operation, the other
// details, which hold identifiers and values, and the cause stay. An error that
// is not an errs.Error, or whose field names does not list, is returned as it is.
func renameFields(err error, names map[string]string) error {
	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		return err
	}
	field, ok := names[e.Detail["field"]]
	if !ok {
		return err
	}
	detail := maps.Clone(e.Detail)
	detail["field"] = field
	return errs.E(e.Kind, e.Op, detail, e.Err)
}
