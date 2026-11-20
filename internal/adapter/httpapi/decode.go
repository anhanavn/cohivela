package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// maxBody is the largest request body the API reads (§9.7).
const maxBody = 1 << 20

// decodeJSON reads the request body into v strictly (§9.4): the media type
// must be application/json (UTF-8), the body valid UTF-8 and one JSON value
// with no unknown field, no member name that repeats inside one object, no
// member name in another letter case than the field's and nothing after it.
// Nothing is repaired or folded: encoding/json would replace invalid UTF-8 with
// U+FFFD, match "OUTCOME" to the field "outcome" and keep the last of two equal
// names, so a document a client signed or logged could mean something else to
// the server. Every failure is errs.Invalid with field=body and rule
// content_type, too_large, empty, trailing_data or malformed; the detail never
// quotes the body.
func decodeJSON(r *http.Request, v any) error {
	const op = "httpapi.decodeJSON"
	invalid := func(rule string, cause error) error {
		return errs.E(errs.Invalid, op, map[string]string{"field": "body", "rule": rule}, cause)
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return invalid("content_type", err)
	}
	if cs, ok := params["charset"]; ok && !strings.EqualFold(cs, "utf-8") {
		return invalid("content_type", nil)
	}
	// The middleware bounds the body at maxBody, so reading it whole is bounded.
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return invalid(decodeRule(err), err)
	}
	if !utf8.Valid(raw) {
		return invalid("malformed", nil)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid(decodeRule(err), err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return invalid("trailing_data", err)
	}
	// The body is now known to be one well-formed value that fits v.
	if !exactMembers(raw, reflect.TypeOf(v)) {
		return invalid("malformed", nil)
	}
	return nil
}

func decodeRule(err error) string {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return "too_large"
	}
	if errors.Is(err, io.EOF) {
		return "empty"
	}
	// Syntax errors, wrong types and unknown fields alike: encoding/json has
	// no typed error for an unknown field, and its message is not an API.
	return "malformed"
}

// exactMembers reports whether every object in the JSON value raw, which must
// be well formed, names each member once and, where raw is read into a value of
// type t, names it exactly as the field's JSON name. Below a type that has no
// fixed fields (a map, an interface, a type with its own UnmarshalJSON) only
// the repeated names are refused.
func exactMembers(raw []byte, t reflect.Type) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // no number is converted, so none can fail to convert
	return walkValue(dec, t)
}

// walkValue consumes the next value of dec and applies exactMembers to it; t is
// the type the value is read into, or nil when it is not known.
func walkValue(dec *json.Decoder, t reflect.Type) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return true // a string, number, boolean or null has no members
	}
	t = fieldsOf(t)
	switch delim {
	case '{':
		return walkObject(dec, t)
	case '[':
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for dec.More() {
			if !walkValue(dec, elem) {
				return false
			}
		}
		_, err := dec.Token() // the closing bracket
		return err == nil
	default:
		return false
	}
}

// walkObject consumes the members of an object whose opening brace was read.
func walkObject(dec *json.Decoder, t reflect.Type) bool {
	var fields map[string]reflect.Type
	var elem reflect.Type
	switch {
	case t == nil:
	case t.Kind() == reflect.Struct:
		fields = jsonFields(t)
	case t.Kind() == reflect.Map:
		elem = t.Elem()
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		name, ok := tok.(string)
		if err != nil || !ok || seen[name] {
			return false
		}
		seen[name] = true
		member := elem
		if fields != nil {
			if member, ok = fields[name]; !ok {
				return false // unknown, or a field's name in another letter case
			}
		}
		if !walkValue(dec, member) {
			return false
		}
	}
	_, err := dec.Token() // the closing brace
	return err == nil
}

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

// fieldsOf returns the type a value of t is read into after pointers are
// followed, or nil when t has no members to check: it is unknown or reads its
// own JSON.
func fieldsOf(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Implements(unmarshalerType) || reflect.PointerTo(t).Implements(unmarshalerType) {
		return nil
	}
	return t
}

// jsonFields maps the JSON name of every field of the struct type t, with the
// promoted fields of an embedded struct, to the field's type: the names
// encoding/json reads into it, but exact.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			if inner := fieldsOf(f.Type); inner != nil && inner.Kind() == reflect.Struct {
				maps.Copy(fields, jsonFields(inner))
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}
