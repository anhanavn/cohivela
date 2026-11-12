package task

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Limits of architecture/07-cross-cutting.md §7.9; migration 00002 mirrors them.
const (
	MaxTitleChars     = 200
	MaxObjectiveBytes = 8192
)

// subjectKeyFormat is the subject-key format of architecture/03-domain-model.md §3.4.
var subjectKeyFormat = regexp.MustCompile(`^[a-z0-9._:/-]{1,128}$`)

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
	Title      string
	Objective  string
	Kind       Kind
	OwnerID    uuid.UUID
	AssigneeID *uuid.UUID
}

// Create creates a task in state backlog at revision 1 and writes its creation
// row to the transition log in the same transaction. Every principal kind may
// create tasks (architecture/03-domain-model.md §3.7).
func (s *Service) Create(ctx context.Context, actor tenancy.Actor, in CreateInput) (Task, error) {
	const op = "task.Create"
	if err := checkCreate(op, in); err != nil {
		return Task{}, err
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService); err != nil {
		return Task{}, err
	}

	now := s.clock.Now()
	t := Task{WorkspaceID: actor.WorkspaceID, ID: s.ids.New(), Title: in.Title, Objective: in.Objective, Kind: in.Kind,
		State: StateBacklog, OwnerID: in.OwnerID, AssigneeID: in.AssigneeID, Revision: 1,
		CreatedBy: actor.PrincipalID, CreatedAt: now, UpdatedAt: now}
	err := postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := insertTask(ctx, tx, actor.WorkspaceID, t); err != nil {
			return mapWriteError(op, err)
		}
		return mapWriteError(op, insertTransition(ctx, tx, actor.WorkspaceID, transitionRow{
			TaskID: t.ID, Revision: 1, To: StateBacklog, ActorID: actor.PrincipalID, At: now}))
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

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

// Get returns a task of the actor's workspace; any other task is errs.NotFound.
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
	TaskID     uuid.UUID
	SubjectKey string
}

// AddSubject records that a task of the actor's workspace depends on a
// subject. The subject need not have a decision record yet. Adding the same
// subject twice is errs.Conflict; a task outside the workspace is errs.NotFound.
func (s *Service) AddSubject(ctx context.Context, actor tenancy.Actor, in AddSubjectInput) error {
	const op = "task.AddSubject"
	switch {
	case in.TaskID == uuid.Nil:
		return errs.E(errs.Invalid, op, map[string]string{"field": "task_id", "rule": "required"}, nil)
	case !subjectKeyFormat.MatchString(in.SubjectKey):
		return errs.E(errs.Invalid, op, map[string]string{"field": "subject_key", "rule": "format"}, nil)
	}
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindAgent, tenancy.KindService); err != nil {
		return err
	}
	now := s.clock.Now()
	return postgres.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		return mapWriteError(op, insertSubject(ctx, tx, actor.WorkspaceID, in.TaskID, in.SubjectKey, actor.PrincipalID, now))
	})
}
