package validity

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/text"
)

// Limits of architecture/07-cross-cutting.md §7.9; migration 00005 mirrors them.
const (
	MaxLabelChars      = 200
	MaxRationaleBytes  = 8192
	maxInt32           = math.MaxInt32 // revision_no and seq are integer columns (§4.1)
	ruleKeyFormat      = "format"
	ruleRequired       = text.RuleRequired
	ruleDuplicateCheck = "duplicate_dependency"
)

func checkKey(op, field, key string) error {
	if !decision.ValidSubjectKey(key) {
		return errs.InvalidField(op, field, ruleKeyFormat)
	}
	return nil
}

func checkNumber(op, field string, n int) error {
	switch {
	case n < 1:
		return errs.InvalidField(op, field, "min_1")
	case n > maxInt32:
		return errs.InvalidField(op, field, "max_int32")
	}
	return nil
}

func checkDeclare(op string, in DeclareInput) error {
	if err := checkKey(op, "subject_key", in.SubjectKey); err != nil {
		return err
	}
	if err := checkKey(op, "dependency_key", in.DependencyKey); err != nil {
		return err
	}
	return idempotency.CheckKey(op, in.IdempotencyKey)
}

// normalizeRecord validates a version and resolves its source default;
// ObservedAt, when given, is truncated to microseconds in UTC (§7.6).
func normalizeRecord(op string, in RecordInput) (RecordInput, error) {
	if err := checkKey(op, "dependency_key", in.DependencyKey); err != nil {
		return in, err
	}
	if rule := text.Chars(in.Label, MaxLabelChars); rule != "" {
		return in, errs.InvalidField(op, "label", rule)
	}
	if in.ContentHash == [32]byte{} {
		return in, errs.InvalidField(op, "content_hash", ruleRequired)
	}
	if in.ObservedAt != nil {
		if in.ObservedAt.IsZero() {
			return in, errs.InvalidField(op, "observed_at", "zero_time")
		}
		t := in.ObservedAt.UTC().Truncate(time.Microsecond)
		in.ObservedAt = &t
	}
	switch in.Source {
	case "":
		in.Source = SourceManual
	case SourceManual, SourceFixture:
	default:
		return in, errs.InvalidField(op, "source", "manual_or_fixture")
	}
	return in, idempotency.CheckKey(op, in.IdempotencyKey)
}

// normalizeValidate validates a validation and returns it with the checked
// versions sorted by dependency key, so their order never changes the request.
func normalizeValidate(op string, in ValidateInput) (ValidateInput, error) {
	if err := checkKey(op, "subject_key", in.SubjectKey); err != nil {
		return in, err
	}
	if err := checkNumber(op, "revision_no", in.RevisionNo); err != nil {
		return in, err
	}
	switch {
	case in.ContentHash == [32]byte{}:
		return in, errs.InvalidField(op, "content_hash", ruleRequired)
	case in.Result != ResultSupported && in.Result != ResultUncertain && in.Result != ResultUnsupported:
		return in, errs.InvalidField(op, "result", "supported_uncertain_or_unsupported")
	}
	if rule := text.Bytes(in.Rationale, MaxRationaleBytes); rule != "" {
		return in, errs.InvalidField(op, "rationale", rule)
	}
	checked := slices.Clone(in.Checked)
	slices.SortFunc(checked, func(a, b CheckedVersion) int { return strings.Compare(a.DependencyKey, b.DependencyKey) })
	for i, c := range checked {
		if err := checkKey(op, "checked.dependency_key", c.DependencyKey); err != nil {
			return in, err
		}
		if err := checkNumber(op, "checked.seq", c.Seq); err != nil {
			return in, err
		}
		if i > 0 && checked[i-1].DependencyKey == c.DependencyKey {
			return in, errs.InvalidField(op, "checked.dependency_key", ruleDuplicateCheck)
		}
	}
	in.Checked = checked
	return in, idempotency.CheckKey(op, in.IdempotencyKey)
}

// declared is one declared dependency of a record with its latest sequence,
// 0 when no version is recorded.
type declared struct {
	Key       string
	LatestSeq int
}

// matchDeclared checks that the checked versions name exactly the declared
// dependencies, each with a recorded version, at its latest sequence. Both
// lists are sorted by key. Shape errors (invalid) come before staleness
// (revision_conflict). Dependency keys are never put in error details.
func matchDeclared(op string, checked []CheckedVersion, decl []declared) error {
	latest := make(map[string]int, len(decl))
	for _, d := range decl {
		latest[d.Key] = d.LatestSeq
	}
	given := make(map[string]int, len(checked))
	for _, c := range checked {
		if _, ok := latest[c.DependencyKey]; !ok {
			return errs.InvalidField(op, "checked", "not_declared")
		}
		given[c.DependencyKey] = c.Seq
	}
	for _, d := range decl {
		if d.LatestSeq == 0 {
			return errs.InvalidField(op, "checked", "no_version_recorded")
		}
		if _, ok := given[d.Key]; !ok {
			return errs.InvalidField(op, "checked", "declared_dependency_missing")
		}
	}
	for _, c := range checked {
		if n := latest[c.DependencyKey]; c.Seq != n {
			return errs.E(errs.RevisionConflict, op, map[string]string{
				"rule": "not_latest_version", "checked_seq": strconv.Itoa(c.Seq), "latest_seq": strconv.Itoa(n)}, nil)
		}
	}
	return nil
}
