package wire

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// jsonNames returns the JSON names of the fields of the struct type t, in
// declaration order. A field whose type is a struct, or a pointer to one or a
// list of them, is followed by the names of its own fields, written with the
// field's name and a dot in front: "chosen" and then "chosen.key". The names come
// from the types, so a field that is written with omitempty, or that the marshaled
// value of a test leaves out, is still listed.
func jsonNames(t reflect.Type, prefix string) []string {
	var names []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			name = "(" + f.Name + ")" // a field with no JSON name is itself a finding
		}
		names = append(names, prefix+name)
		elem := f.Type
		for elem.Kind() == reflect.Pointer || elem.Kind() == reflect.Slice {
			elem = elem.Elem()
		}
		if elem.Kind() == reflect.Struct {
			names = append(names, jsonNames(elem, prefix+name+".")...)
		}
	}
	return names
}

// TestRequestDocumentsHaveExactlyTheFieldsOfTheDesign pins the names of the fields
// of every request document of 09 §9.4, nested shapes included. The HTTP adapter
// decodes a request strictly, so a field it knows is a field a client may send:
// a field added to a type that a request shares with a response (Option,
// Alternative, Reference) would become a request field without anyone choosing
// it, and this test fails then. The lists are the route table of 09 §9.4.
func TestRequestDocumentsHaveExactlyTheFieldsOfTheDesign(t *testing.T) {
	t.Parallel()
	tests := []struct {
		doc  any
		want []string
	}{
		{AddPrincipalRequest{}, []string{"handle", "kind", "display_name"}},
		{DisablePrincipalRequest{}, []string{"reason"}},
		{LinkIdentityRequest{}, []string{"issuer", "subject"}},
		{IssueTokenRequest{}, []string{"holder", "label", "expires_in"}},
		{CreateTaskRequest{}, []string{"title", "objective", "owner", "kind", "assignee"}},
		{TransitionTaskRequest{}, []string{"state", "expected_revision", "reason"}},
		{AddTaskSubjectRequest{}, []string{"subject_key"}},
		{ProposeRevisionRequest{}, []string{
			"title", "context",
			"chosen", "chosen.key", "chosen.summary", "chosen.rationale",
			"alternatives", "alternatives.key", "alternatives.summary", "alternatives.rejection_reason",
			"references", "references.label", "references.url",
			"expected_latest_revision", "owner", "reconsiders", "what_changed",
		}},
		{DecideRevisionRequest{}, []string{"outcome", "content_hash", "reason"}},
		{DeclareDependencyRequest{}, []string{"dependency_key"}},
		{RecordVersionRequest{}, []string{"label", "content_hash", "observed_at", "source"}},
		{ValidateRequest{}, []string{
			"revision_no", "content_hash", "result",
			"checks", "checks.dependency_key", "checks.seq",
			"rationale",
		}},
		{CheckRequest{}, []string{"dependency_key", "seq"}},

		// The shapes a request shares with a response document, on their own: they
		// are the nested shapes of the proposal above, and a field of the response
		// that is not in the request must not be added to them.
		{Option{}, []string{"key", "summary", "rationale"}},
		{Alternative{}, []string{"key", "summary", "rejection_reason"}},
		{Reference{}, []string{"label", "url"}},
	}
	for _, tt := range tests {
		typ := reflect.TypeOf(tt.doc)
		t.Run(typ.Name(), func(t *testing.T) {
			t.Parallel()
			if got := jsonNames(typ, ""); !slices.Equal(got, tt.want) {
				t.Errorf("%s has the JSON fields %v, want %v", typ.Name(), got, tt.want)
			}
		})
	}
	// The check of a validation names a dependency and the sequence checked and
	// nothing else; the content hash of the response's Check is not part of it.
	if _, ok := reflect.TypeFor[CheckRequest]().FieldByName("ContentHash"); ok {
		t.Error("CheckRequest has a content hash: the response's Check has one, a request's does not")
	}
}

// TestRequestDocumentsEncodeWithTheNamesOfTheDesign marshals every request
// document with each field set, and with each left out, to pin what a field that
// is left out becomes: a pointer is a null, so that a missing field differs from
// a zero one, and a list is a null (09 §9.4, ADR-0018).
func TestRequestDocumentsEncodeWithTheNamesOfTheDesign(t *testing.T) {
	t.Parallel()
	revision, seq, at, expiresIn, kind, expected, rev64 := 1, 2, "2026-03-04T05:06:07Z", "90d", "research", 3, int64(4)
	tests := []struct {
		name string
		doc  any
		want string
	}{
		{"add a principal", AddPrincipalRequest{Handle: "ada", Kind: "human", DisplayName: "Ada"}, `{"handle":"ada","kind":"human","display_name":"Ada"}`},
		{"add a principal, with nothing left in", AddPrincipalRequest{}, `{"handle":"","kind":"","display_name":""}`},
		{"disable", DisablePrincipalRequest{Reason: "left"}, `{"reason":"left"}`},
		{"link", LinkIdentityRequest{Issuer: "https://idp.example.com", Subject: "sub-1"}, `{"issuer":"https://idp.example.com","subject":"sub-1"}`},
		{"issue a token", IssueTokenRequest{Holder: "bot", Label: "ci", ExpiresIn: &expiresIn}, `{"holder":"bot","label":"ci","expires_in":"90d"}`},
		{"issue a token, with no lifetime", IssueTokenRequest{Holder: "bot", Label: "ci"}, `{"holder":"bot","label":"ci","expires_in":null}`},
		{"create a task", CreateTaskRequest{Title: "t", Objective: "o", Owner: "ada", Kind: &kind, Assignee: "bot"},
			`{"title":"t","objective":"o","owner":"ada","kind":"research","assignee":"bot"}`},
		{"create a task, with no kind", CreateTaskRequest{Title: "t", Objective: "o", Owner: "ada"},
			`{"title":"t","objective":"o","owner":"ada","kind":null,"assignee":""}`},
		{"move a task", TransitionTaskRequest{State: "ready", ExpectedRevision: &rev64, Reason: "why"}, `{"state":"ready","expected_revision":4,"reason":"why"}`},
		{"move a task, with nothing left in", TransitionTaskRequest{}, `{"state":"","expected_revision":null,"reason":""}`},
		{"add a subject", AddTaskSubjectRequest{SubjectKey: "a/b"}, `{"subject_key":"a/b"}`},
		{"propose", ProposeRevisionRequest{
			Title: "t", Context: "c", Chosen: &Option{Key: "redis", Summary: "s", Rationale: "r"},
			Alternatives:           []Alternative{{Key: "memcached", Summary: "m: no persistence", RejectionReason: "why"}},
			References:             []Reference{{Label: "bench", URL: "https://example.com"}},
			ExpectedLatestRevision: &expected, Owner: "ada", Reconsiders: true, WhatChanged: "faster"},
			`{"title":"t","context":"c","chosen":{"key":"redis","summary":"s","rationale":"r"},` +
				`"alternatives":[{"key":"memcached","summary":"m: no persistence","rejection_reason":"why"}],` +
				`"references":[{"label":"bench","url":"https://example.com"}],` +
				`"expected_latest_revision":3,"owner":"ada","reconsiders":true,"what_changed":"faster"}`},
		{"propose, with nothing left in", ProposeRevisionRequest{},
			`{"title":"","context":"","chosen":null,"alternatives":null,"references":null,"expected_latest_revision":null,"owner":"","reconsiders":false,"what_changed":""}`},
		{"decide", DecideRevisionRequest{Outcome: "reject", ContentHash: "ab", Reason: "no"}, `{"outcome":"reject","content_hash":"ab","reason":"no"}`},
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
