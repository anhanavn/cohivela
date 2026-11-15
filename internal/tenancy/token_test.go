package tenancy

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestTokenGoldenVectors fixes the token spelling and its stored hash
// (TEST-UNIT-04), computed with Python's base64 and hashlib, independently of Go.
func TestTokenGoldenVectors(t *testing.T) {
	t.Parallel()
	var secret [32]byte
	for i := range secret {
		secret[i] = byte(i)
	}
	id := uuid.MustParse("01890000-0000-7000-8000-000000000001")
	const want = "chv_ageqaaaaabyabaaaaaaaaaaaae_aaaqeayeaudaocajbifqydiob4ibceqtcqkrmfyydenbwha5dypq"
	if got := FormatToken(id, secret); got != want {
		t.Errorf("FormatToken = %s, want %s", got, want)
	}
	if h := TokenHash(secret); hex.EncodeToString(h[:]) != "6afb22cee5a94c88f79ea5e10bcc8e7a79c8a7c404f9d819e09b7274b3906c53" {
		t.Errorf("TokenHash = %x", h)
	}
	gotID, gotSecret, ok := ParseToken(want)
	if !ok || gotID != id || gotSecret != secret {
		t.Errorf("ParseToken(%s) = (%s, %x, %t), want the parts back", want, gotID, gotSecret, ok)
	}
}

func TestParseTokenIsStrict(t *testing.T) {
	t.Parallel()
	good := FormatToken(uuid.MustParse("01890000-0000-7000-8000-000000000001"), [32]byte{7})
	for name, s := range map[string]string{
		"empty":             "",
		"no prefix":         strings.TrimPrefix(good, "chv_"),
		"other prefix":      "chx_" + strings.TrimPrefix(good, "chv_"),
		"upper case":        strings.ToUpper(good),
		"padding":           good + "====",
		"missing secret":    good[:strings.LastIndex(good, "_")],
		"short secret":      good[:len(good)-2],
		"trailing garbage":  good + "a",
		"extra part":        good + "_x",
		"space":             " " + good,
		"upper-case id":     "chv_" + strings.ToUpper(good[4:30]) + good[30:],
		"upper-case secret": good[:31] + strings.ToUpper(good[31:]),
	} {
		if _, _, ok := ParseToken(s); ok {
			t.Errorf("%s: ParseToken(%q) accepted", name, s)
		}
	}
}
