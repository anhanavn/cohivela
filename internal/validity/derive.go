package validity

import "github.com/anhanavn/cohivela/internal/platform/hashing"

// FingerprintTag versions the change fingerprint (§7.5).
const FingerprintTag = "cohivela.revalidation.v1"

// FingerprintOf returns SHA-256("cohivela.revalidation.v1\n" ‖ key ‖ "\n" ‖
// validated ‖ latest), where a zero hash stands for one that does not exist
// (§3.4, §7.5). Keys cannot contain a newline, so fields cannot run together.
func FingerprintOf(key string, validated, latest [32]byte) [32]byte {
	return hashing.Raw(FingerprintTag, []byte(key), []byte("\n"), validated[:], latest[:])
}

// Derive computes the validity of a record (§3.4, checked in table order).
// accepted is the accepted revision, nil for none; latest lists the declared
// dependencies with their latest versions; last is the latest validation of
// the accepted revision, nil for none.
func Derive(accepted *int, latest []LatestVersion, last *Validation) Assessment {
	a := Assessment{LastValidation: last, Latest: latest}
	switch {
	case accepted == nil:
		a.State = StateNotApplicable
	case len(latest) == 0:
		a.State = StateNotTracked
	case last == nil:
		a.State = StateUnknown
	case last.Result == ResultUnsupported:
		a.State = StateInvalidated
	case last.Result == ResultUncertain:
		a.State = StateUncertain
	default:
		a.Fingerprints = changes(latest, last.Checks)
		a.State = StateCurrent
		if len(a.Fingerprints) > 0 {
			a.State = StateNeedsRevalidation
		}
	}
	return a
}

// changes lists a fingerprint for every declared dependency that the checks
// do not cover or whose latest hash differs from the checked one.
func changes(latest []LatestVersion, checks []Check) []Fingerprint {
	checked := make(map[string]Check, len(checks))
	for _, c := range checks {
		checked[c.DependencyKey] = c
	}
	var out []Fingerprint
	for _, l := range latest {
		c, covered := checked[l.DependencyKey]
		if covered && c.ContentHash == l.ContentHash {
			continue
		}
		f := Fingerprint{DependencyKey: l.DependencyKey, Hash: FingerprintOf(l.DependencyKey, c.ContentHash, l.ContentHash)}
		if covered {
			f.ValidatedSeq = &c.Seq
		}
		if l.Seq > 0 {
			f.LatestSeq = &l.Seq
		}
		out = append(out, f)
	}
	return out
}

// CloseRuleFor applies the ordered closing rules of §3.4 to an open item,
// given the record's accepted revision, the latest validation of that
// revision (nil for none) and the current fingerprints. It returns "" when
// the item stays open.
func CloseRuleFor(item Item, accepted int, last *Validation, current map[[32]byte]bool) CloseRule {
	if item.AcceptedRevisionNo != accepted {
		return RuleNewAcceptedRevision
	}
	if last != nil && last.RevisionNo == accepted && item.LatestSeq != nil {
		for _, c := range last.Checks {
			if c.DependencyKey == item.DependencyKey && c.Seq >= *item.LatestSeq {
				return RuleValidated
			}
		}
	}
	if !current[item.Fingerprint] {
		return RuleFingerprintGone
	}
	return ""
}
