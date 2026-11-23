package tenancy

import (
	"errors"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestKindValid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind Kind
		want bool
	}{
		{name: "human is valid", kind: KindHuman, want: true},
		{name: "agent is valid", kind: KindAgent, want: true},
		{name: "service is valid", kind: KindService, want: true},
		{name: "empty kind is invalid", kind: "", want: false},
		{name: "capitalized kind is invalid", kind: "Human", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.kind.Valid(); got != tt.want {
				t.Errorf("Kind(%q).Valid() = %v, want %v", tt.kind, got, tt.want)
			}
		})
	}
}

// TestCheckIssuer is the one rule for an identity's issuer (09 §9.3): "https://"
// and then printable ASCII (0x21 to 0x7E), 1 to 2,048 characters. It runs with no
// database, so it also holds the line where the CHECK of migration 00012 is more
// lenient than the service.
func TestCheckIssuer(t *testing.T) {
	t.Parallel()
	const (
		host   = "https://idp.example.com"
		canary = "canary-issuer-5"
	)
	type issuerCase struct {
		name   string
		issuer string
		rule   string // "" means accepted
	}
	tests := []issuerCase{
		{"host only", host, ""},
		{"trailing slash is kept", host + "/", ""},
		{"port and path", "https://idp.example.com:8443/realms/team-a", ""},
		{"IPv6 literal", "https://[2001:db8::1]:8443/", ""},
		{"query and fragment characters are the adapter's to refuse", host + "/?a=b#c", ""},
		{"every printable ASCII character", host + "/!\"#$%&'()*+,-./0:;<=>?@AZ[\\]^_`az{|}~", ""},
		{"exactly 2,048 characters", host + strings.Repeat("a", 2048-len(host)), ""},
		{"empty", "", "required"},
		{"2,049 characters", host + strings.Repeat("a", 2049-len(host)), "max_chars"},
		{"over 2,048 multi-byte characters", "https://" + strings.Repeat("é", 2041), "max_chars"},
		{"exactly 2,048 multi-byte characters", "https://" + strings.Repeat("é", 2040), "https_url"},
		{"NUL", host + "/" + canary + "\x00", "utf8_without_nul"},
		{"invalid UTF-8", host + "/" + canary + "\xff", "utf8_without_nul"},
		{"plain http", "http://idp.example.com/" + canary, "https_url"},
		{"upper-case scheme", "HTTPS://idp.example.com/" + canary, "https_url"},
		{"no scheme", "idp.example.com/" + canary, "https_url"},
		{"nothing after the scheme", "https://", "https_url"},
		{"a space right after the scheme", "https:// " + canary, "https_url"},
	}
	// Each of these is refused anywhere in the value: the ASCII whitespace the
	// service once let through (a vertical tab), the Unicode spaces and line
	// separators that are not whitespace to a regular expression of ASCII
	// classes, DEL and other control characters, and any non-ASCII character.
	for _, c := range []struct{ name, char string }{
		{"tab", "\t"}, {"newline", "\n"}, {"vertical tab", "\v"}, {"form feed", "\f"}, {"carriage return", "\r"},
		{"space", " "}, {"NEL", "\u0085"}, {"non-breaking space", " "}, {"line separator", " "},
		{"paragraph separator", " "}, {"ideographic space", "　"}, {"zero-width space", "​"},
		{"DEL", "\x7f"}, {"ESC", "\x1b"}, {"accented letter", "é"}, {"CJK character", "日"}, {"emoji", "\U0001F600"},
	} {
		tests = append(tests,
			issuerCase{c.name + " in the host", "https://idp" + c.char + ".example.com/" + canary, "https_url"},
			issuerCase{c.name + " in the path", host + "/a" + c.char + "b/" + canary, "https_url"},
			issuerCase{c.name + " at the end", host + "/" + canary + c.char, "https_url"})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkIssuer("tenancy.Test", "issuer", tt.issuer)
			if tt.rule == "" {
				if err != nil {
					t.Errorf("checkIssuer(%q) = %v, want nil", tt.issuer, err)
				}
				return
			}
			e, ok := errors.AsType[*errs.Error](err)
			if !ok || e.Kind != errs.Invalid || e.Detail["field"] != "issuer" || e.Detail["rule"] != tt.rule {
				t.Fatalf("checkIssuer(%q) = %v, want invalid field=issuer rule=%s", tt.issuer, err, tt.rule)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q repeats the value", err)
			}
		})
	}
}
