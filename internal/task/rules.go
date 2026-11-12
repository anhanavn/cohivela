package task

import (
	"strconv"
	"strings"
	"unicode/utf8"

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
func CheckTransition(from, to State, actorKind tenancy.Kind, reason string) error {
	const op = "task.CheckTransition"
	detail := map[string]string{"from": string(from), "to": string(to), "actor_kind": string(actorKind)}

	if !from.Valid() || !to.Valid() || !actorKind.Valid() {
		return errs.E(errs.Invalid, op, detail, nil)
	}
	edge, ok := lookup(from, to)
	if !ok {
		return errs.E(errs.Invalid, op, detail, nil)
	}
	if err := checkReason(reason, edge.ReasonRequired); err != nil {
		return errs.E(errs.Invalid, op, detail, err)
	}
	if edge.HumanOnly && actorKind != tenancy.KindHuman {
		return errs.E(errs.Forbidden, op, detail, nil)
	}
	return nil
}

type reasonError string

func (e reasonError) Error() string { return string(e) }

func checkReason(reason string, required bool) error {
	if required && strings.TrimSpace(reason) == "" {
		return reasonError("reason is required")
	}
	if len(reason) > MaxReasonBytes {
		return reasonError("reason exceeds " + strconv.Itoa(MaxReasonBytes) + " bytes")
	}
	if !utf8.ValidString(reason) || strings.ContainsRune(reason, 0) {
		return reasonError("reason must be valid UTF-8 without NUL")
	}
	return nil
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
