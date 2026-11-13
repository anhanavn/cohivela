package tenancy

import (
	"regexp"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/text"
)

// Formats and limits of architecture/07-cross-cutting.md §7.9; the migration
// checks mirror them.
var (
	slugFormat   = regexp.MustCompile(`^[a-z0-9-]{3,64}$`)
	handleFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// MaxNameChars limits workspace names and principal display names.
const MaxNameChars = 200

func checkSlug(op, slug string) error {
	if !slugFormat.MatchString(slug) {
		return errs.InvalidField(op, "slug", "format")
	}
	return nil
}

func checkHandle(op, handle string) error {
	if !handleFormat.MatchString(handle) {
		return errs.InvalidField(op, "handle", "format")
	}
	return nil
}

func checkName(op, field, name string) error {
	if rule := text.Chars(name, MaxNameChars); rule != "" {
		return errs.InvalidField(op, field, rule)
	}
	return nil
}

// firstErr returns the first non-nil error, so input checks report one field
// in the order they are listed.
func firstErr(list ...error) error {
	for _, err := range list {
		if err != nil {
			return err
		}
	}
	return nil
}
