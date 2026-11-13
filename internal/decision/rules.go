package decision

import (
	"math"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/text"
)

// Limits of architecture/07-cross-cutting.md §7.9; migration 00004 mirrors them.
const (
	MaxTitleChars     = 200
	MaxSummaryChars   = 500
	MaxLabelChars     = 200
	MaxLongTextBytes  = 8192 // context, rationale, rejection reason, what changed
	MaxOptionKeyChars = 64
	MaxAlternatives   = 20
	MaxReferences     = 20
	MaxURLChars       = 2048
)

// ContentHashTag versions the revision content hash (§7.5). Changing
// revisionContent needs a new version.
const ContentHashTag = "cohivela.decision-revision.v1"

var (
	subjectKeyFormat = regexp.MustCompile(`^[a-z0-9._:/-]{1,128}$`)
	optionKeyRuns    = regexp.MustCompile(`[^a-z0-9]+`)
)

// ValidSubjectKey reports whether s has the subject-key format: 1 to 128
// characters of a-z 0-9 . _ : / -. Dependency keys use the same format (§3.4).
func ValidSubjectKey(s string) bool { return subjectKeyFormat.MatchString(s) }

// NormalizeOptionKey implements option-key.v1: lowercase, every run of
// characters outside a-z and 0-9 becomes "-", leading and trailing "-" are
// removed. The result must be 1 to 64 characters; ok is false otherwise.
func NormalizeOptionKey(s string) (key OptionKey, ok bool) {
	k := strings.Trim(optionKeyRuns.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if k == "" || len(k) > MaxOptionKeyChars {
		return "", false
	}
	return OptionKey(k), true
}

// revisionContent is exactly what the content hash covers: content, not the
// author, time or revision number (§7.5). Field order is part of the hash.
type revisionContent struct {
	SubjectKey   string               `json:"subject_key"`
	Title        string               `json:"title"`
	Context      string               `json:"context"`
	Chosen       optionContent        `json:"chosen"`
	Alternatives []alternativeContent `json:"alternatives"`
	Reconsiders  bool                 `json:"reconsiders"`
	WhatChanged  string               `json:"what_changed"`
	References   []referenceContent   `json:"references"`
}

type optionContent struct {
	Key       OptionKey `json:"key"`
	Summary   string    `json:"summary"`
	Rationale string    `json:"rationale"`
}

type alternativeContent struct {
	Key             OptionKey `json:"key"`
	Summary         string    `json:"summary"`
	RejectionReason string    `json:"rejection_reason"`
}

type referenceContent struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// ContentHash returns the content hash of a revision of subjectKey. Lists keep
// their order; empty lists hash as [] so "none" never differs from "empty".
func ContentHash(subjectKey string, r Revision) [32]byte {
	return hashing.Sum(ContentHashTag, contentOf(subjectKey, r))
}

func contentOf(subjectKey string, r Revision) revisionContent {
	c := revisionContent{
		SubjectKey: subjectKey, Title: r.Title, Context: r.Context,
		Chosen:       optionContent{Key: r.Chosen.Key, Summary: r.Chosen.Summary, Rationale: r.Chosen.Rationale},
		Alternatives: make([]alternativeContent, 0, len(r.Alternatives)),
		Reconsiders:  r.Reconsiders, WhatChanged: r.WhatChanged,
		References: make([]referenceContent, 0, len(r.References)),
	}
	for _, a := range r.Alternatives {
		c.Alternatives = append(c.Alternatives, alternativeContent{Key: a.Key, Summary: a.Summary, RejectionReason: a.RejectionReason})
	}
	for _, ref := range r.References {
		c.References = append(c.References, referenceContent{Label: ref.Label, URL: ref.URL})
	}
	return c
}

// StatusOf derives the status of revision revNo from the record's latest
// revision and its human decisions (§3.2).
func StatusOf(revNo, latest int, decisions map[int]Outcome) Status {
	switch decisions[revNo] {
	case OutcomeReject:
		return StatusRejected
	case OutcomeAccept:
		for n, o := range decisions {
			if o == OutcomeAccept && n > revNo {
				return StatusSuperseded
			}
		}
		return StatusAccepted
	}
	if revNo == latest {
		return StatusProposed
	}
	return StatusBypassed
}

// DecidedRevision is what verdicts are derived from: a decided revision's
// options and its outcome.
type DecidedRevision struct {
	RevisionNo   int
	Chosen       OptionKey
	Alternatives []OptionKey
	Outcome      Outcome
}

// Rejection points at the most recent rejection of an option.
type Rejection struct {
	RevisionNo int
	Source     MatchedSource
}

// RejectedOptions returns the options whose most recent verdict, in revision
// order, is rejected (§3.3). An accept accepts its chosen option and rejects
// its alternatives; a reject rejects its chosen option only.
func RejectedOptions(decided []DecidedRevision) map[OptionKey]Rejection {
	type verdict struct {
		rejected bool
		at       Rejection
	}
	latest := map[OptionKey]verdict{}
	set := func(k OptionKey, v verdict) {
		if cur, ok := latest[k]; !ok || v.at.RevisionNo >= cur.at.RevisionNo {
			latest[k] = v
		}
	}
	for _, d := range decided {
		switch d.Outcome {
		case OutcomeAccept:
			set(d.Chosen, verdict{rejected: false, at: Rejection{RevisionNo: d.RevisionNo}})
			for _, a := range d.Alternatives {
				set(a, verdict{rejected: true, at: Rejection{RevisionNo: d.RevisionNo, Source: MatchedSourceAlternative}})
			}
		case OutcomeReject:
			set(d.Chosen, verdict{rejected: true, at: Rejection{RevisionNo: d.RevisionNo, Source: MatchedSourceRejectedRevision}})
		}
	}
	out := map[OptionKey]Rejection{}
	for k, v := range latest {
		if v.rejected {
			out[k] = v.at
		}
	}
	return out
}

// MatchReproposal checks a new revision's chosen option against the rejected
// options. A match is returned, acknowledged when the proposer declared a
// reconsideration; declaring one for an option never rejected is errs.Invalid.
func MatchReproposal(op string, chosen OptionKey, reconsiders bool, rejected map[OptionKey]Rejection) (*ReproposalMatch, error) {
	r, ok := rejected[chosen]
	if !ok {
		if reconsiders {
			return nil, errs.InvalidField(op, "reconsiders", "option_never_rejected")
		}
		return nil, nil
	}
	return &ReproposalMatch{OptionKey: chosen, Acknowledged: reconsiders, MatchedRevisionNo: r.RevisionNo, MatchedSource: r.Source}, nil
}

// checkLong and checkShort validate free text through platform/text.
func checkLong(op, field, s string) error {
	if rule := text.Bytes(s, MaxLongTextBytes); rule != "" {
		return errs.InvalidField(op, field, rule)
	}
	return nil
}

func checkShort(op, field, s string, maxChars int) error {
	if rule := text.Chars(s, maxChars); rule != "" {
		return errs.InvalidField(op, field, rule)
	}
	return nil
}

// checkURL accepts absolute http and https URLs only: the URL is shown to
// people and agents, and a javascript: or data: URL must never be.
func checkURL(op, field, raw string) error {
	if err := checkShort(op, field, raw, MaxURLChars); err != nil {
		return err
	}
	// The lower-case prefix is checked on the raw text because url.Parse
	// lower-cases the scheme and the database check does not.
	u, err := url.Parse(raw)
	if err != nil || !(strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://")) || u.Host == "" ||
		strings.ContainsFunc(raw, unicode.IsSpace) {
		return errs.InvalidField(op, field, "http_or_https_url")
	}
	return nil
}

// normalizePropose validates the shape of a proposal without the database and
// returns it with option keys normalized. Checks run in field order, so the
// first broken field is reported.
func normalizePropose(op string, in ProposeInput) (ProposeInput, error) {
	switch {
	case !subjectKeyFormat.MatchString(in.SubjectKey):
		return in, errs.InvalidField(op, "subject_key", "format")
	case in.ExpectedLatestRevision < 0:
		return in, errs.InvalidField(op, "expected_latest_revision", "min_0")
	case in.ExpectedLatestRevision > math.MaxInt32: // the column is integer (§4.1)
		return in, errs.InvalidField(op, "expected_latest_revision", "max_int32")
	case in.ExpectedLatestRevision == 0 && in.OwnerID == nil:
		return in, errs.InvalidField(op, "owner_id", "required_for_first_proposal")
	case in.ExpectedLatestRevision > 0 && in.OwnerID != nil:
		return in, errs.InvalidField(op, "owner_id", "only_for_first_proposal")
	case in.OwnerID != nil && *in.OwnerID == uuid.Nil:
		return in, errs.InvalidField(op, "owner_id", "nil_uuid")
	case len(in.Alternatives) > MaxAlternatives:
		return in, errs.InvalidField(op, "alternatives", "max_count")
	case len(in.References) > MaxReferences:
		return in, errs.InvalidField(op, "references", "max_count")
	case !in.Reconsiders && in.WhatChanged != "":
		return in, errs.InvalidField(op, "what_changed", "only_with_reconsiders")
	}
	checks := []error{
		checkShort(op, "title", in.Title, MaxTitleChars),
		checkLong(op, "context", in.Context),
		checkShort(op, "chosen.summary", in.Chosen.Summary, MaxSummaryChars),
		checkLong(op, "chosen.rationale", in.Chosen.Rationale),
	}
	if in.Reconsiders {
		checks = append(checks, checkLong(op, "what_changed", in.WhatChanged))
	}
	for _, err := range checks {
		if err != nil {
			return in, err
		}
	}

	seen := map[OptionKey]bool{}
	key := func(field, raw string) (OptionKey, error) {
		k, ok := NormalizeOptionKey(raw)
		if !ok {
			return "", errs.InvalidField(op, field, "option_key")
		}
		if seen[k] {
			return "", errs.InvalidField(op, field, "duplicate_option_key")
		}
		seen[k] = true
		return k, nil
	}
	var err error
	if in.Chosen.Key, err = key("chosen.key", string(in.Chosen.Key)); err != nil {
		return in, err
	}
	alts := make([]Alternative, len(in.Alternatives))
	for i, a := range in.Alternatives {
		if a.Key, err = key("alternatives.key", string(a.Key)); err != nil {
			return in, err
		}
		if err := checkShort(op, "alternatives.summary", a.Summary, MaxSummaryChars); err != nil {
			return in, err
		}
		if err := checkLong(op, "alternatives.rejection_reason", a.RejectionReason); err != nil {
			return in, err
		}
		alts[i] = a
	}
	in.Alternatives = alts
	for _, r := range in.References {
		if err := checkShort(op, "references.label", r.Label, MaxLabelChars); err != nil {
			return in, err
		}
		if err := checkURL(op, "references.url", r.URL); err != nil {
			return in, err
		}
	}
	return in, idempotency.CheckKey(op, in.IdempotencyKey)
}

// checkDecide validates the shape of a decision without the database. Checks
// run in field order, so the first broken field is reported.
func checkDecide(op string, in DecideInput) error {
	switch {
	case !subjectKeyFormat.MatchString(in.SubjectKey):
		return errs.InvalidField(op, "subject_key", "format")
	case in.RevisionNo < 1:
		return errs.InvalidField(op, "revision_no", "min_1")
	case in.RevisionNo > math.MaxInt32: // the column is integer (§4.1)
		return errs.InvalidField(op, "revision_no", "max_int32")
	case in.ContentHash == [32]byte{}:
		return errs.InvalidField(op, "content_hash", "required")
	case in.Outcome != OutcomeAccept && in.Outcome != OutcomeReject:
		return errs.InvalidField(op, "outcome", "accept_or_reject")
	case in.Outcome == OutcomeReject && in.Reason == "":
		return errs.InvalidField(op, "reason", "required_for_reject")
	}
	if in.Reason != "" {
		if err := checkLong(op, "reason", in.Reason); err != nil {
			return err
		}
	}
	return idempotency.CheckKey(op, in.IdempotencyKey)
}
