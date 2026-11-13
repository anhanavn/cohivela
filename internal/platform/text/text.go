// Package text checks free-text input against the rules of
// architecture/07-cross-cutting.md §7.9: valid UTF-8 without NUL, short fields
// limited in characters and long fields in bytes. Every module validates its
// text through it, so a rule name means the same thing everywhere.
package text

import (
	"strings"
	"unicode/utf8"
)

// Rule names reported in errs.Error.Detail as "rule".
const (
	RuleRequired = "required"
	RuleEncoding = "utf8_without_nul"
	RuleMaxChars = "max_chars"
	RuleMaxBytes = "max_bytes"
)

// Chars returns the rule a required short field breaks, or "" when s is 1 to
// maxChars characters of valid UTF-8 without NUL.
func Chars(s string, maxChars int) string {
	if rule := base(s); rule != "" {
		return rule
	}
	if utf8.RuneCountInString(s) > maxChars {
		return RuleMaxChars
	}
	return ""
}

// Bytes returns the rule a required long field breaks, or "" when s is 1 to
// maxBytes bytes of valid UTF-8 without NUL.
func Bytes(s string, maxBytes int) string {
	if rule := base(s); rule != "" {
		return rule
	}
	if len(s) > maxBytes {
		return RuleMaxBytes
	}
	return ""
}

func base(s string) string {
	switch {
	case !utf8.ValidString(s) || strings.ContainsRune(s, 0):
		return RuleEncoding
	case s == "":
		return RuleRequired
	}
	return ""
}
