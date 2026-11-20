package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// strictCase is a request body that encoding/json would take and the API
// refuses as malformed, and what it is.
type strictCase struct{ name, body string }

// strictMemberCases returns, for a valid request document whose member first has
// a string value, the bodies that break the strict reading of §9.4: a member
// name that repeats, one in another letter case than the field's, one that only
// repeats once an escape is read, and text that is not UTF-8. Every route's
// "decoded strictly" test adds them to its table.
func strictMemberCases(valid, first string) []strictCase {
	inner := strings.TrimSuffix(strings.TrimPrefix(valid, "{"), "}")
	upper := strings.ToUpper(first)
	title := strings.ToUpper(first[:1]) + first[1:]
	escaped := fmt.Sprintf(`\u%04x`, first[0]) + first[1:]
	return []strictCase{
		{"every member twice", `{` + inner + `,` + inner + `}`},
		{"a member twice with two values", `{"` + first + `":"a","` + first + `":"b"}`},
		{"a member twice, one spelt with an escape", `{"` + first + `":"a","` + escaped + `":"b"}`},
		{"a member in capitals", strings.Replace(valid, `"`+first+`":`, `"`+upper+`":`, 1)},
		{"a member with a capital first letter", strings.Replace(valid, `"`+first+`":`, `"`+title+`":`, 1)},
		{"a member and the same in capitals", `{"` + first + `":"a","` + upper + `":"b"}`},
		{"text that is not UTF-8", "{\"" + first + "\":\"x\xff\"}"},
		{"text cut in the middle of a character", "{\"" + first + "\":\"x\xe2\x82\"}"},
	}
}

func TestDecodeJSONIsStrict(t *testing.T) {
	t.Parallel()
	type doc struct {
		Title  string `json:"title"`
		N      int    `json:"n"`
		Chosen *struct {
			Key string `json:"key"`
		} `json:"chosen"`
		Items []struct {
			Key string `json:"key"`
		} `json:"items"`
	}
	big := `{"title":"` + strings.Repeat("a", maxBody) + `"}`
	tests := []struct {
		name, contentType, body string
		rule                    string // "" means it decodes
	}{
		{"ok", "application/json", `{"title":"t","n":2}`, ""},
		{"ok with charset", "application/json; charset=UTF-8", `{"title":"t"}`, ""},
		{"ok with whitespace after", "application/json", "{\"title\":\"t\"}\n  ", ""},
		{"ok with text that is not ASCII", "application/json", `{"title":"t","chosen":{"key":"é€😀"}}`, ""},
		{"ok with the same name in two objects", "application/json", `{"title":"t","chosen":{"key":"a"},"items":[{"key":"b"},{"key":"c"}]}`, ""},
		{"ok with an escape that is not a repeat", "application/json", `{"title":"t","n":1,"chosen":{"key":"a"}}`, ""},
		{"no content type", "", `{"title":"t"}`, "content_type"},
		{"wrong content type", "text/plain", `{"title":"t"}`, "content_type"},
		{"json suffix is not json", "application/merge-patch+json", `{"title":"t"}`, "content_type"},
		{"other charset", "application/json; charset=latin1", `{"title":"t"}`, "content_type"},
		{"unknown field", "application/json", `{"title":"t","canary":1}`, "malformed"},
		{"trailing value", "application/json", `{"title":"t"}{"title":"u"}`, "trailing_data"},
		{"trailing garbage", "application/json", `{"title":"t"} x`, "trailing_data"},
		{"empty", "application/json", ``, "empty"},
		{"malformed", "application/json", `{"title":`, "malformed"},
		{"wrong type", "application/json", `{"n":"two"}`, "malformed"},
		{"too large", "application/json", big, "too_large"},

		{"a member twice", "application/json", `{"title":"t","title":"u"}`, "malformed"},
		{"a member twice with equal values", "application/json", `{"title":"t","title":"t"}`, "malformed"},
		{"a number twice", "application/json", `{"n":1,"n":2}`, "malformed"},
		{"a member twice, one spelt with an escape", "application/json", `{"title":"t","title":"u"}`, "malformed"},
		{"a member in capitals", "application/json", `{"Title":"t"}`, "malformed"},
		{"a member in capitals and its own", "application/json", `{"title":"t","TITLE":"u"}`, "malformed"},
		{"a nested member twice", "application/json", `{"title":"t","chosen":{"key":"a","key":"b"}}`, "malformed"},
		{"a nested member in capitals", "application/json", `{"title":"t","chosen":{"KEY":"a"}}`, "malformed"},
		{"a member of a list twice", "application/json", `{"title":"t","items":[{"key":"a"},{"key":"a","key":"b"}]}`, "malformed"},
		{"a member of a list in capitals", "application/json", `{"title":"t","items":[{"key":"a"},{"Key":"b"}]}`, "malformed"},
		{"text that is not UTF-8", "application/json", "{\"title\":\"t\xff\"}", "malformed"},
		{"text cut in the middle of a character", "application/json", "{\"title\":\"t\xe2\x82\"}", "malformed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			if tt.contentType != "" {
				r.Header.Set("Content-Type", tt.contentType)
			}
			r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, maxBody)
			var d doc
			err := decodeJSON(r, &d)
			if tt.rule == "" {
				if err != nil || d.Title != "t" {
					t.Fatalf("decodeJSON = %v (%+v), want the document", err, d)
				}
				return
			}
			e, ok := errors.AsType[*errs.Error](err)
			if !ok || e.Kind != errs.Invalid || e.Detail["field"] != "body" || e.Detail["rule"] != tt.rule {
				t.Fatalf("decodeJSON = %v, want invalid field=body rule=%s", err, tt.rule)
			}
			if strings.Contains(e.Message(), "canary") {
				t.Errorf("message %q quotes the body", e.Message())
			}
		})
	}
}

// TestDecodeJSONLeavesAValidDocumentAsItIs: a body with none of the strict
// failures decodes to the value encoding/json gives, so the check refuses and
// never changes what it lets through. A number that does not fit a float64 stays
// legal where the field keeps the raw JSON.
func TestDecodeJSONLeavesAValidDocumentAsItIs(t *testing.T) {
	t.Parallel()
	type item struct {
		Key  string `json:"key"`
		Note *int   `json:"note"`
	}
	type doc struct {
		Title string          `json:"title"`
		N     *int            `json:"n"`
		Flag  bool            `json:"flag"`
		Item  *item           `json:"item"`
		Items []item          `json:"items"`
		Any   any             `json:"any"`
		Raw   json.RawMessage `json:"raw"`
	}
	body := `{"title":"é€😀 \u00e9","n":0,"flag":true,"item":{"key":"k","note":null},"items":[{"key":"a"},{"key":"b","note":3}],` +
		`"any":{"x":[1,{"y":2}]},"raw":{"a":[1e400]}}`
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	var got, want doc
	if err := decodeJSON(r, &got); err != nil {
		t.Fatalf("decodeJSON = %v, want the document", err)
	}
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decodeJSON = %+v, want %+v", got, want)
	}
}

// TestExactMembersChecksEveryKindOfNesting covers the types below the fields
// the request documents have today, so a document that gains a map, an embedded
// struct or a type that reads its own JSON stays checked as far as it can be.
func TestExactMembersChecksEveryKindOfNesting(t *testing.T) {
	t.Parallel()
	type inner struct {
		Name string `json:"name"`
	}
	type embedding struct {
		inner
		Own     string `json:"own"`
		Skipped string `json:"-"`
		hidden  string
		Plain   string
	}
	type shapes struct {
		Map    map[string]inner   `json:"map"`
		Lists  [][]inner          `json:"lists"`
		Array  [2]inner           `json:"array"`
		Any    any                `json:"any"`
		Raw    json.RawMessage    `json:"raw"`
		Tagged string             `json:"tagged,omitempty"`
		Deep   map[string][]inner `json:"deep"`
	}
	tests := []struct {
		name string
		typ  reflect.Type
		body string
		ok   bool
	}{
		{"an embedded field under its own name", reflect.TypeFor[embedding](), `{"name":"a","own":"b","Plain":"c"}`, true},
		{"an embedded field in capitals", reflect.TypeFor[embedding](), `{"NAME":"a"}`, false},
		{"a field that is not read", reflect.TypeFor[embedding](), `{"Skipped":"a"}`, false},
		{"a field that is not exported", reflect.TypeFor[embedding](), `{"hidden":"a"}`, false},
		{"a field with no tag under its Go name", reflect.TypeFor[embedding](), `{"Plain":"a"}`, true},
		{"a field with no tag in another case", reflect.TypeFor[embedding](), `{"plain":"a"}`, false},
		{"an option after the name", reflect.TypeFor[shapes](), `{"tagged":"a"}`, true},
		{"an option after the name, in capitals", reflect.TypeFor[shapes](), `{"Tagged":"a"}`, false},
		{"a map takes any name", reflect.TypeFor[shapes](), `{"map":{"A":{"name":"x"},"a":{"name":"y"}}}`, true},
		{"a map repeats a name", reflect.TypeFor[shapes](), `{"map":{"a":{"name":"x"},"a":{"name":"y"}}}`, false},
		{"a map value is checked", reflect.TypeFor[shapes](), `{"map":{"a":{"Name":"x"}}}`, false},
		{"a list of lists is checked", reflect.TypeFor[shapes](), `{"lists":[[{"name":"x"}],[{"Name":"x"}]]}`, false},
		{"an array is checked", reflect.TypeFor[shapes](), `{"array":[{"name":"x"},{"name":"y","name":"y"}]}`, false},
		{"a list under a map is checked", reflect.TypeFor[shapes](), `{"deep":{"a":[{"NAME":"x"}]}}`, false},
		{"an interface takes any name", reflect.TypeFor[shapes](), `{"any":{"A":1,"a":2,"b":[{"C":1}]}}`, true},
		{"an interface repeats a name", reflect.TypeFor[shapes](), `{"any":{"a":1,"b":{"c":1,"c":2}}}`, false},
		{"a type that reads its own JSON takes any name", reflect.TypeFor[shapes](), `{"raw":{"A":1,"a":2}}`, true},
		{"a type that reads its own JSON repeats a name", reflect.TypeFor[shapes](), `{"raw":{"a":1,"a":2}}`, false},
		{"no type: a repeat is refused", nil, `{"a":1,"a":2}`, false},
		{"no type: names are free", nil, `{"a":1,"A":2,"b":[{"B":1}]}`, true},
		{"a scalar", reflect.TypeFor[string](), `"x"`, true},
		{"a pointer is followed", reflect.TypeFor[*inner](), `{"Name":"x"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := exactMembers([]byte(tt.body), tt.typ); got != tt.ok {
				t.Errorf("exactMembers(%s) = %t, want %t", tt.body, got, tt.ok)
			}
		})
	}
}

// TestDecodeJSONBodyLimitIsExact: the body bound is 1 MiB of bytes, so a document
// of exactly that many bytes is read and one byte more is too_large, with the
// check on the member names reading what the bound lets through.
func TestDecodeJSONBodyLimitIsExact(t *testing.T) {
	t.Parallel()
	const frame = `{"title":""}`
	for _, tt := range []struct {
		name string
		size int
		rule string // "" means it decodes
	}{
		{"one byte under", maxBody - 1, ""},
		{"exactly the limit", maxBody, ""},
		{"one byte over", maxBody + 1, "too_large"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := `{"title":"` + strings.Repeat("a", tt.size-len(frame)) + `"}`
			if len(body) != tt.size {
				t.Fatalf("the body has %d bytes, want %d", len(body), tt.size)
			}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, maxBody)
			var d struct {
				Title string `json:"title"`
			}
			err := decodeJSON(r, &d)
			if tt.rule == "" {
				if err != nil || len(d.Title) != tt.size-len(frame) {
					t.Fatalf("decodeJSON = %v (%d bytes of title), want the document", err, len(d.Title))
				}
				return
			}
			if e, ok := errors.AsType[*errs.Error](err); !ok || e.Detail["field"] != "body" || e.Detail["rule"] != tt.rule {
				t.Errorf("decodeJSON = %v, want invalid field=body rule=%s", err, tt.rule)
			}
		})
	}
}

func TestDecodeJSONTooLargeAfterTheFirstValue(t *testing.T) {
	t.Parallel()
	body := `{"title":"t"}` + strings.Repeat(" ", maxBody)
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, maxBody)
	var d struct {
		Title string `json:"title"`
	}
	if e, ok := errors.AsType[*errs.Error](decodeJSON(r, &d)); !ok || e.Detail["rule"] != "too_large" {
		t.Errorf("decodeJSON = %v, want rule=too_large", e)
	}
}
