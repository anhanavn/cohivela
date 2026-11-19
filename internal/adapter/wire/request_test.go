package wire

import (
	"encoding/json"
	"testing"
)

// TestValidityRequestDocumentsHaveTheFieldNamesOfTheDesign pins the names of the
// request documents of the validity routes, which are the names of the response
// documents (09 §9.4, ADR-0018), and what a field that is left out becomes: a pointer
// is a null, so that a missing field differs from a zero one, and a list is a null.
func TestValidityRequestDocumentsHaveTheFieldNamesOfTheDesign(t *testing.T) {
	t.Parallel()
	revision, seq, at := 1, 2, "2026-03-04T05:06:07Z"
	tests := []struct {
		name string
		doc  any
		want string
	}{
		{"declare", DeclareDependencyRequest{DependencyKey: "contract:x"}, `{"dependency_key":"contract:x"}`},
		{"record", RecordVersionRequest{Label: "v1", ContentHash: "ab", ObservedAt: &at, Source: "fixture"},
			`{"label":"v1","content_hash":"ab","observed_at":"2026-03-04T05:06:07Z","source":"fixture"}`},
		{"record, with no time", RecordVersionRequest{Label: "v1", ContentHash: "ab"}, `{"label":"v1","content_hash":"ab","observed_at":null,"source":""}`},
		{"validate", ValidateRequest{RevisionNo: &revision, ContentHash: "ab", Result: "supported", Rationale: "why",
			Checks: []CheckRequest{{DependencyKey: "contract:x", Seq: &seq}}},
			`{"revision_no":1,"content_hash":"ab","result":"supported","checks":[{"dependency_key":"contract:x","seq":2}],"rationale":"why"}`},
		{"validate, with nothing left in", ValidateRequest{Checks: []CheckRequest{{}}},
			`{"revision_no":null,"content_hash":"","result":"","checks":[{"dependency_key":"","seq":null}],"rationale":""}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := json.Marshal(tt.doc)
			if err != nil || string(got) != tt.want {
				t.Errorf("document = %s (%v), want %s", got, err, tt.want)
			}
		})
	}
}
