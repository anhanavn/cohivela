package tenancy

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Formats and limits of architecture/07-cross-cutting.md §7.9; the migration
// checks mirror them.
var (
	slugFormat   = regexp.MustCompile(`^[a-z0-9-]{3,64}$`)
	handleFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// MaxNameChars limits workspace names and principal display names.
const MaxNameChars = 200

// textRule returns the rule a short text field breaks, or "" when it is valid:
// 1 to maxChars characters of valid UTF-8 without NUL.
func textRule(s string, maxChars int) string {
	switch {
	case !utf8.ValidString(s) || strings.ContainsRune(s, 0):
		return "utf8_without_nul"
	case s == "":
		return "required"
	case utf8.RuneCountInString(s) > maxChars:
		return "max_chars"
	}
	return ""
}

// invalidField reports a rejected input by field and rule, never echoing the
// value (GO-ERR-06).
func invalidField(op, field, rule string) error {
	return errs.E(errs.Invalid, op, map[string]string{"field": field, "rule": rule}, nil)
}

func checkSlug(op, slug string) error {
	if !slugFormat.MatchString(slug) {
		return invalidField(op, "slug", "format")
	}
	return nil
}

func checkHandle(op, handle string) error {
	if !handleFormat.MatchString(handle) {
		return invalidField(op, "handle", "format")
	}
	return nil
}

func checkName(op, field, name string) error {
	if rule := textRule(name, MaxNameChars); rule != "" {
		return invalidField(op, field, rule)
	}
	return nil
}
