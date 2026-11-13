package decision

import (
	"encoding/hex"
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
		Title: "Session store", Context: "Need <shared> sessions",
		Chosen:       Option{Key: "redis", Summary: "Use Redis", Rationale: "Fast & simple"},
		Alternatives: []Alternative{{Key: "postgres", Summary: "Use PostgreSQL", RejectionReason: "Load"}},
		References:   []Reference{{Label: "Bench", URL: "https://example.com/b?x=1&y=2"}},
		// Not hashed: author, time, revision number, how it was proposed.
		RevisionNo: 7, AuthorID: uuid.MustParse("01890000-0000-7000-8000-000000000001"), ProposedVia: ProposedViaAgent,
	}
}

// TestContentHashGoldenVector fixes the revision content hash, computed with
// `shasum -a 256` over the tag, a newline and the literal JSON (TEST-UNIT-04).
func TestContentHashGoldenVector(t *testing.T) {
	t.Parallel()
	got := ContentHash("storage:session-store", sampleRevision())
	if want := "972ce130d13527dad206e979361a7c02abf2b31fbff1f57f38967a8ac9a8487c"; hex.EncodeToString(got[:]) != want {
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
		"title":       func(r *Revision) { r.Title += "!" },
		"alternative": func(r *Revision) { r.Alternatives[0].RejectionReason += "!" },
		"alternative order": func(r *Revision) {
			r.Alternatives = append(r.Alternatives, Alternative{Key: "memcached", Summary: "M", RejectionReason: "R"})
			r.Alternatives[0], r.Alternatives[1] = r.Alternatives[1], r.Alternatives[0]
		},
		"reference":   func(r *Revision) { r.References = nil },
		"reconsiders": func(r *Revision) { r.Reconsiders, r.WhatChanged = true, "x" },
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
	})
	want := map[OptionKey]Rejection{
		"memcached": {RevisionNo: 1, Source: SourceAlternative},
		"dynamo":    {RevisionNo: 3, Source: SourceRejectedRevision},
		"redis":     {RevisionNo: 4, Source: SourceRejectedRevision},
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
	rejected := map[OptionKey]Rejection{"memcached": {RevisionNo: 1, Source: SourceAlternative}}
	tests := []struct {
		name        string
		chosen      OptionKey
		reconsiders bool
		want        *ReproposalMatch
		kind        errs.Kind
	}{
		{"new option", "redis", false, nil, ""},
		{"rejected option, not acknowledged", "memcached", false, &ReproposalMatch{OptionKey: "memcached", MatchedRevisionNo: 1, MatchedSource: SourceAlternative}, ""},
		{"rejected option, reconsidered", "memcached", true, &ReproposalMatch{OptionKey: "memcached", Acknowledged: true, MatchedRevisionNo: 1, MatchedSource: SourceAlternative}, ""},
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
