package decision

import (
	"encoding/hex"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/tenancy"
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

// TestDecideRequestHashGoldenVector fixes the request hash of decision.decide
// (TEST-UNIT-04), computed with `shasum -a 256` over the tag, a newline and
// the literal JSON: the content hash as lowercase hex, the reason as UTF-8.
func TestDecideRequestHashGoldenVector(t *testing.T) {
	t.Parallel()
	got := hashing.Sum(tagDecide, decideRequest{SubjectKey: "s", RevisionNo: 1,
		ContentHash: hex.EncodeToString([]byte{31: 1}), Outcome: OutcomeReject, Reason: "No \u00e9"})
	if want := "a5838173d2d269816430e3bd698f02c062ef02e6d617dc7b9086c5eb36128619"; hex.EncodeToString(got[:]) != want {
		t.Errorf("request hash = %x, want %s", got, want)
	}
}

// TestAuthorKindInvertsProposedVia checks both directions for every kind
// and channel, and that an unknown channel is not labeled (TEST-UNIT-01).
func TestAuthorKindInvertsProposedVia(t *testing.T) {
	t.Parallel()
	for _, k := range []tenancy.Kind{tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService} {
		if got, ok := AuthorKind(proposedVia(k)); !ok || got != k {
			t.Errorf("AuthorKind(proposedVia(%s)) = (%s, %t), want (%s, true)", k, got, ok, k)
		}
	}
	for _, v := range []ProposedVia{ProposedViaHuman, ProposedViaAgent, ProposedViaImport} {
		if k, ok := AuthorKind(v); !ok || proposedVia(k) != v {
			t.Errorf("proposedVia(AuthorKind(%s)) = %s, want %s", v, proposedVia(k), v)
		}
	}
	if k, ok := AuthorKind("email"); ok || k != "" {
		t.Errorf("AuthorKind(email) = (%s, %t), want (\"\", false)", k, ok)
	}
}
