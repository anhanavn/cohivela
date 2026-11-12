package task

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// MaxReasonBytes is the limit on a transition reason (architecture/07-cross-cutting.md §7.9).
const MaxReasonBytes = 8192

// transitions is the state machine of architecture/03-domain-model.md §3.5.
// Moving to done or cancelled and reopening are human-only, because they accept
// or abandon work; blocking, cancelling, reopening and sending work back from
// review need a reason so the history explains itself.
var transitions = []Transition{
	{From: StateBacklog, To: StateReady},
	{From: StateReady, To: StateInProgress},
	{From: StateInProgress, To: StateInReview},
	{From: StateInReview, To: StateInProgress, ReasonRequired: true},
	{From: StateInReview, To: StateDone, HumanOnly: true},

	{From: StateBacklog, To: StateBlocked, ReasonRequired: true},
	{From: StateReady, To: StateBlocked, ReasonRequired: true},
	{From: StateInProgress, To: StateBlocked, ReasonRequired: true},
	{From: StateInReview, To: StateBlocked, ReasonRequired: true},
	{From: StateBlocked, To: StateReady},
	{From: StateBlocked, To: StateInProgress},

	{From: StateBacklog, To: StateCancelled, HumanOnly: true, ReasonRequired: true},
	{From: StateReady, To: StateCancelled, HumanOnly: true, ReasonRequired: true},
	{From: StateInProgress, To: StateCancelled, HumanOnly: true, ReasonRequired: true},
	{From: StateInReview, To: StateCancelled, HumanOnly: true, ReasonRequired: true},
	{From: StateBlocked, To: StateCancelled, HumanOnly: true, ReasonRequired: true},

	{From: StateDone, To: StateReady, HumanOnly: true, ReasonRequired: true},
	{From: StateCancelled, To: StateReady, HumanOnly: true, ReasonRequired: true},
}

func lookup(from, to State) (Transition, bool) {
	for _, t := range transitions {
		if t.From == from && t.To == to {
			return t, true
		}
	}
	return Transition{}, false
}

// CheckTransition reports whether an actor of the given kind may move a task
// from one state to another with the given reason.
//
// It returns errs.Invalid for an unknown state or kind, a move to the same
// state, an edge the state machine does not have, a missing required reason or
// a reason that breaks the input limits; and errs.Forbidden when the edge is
// human-only and the actor is not human. Input shape is checked before
// authority, in the order of architecture/02-modules.md §2.6.
//
// Error details carry only validated values. A rejected input is reported by
// field and rule (for example field=reason rule=required), never echoed,
// because a caller may put arbitrary text in any argument.
func CheckTransition(from, to State, actorKind tenancy.Kind, reason string) error {
	const op = "task.CheckTransition"
	invalid := func(field, rule string) error {
		return errs.E(errs.Invalid, op, map[string]string{"field": field, "rule": rule}, nil)
	}

	switch {
	case !from.Valid():
		return invalid("from", "unknown_state")
	case !to.Valid():
		return invalid("to", "unknown_state")
	case !actorKind.Valid():
		return invalid("actor_kind", "unknown_kind")
	}
	edge, ok := lookup(from, to)
	if !ok {
		return errs.E(errs.Invalid, op, map[string]string{"from": string(from), "to": string(to), "rule": "no_such_transition"}, nil)
	}
	if rule := reasonRule(reason, edge.ReasonRequired); rule != "" {
		return invalid("reason", rule)
	}
	if edge.HumanOnly && actorKind != tenancy.KindHuman {
		return errs.E(errs.Forbidden, op, map[string]string{
			"from": string(from), "to": string(to), "actor_kind": string(actorKind), "rule": "human_only",
		}, nil)
	}
	return nil
}

// reasonRule returns the name of the rule a reason breaks, or "" when it is acceptable.
func reasonRule(reason string, required bool) string {
	switch {
	case required && strings.TrimSpace(reason) == "":
		return "required"
	case len(reason) > MaxReasonBytes:
		return "max_bytes"
	case !utf8.ValidString(reason) || strings.ContainsRune(reason, 0):
		return "utf8_without_nul"
	}
	return ""
}

// AllowedTargets lists the states an actor of the given kind may move a task to
// from the given state, in the order of States. Reasons are not considered.
func AllowedTargets(from State, actorKind tenancy.Kind) []State {
	var out []State
	for _, to := range States {
		edge, ok := lookup(from, to)
		if !ok || (edge.HumanOnly && actorKind != tenancy.KindHuman) {
			continue
		}
		out = append(out, to)
	}
	return out
}

// CheckExpectedRevision implements the expected-revision rule: a write succeeds
// only when the caller saw the current revision. It returns errs.Invalid for an
// expected revision below 1 and errs.RevisionConflict, carrying the current
// revision, when they differ. The store enforces the same rule atomically with
// a conditional UPDATE; this function states it for pure code and tests.
func CheckExpectedRevision(current, expected int64) error {
	const op = "task.CheckExpectedRevision"
	if expected < 1 {
		return errs.E(errs.Invalid, op, map[string]string{"expected_revision": strconv.FormatInt(expected, 10)}, nil)
	}
	if current != expected {
		return errs.E(errs.RevisionConflict, op, map[string]string{
			"expected_revision": strconv.FormatInt(expected, 10),
			"current_revision":  strconv.FormatInt(current, 10),
		}, nil)
	}
	return nil
}

// Limits of architecture/07-cross-cutting.md §7.9; migration 00002 mirrors them.
const (
	MaxTitleChars     = 200
	MaxObjectiveBytes = 8192
)

// subjectKeyFormat is the subject-key format of architecture/03-domain-model.md §3.4.
var subjectKeyFormat = regexp.MustCompile(`^[a-z0-9._:/-]{1,128}$`)

func checkCreate(op string, in CreateInput) error {
	invalid := func(field, rule string) error {
		return errs.E(errs.Invalid, op, map[string]string{"field": field, "rule": rule}, nil)
	}
	if rule := textRule(in.Title, utf8.RuneCountInString(in.Title) > MaxTitleChars); rule != "" {
		return invalid("title", rule)
	}
	if rule := textRule(in.Objective, len(in.Objective) > MaxObjectiveBytes); rule != "" {
		return invalid("objective", rule)
	}
	switch {
	case !in.Kind.Valid():
		return invalid("kind", "unknown_kind")
	case in.OwnerID == uuid.Nil:
		return invalid("owner_id", "required")
	case in.AssigneeID != nil && *in.AssigneeID == uuid.Nil:
		return invalid("assignee_id", "nil_uuid")
	}
	return nil
}

// textRule returns the rule a required text field breaks, or "": valid UTF-8
// without NUL, not empty, and not too long.
func textRule(s string, tooLong bool) string {
	switch {
	case !utf8.ValidString(s) || strings.ContainsRune(s, 0):
		return "utf8_without_nul"
	case s == "":
		return "required"
	case tooLong:
		return "max_length"
	}
	return ""
}
