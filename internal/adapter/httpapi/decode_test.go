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
		{"an escaped lone high surrogate", "{\"" + first + "\":\"x\\ud800\"}"},
		{"an escaped lone low surrogate", "{\"" + first + "\":\"x\\udc00\"}"},
		{"an escaped reversed pair", "{\"" + first + "\":\"x\\ude00\\ud83d\"}"},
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
		Extra map[string]string `json:"extra"`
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

		// A surrogate written as an escape is ASCII, so it is valid UTF-8, and
		// encoding/json would turn each half that has no partner into U+FFFD.
		{"a lone high surrogate", "application/json", `{"title":"t\ud800"}`, "malformed"},
		{"a lone high surrogate before text", "application/json", `{"title":"\ud83dx"}`, "malformed"},
		{"a lone high surrogate before an escape", "application/json", `{"title":"\ud83d\n"}`, "malformed"},
		{"a lone high surrogate at the end of the string", "application/json", `{"title":"\udbff"}`, "malformed"},
		{"a lone low surrogate", "application/json", `{"title":"t\udc00"}`, "malformed"},
		{"a lone low surrogate in upper case", "application/json", `{"title":"t\uDFFF"}`, "malformed"},
		{"a high surrogate before a character escape that is not a low one", "application/json", `{"title":"\ud83d\u0041"}`, "malformed"},
		{"a high surrogate before another high one", "application/json", `{"title":"\ud83d\ud83d\ude00"}`, "malformed"},
		{"a high surrogate before a low one beyond the range", "application/json", `{"title":"\ud83d\ue000"}`, "malformed"},
		{"a reversed pair", "application/json", `{"title":"\ude00\ud83d"}`, "malformed"},
		{"a pair with a lone half after it", "application/json", `{"title":"\ud83d\ude00\ude00"}`, "malformed"},
		{"a pair cut by a character", "application/json", `{"title":"\ud83d\ude00\ud83dx"}`, "malformed"},
		{"a lone surrogate in a member name", "application/json", `{"title":"t","extra":{"k\ud800":"v"}}`, "malformed"},
		{"a lone low surrogate in a member name", "application/json", `{"title":"t","extra":{"k\udc00":"v"}}`, "malformed"},
		{"a lone surrogate in a nested value", "application/json", `{"title":"t","chosen":{"key":"\udc00"}}`, "malformed"},
		{"a lone surrogate in a value of a list", "application/json", `{"title":"t","items":[{"key":"a"},{"key":"b\ud800"}]}`, "malformed"},
		{"a lone surrogate after a string that holds an escaped quote", "application/json", `{"title":"a\"b","extra":{"k":"\ud800"}}`, "malformed"},
		{"a lone surrogate after an escaped backslash and a pair", "application/json", `{"title":"\\\ud83d\ude00\udc00"}`, "malformed"},

		// A high surrogate followed by two bytes that are not the \u of an escape and
		// then by the four digits of a low surrogate as plain text: the digits are not
		// an escape, so the high half has no partner. The raw literals are exactly the
		// JSON bytes: an escaped backslash, \n, and an x where the backslash of \u
		// belongs.
		{"a high surrogate before an escaped backslash and the digits of a low one", "application/json", `{"title":"\ud83d\\dc00"}`, "malformed"},
		{"a high surrogate before a newline escape and the digits of a low one", "application/json", `{"title":"\ud83d\ndc00"}`, "malformed"},
		{"a high surrogate before text that ends like an escape of a low one", "application/json", `{"title":"\ud83dxudc00"}`, "malformed"},
		{"a high surrogate before a fake escape in a member name", "application/json", `{"title":"t","extra":{"k\ud83d\\dc00":"v"}}`, "malformed"},
		{"a high surrogate before a newline escape and the digits of a low one in a member name", "application/json", `{"title":"t","extra":{"k\ud83d\ndc00":"v"}}`, "malformed"},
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

// TestDecodeJSONReadsEscapedSurrogatePairs: a character beyond the Basic
// Multilingual Plane written as a high and a low surrogate escape, in either
// case of the digits, is accepted and decoded to the character, in a value and in
// a member name; what only looks like a surrogate is text.
func TestDecodeJSONReadsEscapedSurrogatePairs(t *testing.T) {
	t.Parallel()
	type doc struct {
		Title string            `json:"title"`
		Extra map[string]string `json:"extra"`
	}
	tests := []struct {
		name, body string
		title      string
		extra      map[string]string
	}{
		{"a pair", `{"title":"\ud83d\ude00"}`, "😀", nil},
		{"a pair in upper case", `{"title":"\uD83D\uDE00"}`, "😀", nil},
		{"a pair in mixed case", `{"title":"\uD83d\uDe00"}`, "😀", nil},
		{"a pair between text and escapes", `{"title":"a\n\ud83d\ude00\t\u00e9"}`, "a\n😀\té", nil},
		{"two pairs in a row", `{"title":"\ud83d\ude00\ud83d\ude01"}`, "😀😁", nil},
		{"the first and the last pair", `{"title":"\ud800\udc00\udbff\udfff"}`, "\U00010000\U0010ffff", nil},
		{"a pair in a member name", `{"extra":{"k\ud83d\ude00":"v"}}`, "", map[string]string{"k😀": "v"}},
		{"a pair in a value of a map", `{"extra":{"k":"\ud83d\ude00"}}`, "", map[string]string{"k": "😀"}},
		{"the code units next to the surrogates", `{"title":"\ud7ff\ue000"}`, "\ud7ff\ue000", nil},
		{"an escaped backslash is no escape", `{"title":"\\ud800"}`, `\ud800`, nil},
		{"an escaped backslash before a pair", `{"title":"\\\ud83d\ude00"}`, `\😀`, nil},
		{"text that only looks like an escape", `{"title":"ud800 \\u d800"}`, `ud800 \u d800`, nil},
		{"a character written as it is", `{"title":"😀"}`, "😀", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			var d doc
			if err := decodeJSON(r, &d); err != nil {
				t.Fatalf("decodeJSON = %v, want the document", err)
			}
			if d.Title != tt.title || !reflect.DeepEqual(d.Extra, tt.extra) {
				t.Errorf("decoded %+v, want title %q and extra %v", d, tt.title, tt.extra)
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
