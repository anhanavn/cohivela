package tenancy

import (
	"encoding/hex"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/google/uuid"
)

// TestRequestHashGoldenVector fixes the request hash of add_principal
// (TEST-UNIT-04), computed with `shasum -a 256` over tag, newline and the
// literal JSON; HTML characters are not escaped.
func TestRequestHashGoldenVector(t *testing.T) {
	t.Parallel()
	got := hashing.Sum(tagAddPrincipal, addPrincipalRequest{Handle: "ci-bot", DisplayName: "CI <bot>", Kind: KindService})
	if want := "598bc8ad73b0f7e8239f0639d1a3f6374712e00fa285c4b38c8e5c9ce2cd713c"; hex.EncodeToString(got[:]) != want {
		t.Errorf("request hash = %x, want %s", got, want)
	}
}

// TestCredentialRequestHashGoldenVectors fixes the request hashes of the
// credential operations (TEST-UNIT-04), computed with Python's hashlib over
// tag, newline and the literal JSON.
func TestCredentialRequestHashGoldenVectors(t *testing.T) {
	t.Parallel()
	id := uuid.MustParse("01890000-0000-7000-8000-000000000001")
	for name, tt := range map[string]struct {
		got  [32]byte
		want string
	}{
		"link_identity":     {hashing.Sum(tagLinkIdentity, linkIdentityRequest{PrincipalID: id, Issuer: "https://i", Subject: "s"}), "faabb56a40bd68e144d16b5682e1d8e094d8743da67a94f7a417e30f5f735a33"},
		"issue_token":       {hashing.Sum(tagIssueToken, issueTokenRequest{PrincipalID: id, Label: "L", ExpiresInSeconds: 86400}), "b3a0f4e11b561d8cb098354cc4d5400aedfdd970b47d04eef647fda5faae600e"},
		"disable_principal": {hashing.Sum(tagDisablePrincip, disablePrincipalRequest{PrincipalID: id, Reason: "R"}), "41a2c71d4f621fafab1d81065f21a9b1167260dd386e1983cd81660ed042794d"},
	} {
		if hex.EncodeToString(tt.got[:]) != tt.want {
			t.Errorf("%s: request hash = %x, want %s", name, tt.got, tt.want)
		}
	}
}
