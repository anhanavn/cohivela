package task

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/text"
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
// from one state to another with the given reason. It returns errs.Invalid
// for an unknown state or kind, a missing edge or a bad reason, then
// errs.Forbidden for a human-only edge (shape before authority, §2.6).
// Details name the field and rule, never the caller's text.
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

// reasonRule returns the name of the rule a reason breaks, or "" when it is
// acceptable. A required reason must contain more than white space; an
// optional one may be empty.
func reasonRule(reason string, required bool) string {
	if strings.TrimSpace(reason) == "" {
		if required {
			return text.RuleRequired
		}
		if reason == "" {
			return ""
		}
	}
	return text.Bytes(reason, MaxReasonBytes)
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

// checkCreate validates the shape of a create request, without the database.
func checkCreate(op string, in CreateInput) error {
	if rule := text.Chars(in.Title, MaxTitleChars); rule != "" {
		return errs.InvalidField(op, "title", rule)
	}
	if rule := text.Bytes(in.Objective, MaxObjectiveBytes); rule != "" {
		return errs.InvalidField(op, "objective", rule)
	}
	switch {
	case !in.Kind.Valid():
		return errs.InvalidField(op, "kind", "unknown_kind")
	case in.OwnerID == uuid.Nil:
		return errs.InvalidField(op, "owner_id", text.RuleRequired)
	case in.AssigneeID != nil && *in.AssigneeID == uuid.Nil:
		return errs.InvalidField(op, "assignee_id", "nil_uuid")
	}
	return idempotency.CheckKey(op, in.IdempotencyKey)
}

// checkTransitionInput validates the shape of a transition request, without
// the database. Whether the edge exists, needs a reason or is human-only
// depends on the current state and is decided by CheckTransition.
func checkTransitionInput(op string, in TransitionInput) error {
	switch {
	case in.TaskID == uuid.Nil:
		return errs.InvalidField(op, "task_id", text.RuleRequired)
	case !in.To.Valid():
		return errs.InvalidField(op, "to", "unknown_state")
	case in.ExpectedRevision < 1:
		return errs.InvalidField(op, "expected_revision", "min_1")
	}
	if rule := reasonRule(in.Reason, false); rule != "" {
		return errs.InvalidField(op, "reason", rule)
	}
	return nil
}

// checkAddSubject validates the shape of an add-subject request.
func checkAddSubject(op string, in AddSubjectInput) error {
	switch {
	case in.TaskID == uuid.Nil:
		return errs.InvalidField(op, "task_id", text.RuleRequired)
	case !subjectKeyFormat.MatchString(in.SubjectKey):
		return errs.InvalidField(op, "subject_key", "format")
	}
	return idempotency.CheckKey(op, in.IdempotencyKey)
}
