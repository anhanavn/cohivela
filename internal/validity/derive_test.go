package validity

import (
	"encoding/hex"
	"fmt"
	"testing"
)

// TestFingerprintGoldenVectors fixes the change fingerprint (TEST-UNIT-04),
// computed with Python's hashlib over the §7.5 byte layout, independently of Go.
func TestFingerprintGoldenVectors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		validated, latest [32]byte
		want              string
	}{
		{[32]byte{1}, [32]byte{2}, "c2abeceee0a4e142433988757af4b6993c92fe6a693376f135e179f5db62dea4"},
		{[32]byte{}, [32]byte{}, "93bf52e07aea9bf2edfe75651bfe602d008c1cff4778f7d2d5364eb65d027155"}, // not checked, no version
	}
	for _, tt := range tests {
		got := FingerprintOf("contract:reserve-ip", tt.validated, tt.latest)
		if hex.EncodeToString(got[:]) != tt.want {
			t.Errorf("fingerprint(%x, %x) = %x, want %s", tt.validated[:1], tt.latest[:1], got, tt.want)
		}
	}
	if FingerprintOf("a", [32]byte{1}, [32]byte{2}) == FingerprintOf("a", [32]byte{2}, [32]byte{1}) {
		t.Error("swapping validated and latest gives the same fingerprint")
	}
}

func intp(n int) *int { return &n }

func fp(f Fingerprint) string {
	s := func(p *int) string {
		if p == nil {
			return "-"
		}
		return fmt.Sprint(*p)
	}
	return fmt.Sprintf("%s %s→%s", f.DependencyKey, s(f.ValidatedSeq), s(f.LatestSeq))
}

// TestDeriveCoversEveryRowOfTheValidityTable has one case per row of the
// §3.4 table, in its order (TEST-UNIT-03).
func TestDeriveCoversEveryRowOfTheValidityTable(t *testing.T) {
	t.Parallel()
	h := func(b byte) [32]byte { return [32]byte{b} }
	a1, b1 := LatestVersion{"a", 1, h(1)}, LatestVersion{"b", 1, h(5)}
	checks := []Check{{"a", 1, h(1)}, {"b", 1, h(5)}}
	val := func(r Result, c ...Check) *Validation { return &Validation{RevisionNo: 1, Result: r, Checks: c} }
	tests := []struct {
		name   string
		accept *int
		latest []LatestVersion
		last   *Validation
		want   State
		fps    []string
	}{
		{"no accepted revision", nil, []LatestVersion{a1}, nil, StateNotApplicable, nil},
		{"no declared dependency, even with a validation", intp(1), nil, val(ResultSupported), StateNotTracked, nil},
		{"no validation of the accepted revision", intp(1), []LatestVersion{a1}, nil, StateUnknown, nil},
		{"latest validation unsupported", intp(1), []LatestVersion{a1, {"b", 2, h(6)}}, val(ResultUnsupported, checks...), StateInvalidated, nil},
		{"latest validation uncertain", intp(1), []LatestVersion{a1, {"b", 2, h(6)}}, val(ResultUncertain, checks...), StateUncertain, nil},
		{"supported, every latest hash checked", intp(1), []LatestVersion{a1, b1}, val(ResultSupported, checks...), StateCurrent, nil},
		{"supported, reverted to the checked hash under a new seq", intp(1), []LatestVersion{a1, {"b", 3, h(5)}}, val(ResultSupported, checks...), StateCurrent, nil},
		{"supported, a latest hash differs", intp(1), []LatestVersion{a1, {"b", 2, h(6)}}, val(ResultSupported, checks...), StateNeedsRevalidation, []string{"b 1→2"}},
		{"supported, declared later without a version", intp(1), []LatestVersion{a1, b1, {"c", 0, [32]byte{}}}, val(ResultSupported, checks...),
			StateNeedsRevalidation, []string{"c -→-"}},
		{"supported, declared later with a version", intp(1), []LatestVersion{a1, b1, {"c", 4, h(9)}}, val(ResultSupported, checks...),
			StateNeedsRevalidation, []string{"c -→4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Derive(tt.accept, tt.latest, tt.last)
			var fps []string
			for _, f := range got.Fingerprints {
				fps = append(fps, fp(f))
			}
			if got.State != tt.want || fmt.Sprint(fps) != fmt.Sprint(tt.fps) || got.LastValidation != tt.last {
				t.Errorf("Derive = %s %v (last %p), want %s %v (last %p)", got.State, fps, got.LastValidation, tt.want, tt.fps, tt.last)
			}
		})
	}
	// The fingerprint names what was compared.
	got := Derive(intp(1), []LatestVersion{{"b", 2, h(6)}}, val(ResultSupported, Check{"b", 1, h(5)}))
	if f := got.Fingerprints[0]; f.Hash != FingerprintOf("b", h(5), h(6)) {
		t.Errorf("fingerprint = %x, want FingerprintOf(b, checked, latest)", f.Hash)
	}
}

// TestCloseRuleForAppliesTheRulesInOrder covers each closing rule, its
// boundaries and their precedence (§3.4).
func TestCloseRuleForAppliesTheRulesInOrder(t *testing.T) {
	t.Parallel()
	fpX, fpY := [32]byte{7}, [32]byte{8}
	item := func(rev int, latest *int, f [32]byte) Item {
		return Item{DependencyKey: "a", AcceptedRevisionNo: rev, LatestSeq: latest, Fingerprint: f}
	}
	checked := func(rev, seq int) *Validation {
		return &Validation{RevisionNo: rev, Result: ResultUnsupported, Checks: []Check{{DependencyKey: "a", Seq: seq}}}
	}
	current := map[[32]byte]bool{fpX: true}
	tests := []struct {
		name string
		item Item
		last *Validation
		want CloseRule
	}{
		{"rule 1 before rule 2", item(1, intp(2), fpX), checked(2, 9), RuleNewAcceptedRevision},
		{"rule 1 before rule 3", item(1, intp(2), fpY), nil, RuleNewAcceptedRevision},
		{"rule 2 at the item's latest seq, whatever the result", item(2, intp(2), fpX), checked(2, 2), RuleValidated},
		{"rule 2 above the item's latest seq, before rule 3", item(2, intp(2), fpY), checked(2, 3), RuleValidated},
		{"not rule 2 below the item's latest seq", item(2, intp(2), fpX), checked(2, 1), ""},
		{"not rule 2 without a version on the item", item(2, nil, fpX), checked(2, 5), ""},
		{"not rule 2 for another dependency", Item{DependencyKey: "b", AcceptedRevisionNo: 2, LatestSeq: intp(1), Fingerprint: fpX}, checked(2, 5), ""},
		{"rule 3 when the fingerprint is gone", item(2, intp(2), fpY), checked(2, 1), RuleFingerprintGone},
		{"stays open", item(2, intp(2), fpX), nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := CloseRuleFor(tt.item, 2, tt.last, current); got != tt.want {
				t.Errorf("CloseRuleFor = %q, want %q", got, tt.want)
			}
		})
	}
}
