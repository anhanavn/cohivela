package validity

import (
	"encoding/hex"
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
