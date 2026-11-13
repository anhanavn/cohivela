package validity

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
)

// TestRequestHashGoldenVectors fixes the request hashes of this module's
// operations (TEST-UNIT-04), computed with `shasum -a 256` over the tag, a
// newline and the literal JSON.
func TestRequestHashGoldenVectors(t *testing.T) {
	t.Parallel()
	hash := hex.EncodeToString([]byte{0: 1, 31: 0})
	observed := time.Date(2025, 3, 1, 5, 0, 0, 123456000, time.UTC)
	tests := []struct {
		name string
		got  [32]byte
		want string
	}{
		{"declare", hashing.Sum(tagDeclare, declareRequest{SubjectKey: "s", DependencyKey: "d"}),
			"773fec19b6a623dd38a5bd9986d3e455c913179f5ba406d70a36ad6eac537099"},
		{"record without observed time", hashing.Sum(tagRecord, recordRequest{DependencyKey: "d", Label: "v1", ContentHash: hash, Source: SourceManual}),
			"243abc32149651875cb5137cc6fb790d3981f3b1608c4cb46dc3ef61f33f4be8"},
		{"record with observed time", hashing.Sum(tagRecord, recordRequest{DependencyKey: "d", Label: "v1", ContentHash: hash, ObservedAt: &observed, Source: SourceFixture}),
			"13de5e7e2b3ff1b198f58bd4551be5704b38eac5c93973aff8b0dcd4fab4b331"},
		{"validate", hashing.Sum(tagValidate, validateRequest{SubjectKey: "s", RevisionNo: 1, ContentHash: hash, Result: ResultSupported, Rationale: "é",
			Checked: []checkedRequest{{DependencyKey: "a", Seq: 1}, {DependencyKey: "b", Seq: 2}}}),
			"1cbb19cd1f8ae017a373ec8734f61a41785278903d4022baae9d9ab390d9f536"},
	}
	for _, tt := range tests {
		if hex.EncodeToString(tt.got[:]) != tt.want {
			t.Errorf("%s: request hash = %x, want %s", tt.name, tt.got, tt.want)
		}
	}
}

func validValidation() ValidateInput {
	return ValidateInput{SubjectKey: "storage:session", RevisionNo: 1, ContentHash: [32]byte{1}, Result: ResultSupported, Rationale: "R",
		Checked: []CheckedVersion{{DependencyKey: "contract:b", Seq: 2}, {DependencyKey: "contract:a", Seq: 1}}, IdempotencyKey: "k"}
}

func TestNormalizeValidateSortsChecks(t *testing.T) {
	t.Parallel()
	got, err := normalizeValidate("op", validValidation())
	if err != nil || got.Checked[0].DependencyKey != "contract:a" || got.Checked[1].DependencyKey != "contract:b" {
		t.Errorf("normalizeValidate = (%+v, %v), want checks sorted by key", got.Checked, err)
	}
}

func TestNormalizeValidateRejectsBadInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*ValidateInput)
		detail string
	}{
		{"malformed subject", func(in *ValidateInput) { in.SubjectKey = "Bad" }, "field=subject_key"},
		{"revision 0", func(in *ValidateInput) { in.RevisionNo = 0 }, "rule=min_1"},
		{"revision beyond int4", func(in *ValidateInput) { in.RevisionNo = math.MaxInt32 + 1 }, "rule=max_int32"},
		{"zero hash", func(in *ValidateInput) { in.ContentHash = [32]byte{} }, "field=content_hash"},
		{"unknown result", func(in *ValidateInput) { in.Result = "fine" }, "field=result"},
		{"empty rationale", func(in *ValidateInput) { in.Rationale = "" }, "field=rationale"},
		{"rationale over 8192 bytes", func(in *ValidateInput) { in.Rationale = strings.Repeat("é", 4096) + "a" }, "rule=max_bytes"},
		{"rationale with NUL", func(in *ValidateInput) { in.Rationale = "a\x00" }, "rule=utf8_without_nul"},
		{"malformed checked key", func(in *ValidateInput) { in.Checked[0].DependencyKey = "a b" }, "field=checked.dependency_key"},
		{"seq 0", func(in *ValidateInput) { in.Checked[0].Seq = 0 }, "field=checked.seq"},
		{"seq beyond int4", func(in *ValidateInput) { in.Checked[0].Seq = math.MaxInt32 + 1 }, "rule=max_int32"},
		{"duplicate key", func(in *ValidateInput) { in.Checked[1].DependencyKey = in.Checked[0].DependencyKey }, "rule=duplicate_dependency"},
		{"missing idempotency key", func(in *ValidateInput) { in.IdempotencyKey = "" }, "field=idempotency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validValidation()
			tt.change(&in)
			if _, err := normalizeValidate("op", in); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("error = %v, want invalid with %s", err, tt.detail)
			}
		})
	}
	long := validValidation()
	long.Checked[0].DependencyKey = strings.Repeat("k", 129)
	if _, err := normalizeValidate("op", long); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), "field=checked.dependency_key") {
		t.Errorf("checked key of 129 characters: %v, want invalid", err)
	}
	at := validValidation()
	at.Rationale, at.RevisionNo, at.Checked[0].Seq = strings.Repeat("é", 4096), math.MaxInt32, math.MaxInt32
	at.Checked[0].DependencyKey = strings.Repeat("k", 128)
	if _, err := normalizeValidate("op", at); err != nil {
		t.Errorf("at the limits: %v, want nil", err)
	}
}

func TestNormalizeRecord(t *testing.T) {
	t.Parallel()
	valid := func() RecordInput {
		return RecordInput{DependencyKey: "contract:a", Label: "v1", ContentHash: [32]byte{1}, IdempotencyKey: "k"}
	}
	got, err := normalizeRecord("op", valid())
	if err != nil || got.Source != SourceManual || got.ObservedAt != nil {
		t.Errorf("defaults = (%+v, %v), want manual source and no observed time", got, err)
	}
	local := time.Date(2025, 3, 1, 12, 0, 0, 999, time.FixedZone("ICT", 7*3600))
	in := valid()
	in.ObservedAt = &local
	if got, err := normalizeRecord("op", in); err != nil || got.ObservedAt.Location() != time.UTC || got.ObservedAt.Nanosecond() != 0 {
		t.Errorf("observed time = (%v, %v), want UTC truncated to microseconds", got.ObservedAt, err)
	}
	if local.Nanosecond() != 999 {
		t.Errorf("caller's time changed to %v", local)
	}
	at := valid()
	at.Label = strings.Repeat("é", MaxLabelChars)
	if _, err := normalizeRecord("op", at); err != nil {
		t.Errorf("label at the limit: %v, want nil", err)
	}
	at.DependencyKey = strings.Repeat("k", 128)
	if _, err := normalizeRecord("op", at); err != nil {
		t.Errorf("key of 128 characters: %v, want nil", err)
	}
	for name, change := range map[string]func(*RecordInput){
		"label past the limit":   func(in *RecordInput) { in.Label = strings.Repeat("é", MaxLabelChars+1) },
		"label with NUL":         func(in *RecordInput) { in.Label = "a\x00" },
		"label not UTF-8":        func(in *RecordInput) { in.Label = "\xff" },
		"key of 129 characters":  func(in *RecordInput) { in.DependencyKey = strings.Repeat("k", 129) },
		"declare key of 129 too": nil,
	} {
		if change == nil {
			err := checkDeclare("op", DeclareInput{SubjectKey: "s", DependencyKey: strings.Repeat("k", 129), IdempotencyKey: "k"})
			if errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), "field=dependency_key") {
				t.Errorf("%s: %v, want invalid", name, err)
			}
			if err := checkDeclare("op", DeclareInput{SubjectKey: "s", DependencyKey: strings.Repeat("k", 128), IdempotencyKey: "k"}); err != nil {
				t.Errorf("declare key of 128 characters: %v, want nil", err)
			}
			continue
		}
		in := valid()
		change(&in)
		if _, err := normalizeRecord("op", in); errs.KindOf(err) != errs.Invalid {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
}

func TestMatchDeclared(t *testing.T) {
	t.Parallel()
	decl := []declared{{Key: "a", LatestSeq: 2}, {Key: "b", LatestSeq: 1}}
	cv := func(pairs ...any) []CheckedVersion {
		var out []CheckedVersion
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, CheckedVersion{DependencyKey: pairs[i].(string), Seq: pairs[i+1].(int)})
		}
		return out
	}
	tests := []struct {
		name    string
		checked []CheckedVersion
		decl    []declared
		kind    errs.Kind
		detail  string
	}{
		{"exactly the declared set at the latest", cv("a", 2, "b", 1), decl, "", ""},
		{"nothing declared, nothing checked", nil, nil, "", ""},
		{"undeclared before stale", cv("a", 1, "c", 1), decl, errs.Invalid, "rule=not_declared"},
		{"missing", cv("a", 2), decl, errs.Invalid, "rule=declared_dependency_missing"},
		{"no version recorded", cv("a", 2, "b", 1), []declared{{Key: "a", LatestSeq: 2}, {Key: "b"}}, errs.Invalid, "rule=no_version_recorded"},
		{"stale", cv("a", 1, "b", 1), decl, errs.RevisionConflict, "checked_seq=1 latest_seq=2"},
		{"ahead", cv("a", 2, "b", 2), decl, errs.RevisionConflict, "rule=not_latest_version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := matchDeclared("op", tt.checked, tt.decl)
			if errs.KindOf(err) != tt.kind || (tt.detail != "" && !strings.Contains(err.Error(), tt.detail)) {
				t.Errorf("error = %v, want kind %q with %s", err, tt.kind, tt.detail)
			}
			if err != nil && (strings.Contains(err.Error(), "=a") || strings.Contains(err.Error(), "=b")) {
				t.Errorf("error = %v names a dependency key", err)
			}
		})
	}
}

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
		{"no declared dependency, no validation", intp(1), nil, nil, StateNotTracked, nil},
		{"no declared dependency, unsupported validation", intp(1), nil, val(ResultUnsupported), StateNotTracked, nil},
		{"no declared dependency, uncertain validation", intp(1), nil, val(ResultUncertain), StateNotTracked, nil},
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
		{"rule 1 before rule 2", item(1, intp(2), fpX), checked(2, 9), CloseRuleNewAcceptedRevision},
		{"rule 1 before rule 3", item(1, intp(2), fpY), nil, CloseRuleNewAcceptedRevision},
		{"rule 2 at the item's latest seq, whatever the result", item(2, intp(2), fpX), checked(2, 2), CloseRuleValidated},
		{"rule 2 above the item's latest seq, before rule 3", item(2, intp(2), fpY), checked(2, 3), CloseRuleValidated},
		{"not rule 2 below the item's latest seq", item(2, intp(2), fpX), checked(2, 1), ""},
		{"not rule 2 without a version on the item", item(2, nil, fpX), checked(2, 5), ""},
		{"not rule 2 for another dependency", Item{DependencyKey: "b", AcceptedRevisionNo: 2, LatestSeq: intp(1), Fingerprint: fpX}, checked(2, 5), ""},
		{"rule 3 when the fingerprint is gone", item(2, intp(2), fpY), checked(2, 1), CloseRuleFingerprintGone},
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
