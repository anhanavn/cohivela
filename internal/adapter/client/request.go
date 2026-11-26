package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Rules of an input the client refuses before it sends anything (09 §9.6).
const (
	ruleRequired         = "required"
	ruleUTF8             = "utf8_without_nul"
	ruleKeyFormat        = "printable_ascii_1_128"
	ruleKeySpace         = "leading_or_trailing_space"
	ruleTooLarge         = "too_large"
	ruleMalformedRequest = "malformed"
)

const idempotencyKeyHeader = "Idempotency-Key"

// segment is one part of the path below /v1/workspaces/{slug}. A segment with a
// field is an argument of the caller, named by the response field §9.4 gives its
// path parameter; the others are the fixed words of the route.
type segment struct{ value, field string }

func lit(value string) segment { return segment{value: value} }

func arg(field, value string) segment { return segment{value: value, field: field} }

// call is one route with everything the caller gave it.
type call struct {
	op     string // "client.<Method>", the operation of an error
	method string
	path   []segment
	query  url.Values // nil: no query
	keyed  bool       // the route takes an Idempotency-Key
	key    string
	body   any    // a request document, or nil for a route that takes none
	schema string // the schema of the response document
}

// newRequest checks what the caller gave in the order of the server's own checks
// (path arguments, key, body) and builds the request. Nothing is sent when it
// fails. A fault is errs.Invalid naming the request field and a rule, and the
// value is never echoed.
func (c *Client) newRequest(ctx context.Context, k call) (*http.Request, error) {
	var path strings.Builder
	path.WriteString("/v1/workspaces/")
	path.WriteString(escapeSegment(c.workspace))
	for _, s := range k.path {
		if s.field != "" {
			if s.value == "" {
				return nil, errs.InvalidField(k.op, s.field, ruleRequired)
			}
			if !utf8.ValidString(s.value) {
				return nil, errs.InvalidField(k.op, s.field, ruleUTF8)
			}
		}
		path.WriteByte('/')
		path.WriteString(escapeSegment(s.value))
	}
	if k.keyed {
		if err := checkKey(k.op, k.key); err != nil {
			return nil, err
		}
	}
	var body []byte
	if k.body != nil {
		var err error
		if body, err = encodeBody(k.op, k.body); err != nil {
			return nil, err
		}
	}

	target := c.base + path.String()
	if len(k.query) > 0 {
		target += "?" + k.query.Encode()
	}
	var reader io.Reader // stays a nil interface for a route without a document
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, k.method, target, reader)
	if err != nil {
		// The target is a validated base and escaped segments, so it parses; this
		// is not reachable, and it must not return the library's text, which quotes the URL.
		return nil, errs.InvalidField(k.op, "path", ruleMalformedRequest)
	}
	req.Header.Set("Authorization", "Bearer "+c.credential)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if k.keyed {
		req.Header.Set(idempotencyKeyHeader, k.key)
	}
	return req, nil
}

// escapeSegment writes s as one path segment. Every byte that could split or
// change the segment is percent-encoded, a "/" included, and so are "." and
// "..", which a server and a proxy would otherwise take for a step in the path:
// §9.4 calls such a path non-canonical and answers it with a 404 before it
// authenticates.
func escapeSegment(s string) string {
	switch s {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return url.PathEscape(s)
}

// checkKey refuses an Idempotency-Key the server could not read: 1 to 128
// printable ASCII characters, with no space at either end because an HTTP header
// value cannot carry one (09 §9.4, §9.6).
func checkKey(op, key string) error {
	if len(key) < 1 || len(key) > 128 {
		return errs.InvalidField(op, "idempotency_key", ruleKeyFormat)
	}
	for i := range len(key) {
		if key[i] < ' ' || key[i] > '~' {
			return errs.InvalidField(op, "idempotency_key", ruleKeyFormat)
		}
	}
	if key[0] == ' ' || key[len(key)-1] == ' ' {
		return errs.InvalidField(op, "idempotency_key", ruleKeySpace)
	}
	return nil
}

// encodeBody writes the request document as UTF-8 JSON, with no escape of "<",
// ">" or "&" and none of a non-ASCII character. Text that is not valid UTF-8 is
// refused first, because the encoder would replace it with U+FFFD and the server
// would store other text than the caller wrote.
func encodeBody(op string, doc any) ([]byte, error) {
	if field, bad := invalidUTF8(reflect.ValueOf(doc), ""); bad {
		return nil, errs.InvalidField(op, field, ruleUTF8)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		// The request documents hold text, numbers, lists and options, which always
		// encode; no library text is kept (GO-ERR-01).
		return nil, errs.InvalidField(op, "body", ruleMalformedRequest)
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(body) > maxRequestBody {
		return nil, errs.InvalidField(op, "body", ruleTooLarge)
	}
	return body, nil
}

// invalidUTF8 finds the first string of v, in the order of its fields, that is
// not valid UTF-8, and returns the name the request gives its field: the JSON
// names joined by dots, as the services name them ("chosen.key",
// "alternatives.rejection_reason", "checks.dependency_key"). The elements of a
// list share their list's prefix. Walking the document, rather than listing its
// fields, keeps a field added to adapter/wire from escaping the check.
func invalidUTF8(v reflect.Value, path string) (string, bool) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return "", false
		}
		return invalidUTF8(v.Elem(), path)
	case reflect.String:
		return path, !utf8.ValidString(v.String())
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if field, bad := invalidUTF8(v.Index(i), path); bad {
				return field, true
			}
		}
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			if path != "" {
				name = path + "." + name
			}
			if field, bad := invalidUTF8(v.Field(i), name); bad {
				return field, true
			}
		}
	}
	return "", false
}
