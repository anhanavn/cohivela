// Package task owns native tasks: the unit of work an agent or person picks up,
// its state machine and the decision subjects it depends on
// (architecture/03-domain-model.md §3.5).
package task

import (
	"time"

	"github.com/google/uuid"
)

// State is the state of a task. Values are the spelling used in storage and JSON.
type State string

// The task states.
const (
	StateBacklog    State = "backlog"
	StateReady      State = "ready"
	StateInProgress State = "in_progress"
	StateInReview   State = "in_review"
	StateBlocked    State = "blocked"
	StateDone       State = "done"
	StateCancelled  State = "cancelled"
)

// States lists every state in a stable order, for validation and help output.
var States = []State{StateBacklog, StateReady, StateInProgress, StateInReview, StateBlocked, StateDone, StateCancelled}

// Valid reports whether s is a defined state.
func (s State) Valid() bool {
	for _, v := range States {
		if s == v {
			return true
		}
	}
	return false
}

// Kind is the kind of work a task represents.
type Kind string

// The task kinds.
const (
	KindEngineering Kind = "engineering"
	KindResearch    Kind = "research"
	KindOperations  Kind = "operations"
	KindOther       Kind = "other"
)

// Valid reports whether k is a defined task kind.
func (k Kind) Valid() bool {
	switch k {
	case KindEngineering, KindResearch, KindOperations, KindOther:
		return true
	}
	return false
}

// Transition describes one allowed edge of the task state machine.
type Transition struct {
	From           State
	To             State
	HumanOnly      bool
	ReasonRequired bool
}

// Task is the stored task. Revision counts the changes since creation and is
// the expected revision for the next transition.
type Task struct {
	WorkspaceID uuid.UUID
	ID          uuid.UUID
	Title       string
	Objective   string
	Kind        Kind
	State       State
	OwnerID     uuid.UUID
	AssigneeID  *uuid.UUID // nil when unassigned
	Revision    int64
	CreatedBy   uuid.UUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
}
