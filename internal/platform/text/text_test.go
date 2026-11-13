package text

import (
	"strings"
	"testing"
)

func TestCharsAndBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		check func(string, int) string
		in    string
		max   int
		want  string
	}{
		{"chars at the limit", Chars, strings.Repeat("é", 3), 3, ""},
		{"chars over the limit", Chars, strings.Repeat("é", 4), 3, RuleMaxChars},
		{"bytes at the limit", Bytes, strings.Repeat("é", 2), 4, ""},
		{"bytes over the limit", Bytes, strings.Repeat("é", 2) + "a", 4, RuleMaxBytes},
		{"empty", Chars, "", 3, RuleRequired},
		{"NUL", Bytes, "a\x00", 4, RuleEncoding},
		{"invalid UTF-8", Chars, "\xff", 3, RuleEncoding},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.check(tt.in, tt.max); got != tt.want {
				t.Errorf("rule = %q, want %q", got, tt.want)
			}
		})
	}
}
