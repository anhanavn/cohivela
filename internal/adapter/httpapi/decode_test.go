package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestDecodeJSONIsStrict(t *testing.T) {
	t.Parallel()
	type doc struct {
		Title string `json:"title"`
		N     int    `json:"n"`
	}
	big := `{"title":"` + strings.Repeat("a", maxBody) + `"}`
	tests := []struct {
		name, contentType, body string
		rule                    string // "" means it decodes
	}{
		{"ok", "application/json", `{"title":"t","n":2}`, ""},
		{"ok with charset", "application/json; charset=UTF-8", `{"title":"t"}`, ""},
		{"ok with whitespace after", "application/json", "{\"title\":\"t\"}\n  ", ""},
		{"no content type", "", `{"title":"t"}`, "content_type"},
		{"wrong content type", "text/plain", `{"title":"t"}`, "content_type"},
		{"json suffix is not json", "application/merge-patch+json", `{"title":"t"}`, "content_type"},
		{"other charset", "application/json; charset=latin1", `{"title":"t"}`, "content_type"},
		{"unknown field", "application/json", `{"title":"t","canary":1}`, "unknown_field"},
		{"trailing value", "application/json", `{"title":"t"}{"title":"u"}`, "trailing_data"},
		{"trailing garbage", "application/json", `{"title":"t"} x`, "trailing_data"},
		{"empty", "application/json", ``, "empty"},
		{"malformed", "application/json", `{"title":`, "malformed"},
		{"wrong type", "application/json", `{"n":"two"}`, "malformed"},
		{"too large", "application/json", big, "too_large"},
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
