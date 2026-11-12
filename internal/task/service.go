package task

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/hashing"
	"github.com/anhanavn/cohivela/internal/platform/idempotency"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Service creates tasks, moves them through the state machine and records the
// subjects they depend on.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
	ids   ids.Generator
}

// NewService returns a Service over pool, taking times from clk and IDs from gen.
func NewService(pool *pgxpool.Pool, clk clock.Clock, gen ids.Generator) *Service {
	return &Service{pool: pool, clock: clk, ids: gen}
}

// CreateInput creates a task in the actor's workspace. OwnerID must be a human
// principal of that workspace; AssigneeID, when set, any principal of it.
type CreateInput struct {
	Title          string
	Objective      string
	Kind           Kind
	OwnerID        uuid.UUID
	AssigneeID     *uuid.UUID
	IdempotencyKey string
}

// createRequest and addSubjectRequest are what a retry must repeat exactly.
type createRequest struct {
	Title      string     `json:"title"`
	Objective  string     `json:"objective"`
	Kind       Kind       `json:"kind"`
	OwnerID    uuid.UUID  `json:"owner_id"`
	AssigneeID *uuid.UUID `json:"assignee_id"`
}

type addSubjectRequest struct {
	TaskID     uuid.UUID `json:"task_id"`
	SubjectKey string    `json:"subject_key"`
}

// Idempotent operations of this module and their request-hash tags (§7.4).
const (
	opCreate      = "task.create"
	tagCreate     = "cohivela.request.task.create.v1"
	opAddSubject  = "task.add_subject"
	tagAddSubject = "cohivela.request.task.add_subject.v1"
)

// Create creates a task in state backlog at revision 1 and writes its creation
// row to the transition log in the same transaction. Every principal kind may
// create tasks (architecture/03-domain-model.md §3.7).
//
// A retry with the same IdempotencyKey and request returns the task the first
// call created, as it is now.
//
// Errors: errs.Invalid for bad input, an owner that is not a human principal
// of the workspace or an assignee outside it; errs.Forbidden for an actor of
// an unknown kind; errs.IdempotencyConflict for a key reused with a different
// request; errs.Unavailable when the database cannot be reached.
func (s *Service) Create(ctx context.Context, actor tenancy.Actor, in CreateInput) (Task, error) {
	const op = "task.Create"
	if err := checkCreate(op, in); err != nil {
		return Task{}, err
	}
	if err := idempotency.CheckKey(op, in.IdempotencyKey); err != nil {
		return Task{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService); err != nil {
		return Task{}, err
	}

	now := s.clock.Now()
	t := Task{WorkspaceID: actor.WorkspaceID, ID: s.ids.New(), Title: in.Title, Objective: in.Objective, Kind: in.Kind,
		State: StateBacklog, OwnerID: in.OwnerID, AssigneeID: in.AssigneeID, Revision: 1,
		CreatedBy: actor.PrincipalID, CreatedAt: now, UpdatedAt: now}
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opCreate, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagCreate, createRequest{Title: in.Title, Objective: in.Objective, Kind: in.Kind,
		OwnerID: in.OwnerID, AssigneeID: in.AssigneeID})
	var out Task
	err := postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		ref, replayed, err := idempotency.Do(ctx, tx, scope, hash, now, func() (string, error) {
			if err := insertTask(ctx, tx, actor.WorkspaceID, t); err != nil {
				return "", mapWriteError(op, err)
			}
			return t.ID.String(), mapWriteError(op, insertTransition(ctx, tx, actor.WorkspaceID, transitionRow{
				TaskID: t.ID, Revision: 1, To: StateBacklog, ActorID: actor.PrincipalID, At: now}))
		})
		if err != nil {
			return err
		}
		if !replayed {
			out = t
			return nil
		}
		id, err := uuid.Parse(ref)
		if err != nil {
			return fmt.Errorf("idempotency result is not a task ID: %w", err)
		}
		out, err = GetTx(ctx, tx, actor.WorkspaceID, id)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}

// Get returns a task of the actor's workspace; any other task is
// errs.NotFound. errs.Unavailable when the database cannot be reached.
func (s *Service) Get(ctx context.Context, actor tenancy.Actor, id uuid.UUID) (Task, error) {
	var t Task
	err := postgres.InReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		t, err = GetTx(ctx, tx, actor.WorkspaceID, id)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// TransitionInput moves a task to state To. ExpectedRevision is the revision
// the caller last saw (GO-API-04); Reason is required for the moves listed in
// architecture/03-domain-model.md §3.5.
type TransitionInput struct {
	TaskID           uuid.UUID
	To               State
	ExpectedRevision int64
	Reason           string
}

// Transition moves a task and appends the move to its log in one transaction.
// It returns the updated task, whose Revision is the next expected revision.
//
// Errors: errs.Invalid for bad input or an edge the state machine lacks,
// errs.Forbidden for a human-only move by another kind, errs.NotFound for a
// task outside the actor's workspace, errs.RevisionConflict with the current
// revision when the task changed since the caller read it.
func (s *Service) Transition(ctx context.Context, actor tenancy.Actor, in TransitionInput) (Task, error) {
	const op = "task.Transition"
	// Shape first, without the database (architecture/02-modules.md §2.6).
	switch {
	case in.TaskID == uuid.Nil:
		return Task{}, errs.E(errs.Invalid, op, map[string]string{"field": "task_id", "rule": "required"}, nil)
	case !in.To.Valid():
		return Task{}, errs.E(errs.Invalid, op, map[string]string{"field": "to", "rule": "unknown_state"}, nil)
	case in.ExpectedRevision < 1:
		return Task{}, errs.E(errs.Invalid, op, map[string]string{"field": "expected_revision", "rule": "min_1"}, nil)
	}
	if rule := reasonRule(in.Reason, false); rule != "" {
		return Task{}, errs.E(errs.Invalid, op, map[string]string{"field": "reason", "rule": rule}, nil)
	}
	// Moves into done and cancelled are human-only from every state; reopening
	// depends on the current state and is checked after the read.
	if in.To == StateDone || in.To == StateCancelled {
		if err := tenancy.RequireKind(op, actor, tenancy.KindHuman); err != nil {
			return Task{}, err
		}
	}

	now := s.clock.Now()
	var out Task
	err := postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		current, err := GetTx(ctx, tx, actor.WorkspaceID, in.TaskID)
		if err != nil {
			return err
		}
		if err := CheckExpectedRevision(current.Revision, in.ExpectedRevision); err != nil {
			return err
		}
		if err := CheckTransition(current.State, in.To, actor.Kind, in.Reason); err != nil {
			return err
		}
		// The read above saw the expected revision, and every state change
		// advances the revision, so current.State is the state at that revision.
		// The conditional update re-checks both under the row lock.
		out, err = updateState(ctx, tx, actor.WorkspaceID, in.TaskID, current.State, in.To, in.ExpectedRevision, now)
		if errors.Is(err, pgx.ErrNoRows) {
			return classifyLostUpdate(ctx, tx, op, actor.WorkspaceID, in)
		}
		if err != nil {
			return mapWriteError(op, err)
		}
		return mapWriteError(op, insertTransition(ctx, tx, actor.WorkspaceID, transitionRow{
			TaskID: in.TaskID, Revision: out.Revision, From: current.State, To: in.To, Reason: in.Reason,
			ActorID: actor.PrincipalID, At: now}))
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}

// classifyLostUpdate re-reads a task whose conditional update matched no row
// (SQL-LOCK-02): it is gone from the workspace, or another writer advanced it.
func classifyLostUpdate(ctx context.Context, tx pgx.Tx, op string, workspaceID uuid.UUID, in TransitionInput) error {
	current, err := GetTx(ctx, tx, workspaceID, in.TaskID)
	if err != nil {
		return err
	}
	return errs.E(errs.RevisionConflict, op, map[string]string{
		"expected_revision": strconv.FormatInt(in.ExpectedRevision, 10),
		"current_revision":  strconv.FormatInt(current.Revision, 10),
	}, nil)
}

// AddSubjectInput declares that a task depends on a decision subject.
type AddSubjectInput struct {
	TaskID         uuid.UUID
	SubjectKey     string
	IdempotencyKey string
}

// AddSubject records that a task of the actor's workspace depends on a
// subject. The subject need not have a decision record yet.
//
// A retry with the same IdempotencyKey and request succeeds without adding
// anything.
//
// Errors: errs.Invalid for a missing task ID, a malformed subject key or
// idempotency key; errs.Forbidden for an actor of an unknown kind;
// errs.NotFound for a task outside the workspace; errs.Conflict when the
// subject was already added under another key; errs.IdempotencyConflict for a
// key reused with a different request; errs.Unavailable when the database
// cannot be reached.
func (s *Service) AddSubject(ctx context.Context, actor tenancy.Actor, in AddSubjectInput) error {
	const op = "task.AddSubject"
	switch {
	case in.TaskID == uuid.Nil:
		return errs.E(errs.Invalid, op, map[string]string{"field": "task_id", "rule": "required"}, nil)
	case !subjectKeyFormat.MatchString(in.SubjectKey):
		return errs.E(errs.Invalid, op, map[string]string{"field": "subject_key", "rule": "format"}, nil)
	}
	if err := idempotency.CheckKey(op, in.IdempotencyKey); err != nil {
		return err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService); err != nil {
		return err
	}
	now := s.clock.Now()
	scope := idempotency.Scope{WorkspaceID: actor.WorkspaceID, PrincipalID: actor.PrincipalID, Operation: opAddSubject, Key: in.IdempotencyKey}
	hash := hashing.Sum(tagAddSubject, addSubjectRequest{TaskID: in.TaskID, SubjectKey: in.SubjectKey})
	return postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, _, err := idempotency.Do(ctx, tx, scope, hash, now, func() (string, error) {
			return in.TaskID.String(), mapWriteError(op, insertSubject(ctx, tx, actor.WorkspaceID, in.TaskID, in.SubjectKey, actor.PrincipalID, now))
		})
		return err
	})
}
