package wire

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestParseHash(t *testing.T) {
	t.Parallel()
	lower := strings.Repeat("ab", 32)
	for _, in := range []string{lower, strings.ToUpper(lower)} {
		if h, err := ParseHash("op", "hash", in); err != nil || h[0] != 0xab || h[31] != 0xab {
			t.Errorf("ParseHash(%q) = (%x, %v), want 32 bytes of 0xab", in, h, err)
		}
	}
	for name, in := range map[string]string{
		"empty":     "",
		"too short": "abcd",
		"too long":  lower + "ab",
		"not hex":   strings.Repeat("zz", 32),
		"odd":       lower[:63],
	} {
		_, err := ParseHash("op.name", "content_hash", in)
		e, ok := errors.AsType[*errs.Error](err)
		if !ok || e.Kind != errs.Invalid || e.Op != "op.name" || e.Detail["field"] != "content_hash" || e.Detail["rule"] != "hex_sha256" {
			t.Errorf("%s: ParseHash = %v, want invalid with op op.name, field content_hash and rule hex_sha256", name, err)
		}
		if in != "" && strings.Contains(err.Error(), in) {
			t.Errorf("%s: the error echoes the input: %v", name, err)
		}
	}
}

func TestParseLifetime(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{
		"1d": 24 * time.Hour, "90d": 90 * 24 * time.Hour, "365d": 365 * 24 * time.Hour,
		"720h": 720 * time.Hour, "36h30m": 36*time.Hour + 30*time.Minute,
		// The unit is wire's; the bounds of a Go duration are the service's.
		"1s": time.Second, "-1h": -time.Hour, "0s": 0,
	} {
		if got, err := ParseLifetime("op", in); err != nil || got != want {
			t.Errorf("ParseLifetime(%q) = (%v, %v), want %v", in, got, err, want)
		}
	}
	for in, rule := range map[string]string{
		"366d": "max_365_days", "9223372036854775807d": "max_365_days",
		"0d": "days_or_duration", "-1d": "days_or_duration", "d": "days_or_duration", "1.5d": "days_or_duration",
		"": "days_or_duration", "soon": "days_or_duration", "90": "days_or_duration", "99999999999999999999d": "days_or_duration",
	} {
		_, err := ParseLifetime("httpapi.issueToken", in)
		e, ok := errors.AsType[*errs.Error](err)
		if !ok || e.Kind != errs.Invalid || e.Op != "httpapi.issueToken" || e.Detail["field"] != "expires_in" || e.Detail["rule"] != rule {
			t.Errorf("ParseLifetime(%q) = %v, want invalid with op httpapi.issueToken, field expires_in and rule %s", in, err, rule)
		}
	}
}
