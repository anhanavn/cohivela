package decision

import (
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// TestNormalizeOptionKeyV1 pins option-key.v1 (TEST-UNIT-04): changing it
// changes which proposals count as re-proposals.
func TestNormalizeOptionKeyV1(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want OptionKey
		ok   bool
	}{
		{"redis", "redis", true},
		{"Redis Cluster", "redis-cluster", true},
		{"  --Postgres_16!! ", "postgres-16", true},
		{"a.b/c:d", "a-b-c-d", true},
		{"Kỳ lân", "k-l-n", true}, // non-ASCII letters are separators
		{strings.Repeat("a", 64), OptionKey(strings.Repeat("a", 64)), true},
		{strings.Repeat("a", 65), "", false},
		{"---", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, ok := NormalizeOptionKey(tt.in)
			if got != tt.want || ok != tt.ok {
				t.Errorf("NormalizeOptionKey(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func sampleRevision() Revision {
	return Revision{
		Title: "Session store ✓", Context: "Need <shared> sessions\u2028across nodes",
		Chosen: Option{Key: "redis", Summary: "Use Redis", Rationale: "Fast & simple"},
		Alternatives: []Alternative{
			{Key: "postgres", Summary: "Use PostgreSQL", RejectionReason: "Load"},
			{Key: "memcached", Summary: "Dùng Memcached", RejectionReason: "Không bền vững"},
		},
		References: []Reference{{Label: "Bench", URL: "https://example.com/b?x=1&y=2"}},
		// Not hashed: author, time, revision number, how it was proposed.
		RevisionNo: 7, AuthorID: uuid.MustParse("01890000-0000-7000-8000-000000000001"), ProposedVia: ProposedViaAgent,
	}
}

// TestContentHashGoldenVector fixes the revision content hash, computed with
// `shasum -a 256` over the tag, a newline and the literal JSON (TEST-UNIT-04).
// The input has HTML characters, non-ASCII text, U+2028 (escaped by
// encoding/json) and a two-element list.
func TestContentHashGoldenVector(t *testing.T) {
	t.Parallel()
	got := ContentHash("storage:session-store", sampleRevision())
	if want := "cb37519122fa5590d7326c633fdc6327b9ab8696028f062fe51147cf74d13755"; hex.EncodeToString(got[:]) != want {
		t.Errorf("ContentHash = %x, want %s", got, want)
	}
}

func TestContentHashCoversContentOnly(t *testing.T) {
	t.Parallel()
	base := ContentHash("s", sampleRevision())
	same := sampleRevision()
	same.RevisionNo, same.AuthorID, same.ProposedVia = 1, uuid.Nil, ProposedViaHuman
	if ContentHash("s", same) != base {
		t.Error("author, revision number or proposed_via changed the hash")
	}
	changes := map[string]func(*Revision){
		"title":             func(r *Revision) { r.Title += "!" },
		"alternative":       func(r *Revision) { r.Alternatives[0].RejectionReason += "!" },
		"alternative order": func(r *Revision) { r.Alternatives[0], r.Alternatives[1] = r.Alternatives[1], r.Alternatives[0] },
		"reference":         func(r *Revision) { r.References = nil },
		"reconsiders":       func(r *Revision) { r.Reconsiders, r.WhatChanged = true, "x" },
	}
	for name, change := range changes {
		r := sampleRevision()
		change(&r)
		if ContentHash("s", r) == base {
			t.Errorf("changing %s kept the hash", name)
		}
	}
	if ContentHash("t", sampleRevision()) == base {
		t.Error("changing the subject kept the hash")
	}
}

func TestStatusOf(t *testing.T) {
	t.Parallel()
	decisions := map[int]Outcome{1: OutcomeAccept, 2: OutcomeReject, 4: OutcomeAccept}
	tests := []struct {
		rev  int
		want Status
	}{
		{1, StatusSuperseded}, {2, StatusRejected}, {3, StatusBypassed}, {4, StatusAccepted}, {5, StatusProposed},
	}
	for _, tt := range tests {
		if got := StatusOf(tt.rev, 5, decisions); got != tt.want {
			t.Errorf("StatusOf(%d) = %s, want %s", tt.rev, got, tt.want)
		}
	}
	if got := StatusOf(1, 1, nil); got != StatusProposed {
		t.Errorf("StatusOf(only revision) = %s, want proposed", got)
	}
}

func TestRejectedOptionsUseTheMostRecentVerdict(t *testing.T) {
	t.Parallel()
	got := RejectedOptions([]DecidedRevision{
		{RevisionNo: 1, Chosen: "redis", Alternatives: []OptionKey{"postgres", "memcached"}, Outcome: OutcomeAccept},
		{RevisionNo: 2, Chosen: "postgres", Outcome: OutcomeAccept}, // reconsidered and accepted: no longer rejected
		{RevisionNo: 3, Chosen: "dynamo", Outcome: OutcomeReject},   // rejected as the chosen option
		{RevisionNo: 4, Chosen: "redis", Alternatives: []OptionKey{"sqlite"}, Outcome: OutcomeReject},
		// A reject gives its alternatives no verdict: memcached stays rejected by revision 1, not reset.
		{RevisionNo: 5, Chosen: "valkey", Alternatives: []OptionKey{"memcached"}, Outcome: OutcomeReject},
	})
	want := map[OptionKey]Rejection{
		"memcached": {RevisionNo: 1, Source: MatchedSourceAlternative},
		"dynamo":    {RevisionNo: 3, Source: MatchedSourceRejectedRevision},
		"redis":     {RevisionNo: 4, Source: MatchedSourceRejectedRevision},
		"valkey":    {RevisionNo: 5, Source: MatchedSourceRejectedRevision},
	}
	if len(got) != len(want) {
		t.Fatalf("RejectedOptions = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("RejectedOptions[%s] = %+v, want %+v", k, got[k], w)
		}
	}
}

func TestMatchReproposal(t *testing.T) {
	t.Parallel()
	rejected := map[OptionKey]Rejection{"memcached": {RevisionNo: 1, Source: MatchedSourceAlternative}}
	tests := []struct {
		name        string
		chosen      OptionKey
		reconsiders bool
		want        *ReproposalMatch
		kind        errs.Kind
	}{
		{"new option", "redis", false, nil, ""},
		{"rejected option, not acknowledged", "memcached", false, &ReproposalMatch{OptionKey: "memcached", MatchedRevisionNo: 1, MatchedSource: MatchedSourceAlternative}, ""},
		{"rejected option, reconsidered", "memcached", true, &ReproposalMatch{OptionKey: "memcached", Acknowledged: true, MatchedRevisionNo: 1, MatchedSource: MatchedSourceAlternative}, ""},
		{"reconsidering an option never rejected", "redis", true, nil, errs.Invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := MatchReproposal("op", tt.chosen, tt.reconsiders, rejected)
			if errs.KindOf(err) != tt.kind || (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("MatchReproposal = (%+v, %v), want (%+v, kind %q)", got, err, tt.want, tt.kind)
			}
		})
	}
}

func validProposal() ProposeInput {
	owner := uuid.MustParse("01890000-0000-7000-8000-000000000002")
	return ProposeInput{SubjectKey: "storage:session-store", OwnerID: &owner, Title: "T", Context: "C",
		Chosen:       Option{Key: "Redis Cluster", Summary: "S", Rationale: "R"},
		Alternatives: []Alternative{{Key: "Postgres", Summary: "S", RejectionReason: "R"}},
		References:   []Reference{{Label: "L", URL: "https://example.com/x"}}, IdempotencyKey: "k"}
}

func TestNormalizeProposeNormalizesKeys(t *testing.T) {
	t.Parallel()
	got, err := normalizePropose("op", validProposal())
	if err != nil || got.Chosen.Key != "redis-cluster" || got.Alternatives[0].Key != "postgres" {
		t.Errorf("normalizePropose = (%+v, %v), want normalized keys", got, err)
	}
}

func TestNormalizeProposeRejectsBadInput(t *testing.T) {
	t.Parallel()
	nilID := uuid.Nil
	tests := []struct {
		name   string
		change func(*ProposeInput)
		detail string
	}{
		{"malformed subject", func(in *ProposeInput) { in.SubjectKey = "Bad Subject" }, "field=subject_key"},
		{"negative expected revision", func(in *ProposeInput) { in.ExpectedLatestRevision = -1 }, "field=expected_latest_revision"},
		{"expected revision beyond int4", func(in *ProposeInput) { in.OwnerID, in.ExpectedLatestRevision = nil, 1<<31 }, "rule=max_int32"},
		{"URL with a Unicode space", func(in *ProposeInput) { in.References[0].URL = "https://example.com/a\u2003b" }, "field=references.url"},
		{"first proposal without owner", func(in *ProposeInput) { in.OwnerID = nil }, "rule=required_for_first_proposal"},
		{"owner on a later proposal", func(in *ProposeInput) { in.ExpectedLatestRevision = 2 }, "rule=only_for_first_proposal"},
		{"nil owner", func(in *ProposeInput) { in.OwnerID = &nilID }, "rule=nil_uuid"},
		{"title over 200 characters", func(in *ProposeInput) { in.Title = strings.Repeat("é", 201) }, "field=title"},
		{"empty context", func(in *ProposeInput) { in.Context = "" }, "field=context"},
		{"rationale over 8192 bytes", func(in *ProposeInput) { in.Chosen.Rationale = strings.Repeat("é", 4096) + "a" }, "field=chosen.rationale"},
		{"key without letters or digits", func(in *ProposeInput) { in.Chosen.Key = "!!" }, "field=chosen.key"},
		{"alternative equal to the chosen option", func(in *ProposeInput) { in.Alternatives[0].Key = "redis cluster" }, "rule=duplicate_option_key"},
		{"alternative without a reason", func(in *ProposeInput) { in.Alternatives[0].RejectionReason = "" }, "field=alternatives.rejection_reason"},
		{"21 alternatives", func(in *ProposeInput) { in.Alternatives = make([]Alternative, 21) }, "field=alternatives"},
		{"javascript URL", func(in *ProposeInput) { in.References[0].URL = "javascript:alert(1)" }, "field=references.url"},
		{"upper-case scheme", func(in *ProposeInput) { in.References[0].URL = "HTTPS://example.com" }, "field=references.url"},
		{"URL with a space", func(in *ProposeInput) { in.References[0].URL = "https://example.com/a b" }, "field=references.url"},
		{"what changed without reconsiders", func(in *ProposeInput) { in.WhatChanged = "x" }, "rule=only_with_reconsiders"},
		{"reconsiders without what changed", func(in *ProposeInput) { in.Reconsiders = true }, "field=what_changed"},
		{"missing idempotency key", func(in *ProposeInput) { in.IdempotencyKey = "" }, "field=idempotency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validProposal()
			tt.change(&in)
			_, err := normalizePropose("op", in)
			if errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("error = %v, want invalid with %s", err, tt.detail)
			}
		})
	}
}

// TestProposeLimitsAtTheBoundary checks every §7.9 limit of a proposal at the
// limit and one past it, with multi-byte text (TEST-UNIT-07).
func TestProposeLimitsAtTheBoundary(t *testing.T) {
	t.Parallel()
	chars := func(n int) string { return strings.Repeat("é", n) }
	bytes := func(n int) string { return strings.Repeat("é", n/2) + strings.Repeat("a", n%2) }
	alternatives := func(n int) []Alternative {
		out := make([]Alternative, n)
		for i := range out {
			out[i] = Alternative{Key: OptionKey("alt-" + strconv.Itoa(i)), Summary: "S", RejectionReason: "R"}
		}
		return out
	}
	references := func(n int) []Reference {
		out := make([]Reference, n)
		for i := range out {
			out[i] = Reference{Label: "L", URL: "https://example.com/" + strconv.Itoa(i)}
		}
		return out
	}
	url := func(n int) string { return "https://e.com/" + strings.Repeat("p", n-len("https://e.com/")) }
	tests := []struct {
		field  string
		set    func(in *ProposeInput, at bool)
		detail string
	}{
		{"title", func(in *ProposeInput, at bool) { in.Title = chars(pick(at, 200)) }, "field=title"},
		{"context", func(in *ProposeInput, at bool) { in.Context = bytes(pick(at, 8192)) }, "field=context"},
		{"chosen summary", func(in *ProposeInput, at bool) { in.Chosen.Summary = chars(pick(at, 500)) }, "field=chosen.summary"},
		{"rationale", func(in *ProposeInput, at bool) { in.Chosen.Rationale = bytes(pick(at, 8192)) }, "field=chosen.rationale"},
		{"alternative summary", func(in *ProposeInput, at bool) { in.Alternatives[0].Summary = chars(pick(at, 500)) }, "field=alternatives.summary"},
		{"rejection reason", func(in *ProposeInput, at bool) { in.Alternatives[0].RejectionReason = bytes(pick(at, 8192)) }, "field=alternatives.rejection_reason"},
		{"what changed", func(in *ProposeInput, at bool) { in.Reconsiders, in.WhatChanged = true, bytes(pick(at, 8192)) }, "field=what_changed"},
		{"reference label", func(in *ProposeInput, at bool) { in.References[0].Label = chars(pick(at, 200)) }, "field=references.label"},
		{"URL", func(in *ProposeInput, at bool) { in.References[0].URL = url(pick(at, 2048)) }, "field=references.url"},
		{"alternatives", func(in *ProposeInput, at bool) { in.Alternatives = alternatives(pick(at, 20)) }, "field=alternatives"},
		{"references", func(in *ProposeInput, at bool) { in.References = references(pick(at, 20)) }, "field=references"},
	}
	for _, tt := range tests {
		t.Run(tt.field, func(t *testing.T) {
			t.Parallel()
			at := validProposal()
			tt.set(&at, true)
			if _, err := normalizePropose("op", at); err != nil {
				t.Errorf("at the limit: %v, want nil", err)
			}
			past := validProposal()
			tt.set(&past, false)
			if _, err := normalizePropose("op", past); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("past the limit: %v, want invalid with %s", err, tt.detail)
			}
		})
	}
	for _, bad := range []string{"bad \xff byte", "nul \x00 byte"} {
		in := validProposal()
		in.Chosen.Summary = bad
		if _, err := normalizePropose("op", in); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), "rule=utf8_without_nul") {
			t.Errorf("summary %q: %v, want invalid utf8_without_nul", bad, err)
		}
	}
}

// pick returns limit at the limit and limit+1 past it.
func pick(at bool, limit int) int {
	if at {
		return limit
	}
	return limit + 1
}

func validDecision() DecideInput {
	return DecideInput{SubjectKey: "storage:session", RevisionNo: 1, ContentHash: [32]byte{1},
		Outcome: OutcomeReject, Reason: "Too slow", IdempotencyKey: "k"}
}

func TestCheckDecideRejectsBadInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*DecideInput)
		detail string
	}{
		{"malformed subject", func(in *DecideInput) { in.SubjectKey = "Bad Subject" }, "field=subject_key"},
		{"revision 0", func(in *DecideInput) { in.RevisionNo = 0 }, "rule=min_1"},
		{"revision beyond int4", func(in *DecideInput) { in.RevisionNo = 1 << 31 }, "rule=max_int32"},
		{"zero content hash", func(in *DecideInput) { in.ContentHash = [32]byte{} }, "field=content_hash"},
		{"unknown outcome", func(in *DecideInput) { in.Outcome = "approve" }, "rule=accept_or_reject"},
		{"reject without a reason", func(in *DecideInput) { in.Reason = "" }, "rule=required_for_reject"},
		{"reason with a NUL byte", func(in *DecideInput) { in.Reason = "a\x00b" }, "rule=utf8_without_nul"},
		{"accept reason not UTF-8", func(in *DecideInput) { in.Outcome, in.Reason = OutcomeAccept, "\xff" }, "field=reason"},
		{"missing idempotency key", func(in *DecideInput) { in.IdempotencyKey = "" }, "field=idempotency_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validDecision()
			tt.change(&in)
			if err := checkDecide("op", in); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("error = %v, want invalid with %s", err, tt.detail)
			}
		})
	}
}

// TestDecideLimitsAtTheBoundary checks the limits of a decision at the limit
// and one past it (TEST-UNIT-07). An accept needs no reason.
func TestDecideLimitsAtTheBoundary(t *testing.T) {
	t.Parallel()
	accept := validDecision()
	accept.Outcome, accept.Reason = OutcomeAccept, ""
	tests := []struct {
		name   string
		in     func(at bool) DecideInput
		detail string
	}{
		{"reason", func(at bool) DecideInput {
			in := validDecision()
			n := pick(at, MaxLongTextBytes)
			in.Reason = strings.Repeat("é", n/2) + strings.Repeat("a", n%2)
			return in
		}, "field=reason"},
		{"revision number", func(at bool) DecideInput {
			in := accept
			in.RevisionNo = pick(at, math.MaxInt32)
			return in
		}, "field=revision_no"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := checkDecide("op", tt.in(true)); err != nil {
				t.Errorf("at the limit: %v, want nil", err)
			}
			if err := checkDecide("op", tt.in(false)); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("past the limit: %v, want invalid with %s", err, tt.detail)
			}
		})
	}
	if err := checkDecide("op", accept); err != nil {
		t.Errorf("accept without a reason: %v, want nil", err)
	}
}
