package decision

import (
	"encoding/hex"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
)

// TestProposeRequestHashGoldenVector fixes the request hash of
// decision.propose (TEST-UNIT-04), computed with `shasum -a 256` over the tag,
// a newline and the literal JSON.
func TestProposeRequestHashGoldenVector(t *testing.T) {
	t.Parallel()
	owner := uuid.MustParse("01890000-0000-7000-8000-000000000002")
	rev := Revision{Title: "T", Context: "C", Chosen: Option{Key: "k", Summary: "S", Rationale: "R"}}
	got := hashing.Sum(tagPropose, proposeRequest{SubjectKey: "s", OwnerID: &owner, Content: contentOf("s", rev)})
	if want := "45f66f303d3fc8f352091e700aa69a178f7c41fe671c9ee667604e9267597f5c"; hex.EncodeToString(got[:]) != want {
		t.Errorf("request hash = %x, want %s", got, want)
	}
}
