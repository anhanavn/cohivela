package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// wantInvalid asserts that err is an errs.Invalid with exactly the field and
// the rule, and that it does not carry what the client sent (GO-ERR-06).
func wantInvalidRequest(t *testing.T, name string, err error, field, rule string, sent ...string) {
	t.Helper()
	e, ok := errors.AsType[*errs.Error](err)
	if !ok || e.Kind != errs.Invalid || e.Detail["field"] != field || e.Detail["rule"] != rule || len(e.Detail) != 2 {
		t.Errorf("%s: error = %v, want invalid with field=%s rule=%s", name, err, field, rule)
		return
	}
	for _, s := range sent {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%s: the error echoes %q: %v", name, s, err)
		}
	}
}

func TestPathUUIDAcceptsOnlyTheCanonicalLowerCaseForm(t *testing.T) {
	t.Parallel()
	id := uuid.MustParse("0198a000-0000-7000-8000-00000000abcd")
	mux := http.NewServeMux()
	var got uuid.UUID
	var err error
	mux.HandleFunc("GET /t/{id}", func(_ http.ResponseWriter, r *http.Request) { got, err = pathUUID(r, "id", "token_id") })
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/t/"+id.String(), nil))
	if err != nil || got != id {
		t.Errorf("pathUUID(%q) = (%v, %v), want %v", id, got, err, id)
	}
	for name, s := range map[string]string{
		"upper case":   strings.ToUpper(id.String()),
		"mixed case":   id.String()[:30] + strings.ToUpper(id.String()[30:]),
		"no hyphens":   strings.ReplaceAll(id.String(), "-", ""),
		"braces":       "%7B" + id.String() + "%7D",
		"urn":          "urn:uuid:" + id.String(),
		"too short":    id.String()[:35],
		"too long":     id.String() + "0",
		"not hex":      strings.Replace(id.String(), "a", "g", 1),
		"a word":       "latest",
		"percent-code": "0198a000-0000-7000-8000-00000000abc%64", // decodes to a valid UUID: the segment is what is parsed
	} {
		got, err = uuid.Nil, nil
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/t/"+s, nil))
		if name == "percent-code" {
			if err != nil || got != id {
				t.Errorf("%s: pathUUID = (%v, %v), want the decoded segment to parse", name, got, err)
			}
			continue
		}
		wantInvalidRequest(t, name, err, "token_id", "uuid", s)
		if got != uuid.Nil {
			t.Errorf("%s: pathUUID = %v, want the nil UUID with the error", name, got)
		}
	}
}

func TestQueryParamsAcceptOnlyWhatTheRouteLists(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, query string
		allowed     []string
		field, rule string // "" means it is accepted
	}{
		{"no query, none listed", "", nil, "", ""},
		{"an empty query", "?", nil, "", ""},
		{"a parameter none is listed for", "?x=1", nil, "query", "unknown_parameter"},
		{"a parameter with no value", "?x", nil, "query", "unknown_parameter"},
		{"an empty name", "?=1", nil, "query", "unknown_parameter"},
		{"the same unknown parameter twice", "?x=1&x=2", nil, "query", "unknown_parameter"},
		{"a listed parameter", "?state=open", []string{"state"}, "", ""},
		{"a listed parameter with an empty value", "?state=", []string{"state"}, "", ""},
		{"a listed parameter is optional", "", []string{"state"}, "", ""},
		{"a listed parameter twice", "?state=open&state=resolved", []string{"state"}, "state", "repeated"},
		{"a listed one and an unlisted one", "?state=open&x=1", []string{"state"}, "query", "unknown_parameter"},
		{"names are case-sensitive", "?State=open", []string{"state"}, "query", "unknown_parameter"},
		{"an unlisted one is reported before a repeated one", "?state=1&state=2&x=1", []string{"state"}, "query", "unknown_parameter"},
		{"a bad escape", "?state=%zz", []string{"state"}, "query", "malformed"},
		{"a semicolon separator", "?state=open;x=1", []string{"state"}, "query", "malformed"},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "/x"+tt.query, nil)
		q, err := queryParams(r, tt.allowed...)
		if tt.rule == "" {
			if err != nil {
				t.Errorf("%s: queryParams = %v, want it accepted", tt.name, err)
			}
			continue
		}
		wantInvalidRequest(t, tt.name, err, tt.field, tt.rule, "canary-param")
		if q != nil {
			t.Errorf("%s: queryParams returned %v with the error", tt.name, q)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/x?state=open", nil)
	if q, err := queryParams(r, "state"); err != nil || q.Get("state") != "open" {
		t.Errorf("queryParams returned (%v, %v), want the listed value", q, err)
	}
	// The name of an unknown parameter is the client's text: it is never echoed.
	r = httptest.NewRequest(http.MethodGet, "/x?canary-param=1", nil)
	_, err := queryParams(r)
	wantInvalidRequest(t, "the name of an unknown parameter", err, "query", "unknown_parameter", "canary-param")
}

func TestIdempotencyKeyHeader(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	_, err := idempotencyKey(r)
	wantInvalidRequest(t, "no header", err, "idempotency_key", "required")

	r.Header.Add("Idempotency-Key", "k-1")
	if got, err := idempotencyKey(r); err != nil || got != "k-1" {
		t.Errorf("one header = (%q, %v), want k-1", got, err)
	}
	// The service checks the format, so an empty value reaches it as it is.
	r = httptest.NewRequest(http.MethodPost, "/x", nil)
	r.Header.Set("Idempotency-Key", "")
	if got, err := idempotencyKey(r); err != nil || got != "" {
		t.Errorf("an empty header = (%q, %v), want it passed on for the service to refuse", got, err)
	}

	r = httptest.NewRequest(http.MethodPost, "/x", nil)
	r.Header.Add("Idempotency-Key", "k-1")
	r.Header.Add("idempotency-key", "k-2")
	_, err = idempotencyKey(r)
	wantInvalidRequest(t, "two headers", err, "idempotency_key", "repeated", "k-1", "k-2")
}

func TestRequireNoBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body io.Reader
		rule string // "" means no body
	}{
		{"no body", nil, ""},
		{"an empty reader", strings.NewReader(""), ""},
		{"one byte", strings.NewReader("x"), "unexpected"},
		{"a newline", strings.NewReader("\n"), "unexpected"},
		{"an empty JSON object", strings.NewReader("{}"), "unexpected"},
		{"a reader that gives one byte at a time", iotest.OneByteReader(strings.NewReader("{}")), "unexpected"},
		{"a reader that fails", iotest.ErrReader(errors.New("canary-read-error")), "malformed"},
	}
	for _, tt := range tests {
		err := requireNoBody(httptest.NewRequest(http.MethodPost, "/x", tt.body))
		if tt.rule == "" {
			if err != nil {
				t.Errorf("%s: requireNoBody = %v, want nil", tt.name, err)
			}
			continue
		}
		wantInvalidRequest(t, tt.name, err, "body", tt.rule, "canary-read-error")
	}
}

func TestRequireTextNamesTheFirstEmptyField(t *testing.T) {
	t.Parallel()
	if err := requireText("op", textField{"a", "x"}, textField{"b", "y"}); err != nil {
		t.Errorf("requireText with every value = %v", err)
	}
	err := requireText("op", textField{"a", "x"}, textField{"b", ""}, textField{"c", ""})
	wantInvalidRequest(t, "the first empty value", err, "b", "required")
	if err := requireText("op"); err != nil {
		t.Errorf("requireText with no field = %v", err)
	}
}

func TestWithFieldRenamesOnlyTheHandleField(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	notFound := errs.E(errs.NotFound, "tenancy.PrincipalByHandle", map[string]string{"field": "handle", "rule": "no_such_principal"}, cause)
	got := withField(notFound, "holder")
	e, ok := errors.AsType[*errs.Error](got)
	if !ok || e.Kind != errs.NotFound || e.Op != "tenancy.PrincipalByHandle" || e.Detail["field"] != "holder" || e.Detail["rule"] != "no_such_principal" || !errors.Is(got, cause) {
		t.Errorf("withField = %v, want the same error with field holder and its cause", got)
	}
	if original, _ := errors.AsType[*errs.Error](notFound); original.Detail["field"] != "handle" {
		t.Errorf("withField changed the original error's details: %v", original.Detail)
	}
	for name, err := range map[string]error{
		"another field":      errs.InvalidField("op", "slug", "format"),
		"no detail":          errs.E(errs.Unavailable, "op", nil, cause),
		"not an errs.Error":  cause,
		"a nil detail field": errs.E(errs.Invalid, "op", map[string]string{"rule": "x"}, nil),
	} {
		if withField(err, "holder") != err {
			t.Errorf("%s: withField returned another error", name)
		}
	}
}

func TestRenameFieldsRenamesOnlyTheFieldDetailThatTheMapLists(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	names := map[string]string{"owner_id": "owner", "to": "state"}
	original := errs.E(errs.Invalid, "task.Create", map[string]string{"field": "owner_id", "rule": "human_principal_in_workspace", "to": "kept"}, cause)
	got := renameFields(original, names)
	e, ok := errors.AsType[*errs.Error](got)
	if !ok || e.Kind != errs.Invalid || e.Op != "task.Create" || e.Detail["field"] != "owner" || e.Detail["rule"] != "human_principal_in_workspace" ||
		e.Detail["to"] != "kept" || len(e.Detail) != 3 || !errors.Is(got, cause) {
		t.Errorf("renameFields = %v, want the same error with field owner and its other details and cause", got)
	}
	if o, _ := errors.AsType[*errs.Error](original); o.Detail["field"] != "owner_id" {
		t.Errorf("renameFields changed the original error's details: %v", o.Detail)
	}
	// A wrapped errs.Error is found as errors.As finds it.
	wrapped := fmt.Errorf("wrapped: %w", original)
	if e, _ := errors.AsType[*errs.Error](renameFields(wrapped, names)); e == nil || e.Detail["field"] != "owner" {
		t.Errorf("a wrapped error was not renamed: %v", e)
	}
	for name, err := range map[string]error{
		"a field the map does not list": errs.InvalidField("op", "title", "max_chars"),
		"no detail":                     errs.E(errs.Unavailable, "op", nil, cause),
		"not an errs.Error":             cause,
		"no field in the detail":        errs.E(errs.Invalid, "op", map[string]string{"rule": "x"}, nil),
		"a value that is a listed name": errs.E(errs.Invalid, "op", map[string]string{"rule": "owner_id"}, nil),
	} {
		if renameFields(err, names) != err {
			t.Errorf("%s: renameFields returned another error", name)
		}
	}
}
