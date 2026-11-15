package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// maxBody is the largest request body the API reads (§9.7).
const maxBody = 1 << 20

// decodeJSON reads the request body into v strictly (§9.4): the media type
// must be application/json (UTF-8), the body one JSON value with no unknown
// field and nothing after it. Every failure is errs.Invalid with field=body
// and rule content_type, too_large, empty, trailing_data or malformed;
// the detail never quotes the body.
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
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid(decodeRule(err), err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return invalid("too_large", err)
		}
		return invalid("trailing_data", err)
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
