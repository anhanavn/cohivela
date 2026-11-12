package tenancy

import (
	"encoding/hex"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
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
