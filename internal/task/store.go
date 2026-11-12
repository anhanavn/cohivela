package task

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Constraint names from migration 00002 that a write can reach once the
// service has validated its input (SQL-ERR-01, SQL-ERR-04). The check
// constraints mirror service validation, and the transition primary key is
// guarded by the conditional update, so they reach only the fallback.
const (
	conTasksOwnerKind     = "tasks_owner_kind_fk"
	conTasksAssignee      = "tasks_assignee_fk"
	conTasksCreatedBy     = "tasks_created_by_fk"
	conSubjectsPkey       = "task_subjects_pkey"
	conSubjectsTask       = "task_subjects_task_fk"
	conSubjectsAddedBy    = "task_subjects_added_by_fk"
	conTransitionsActor   = "task_transitions_actor_fk"
	conTransitionsTaskRef = "task_transitions_task_fk"
)

// mapWriteError maps violations by constraint name (architecture/04-data-model.md
// §4.9), then falls back to postgres.Classify.
func mapWriteError(op string, err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return postgres.Classify(op, err)
	}
	field := func(kind errs.Kind, name, rule string) error {
		return errs.E(kind, op, map[string]string{"field": name, "rule": rule}, err)
	}
	switch pgErr.ConstraintName {
	case conTasksOwnerKind:
		return field(errs.Invalid, "owner_id", "human_principal_in_workspace")
	case conTasksAssignee:
		return field(errs.Invalid, "assignee_id", "principal_in_workspace")
	case conTasksCreatedBy, conSubjectsAddedBy, conTransitionsActor:
		return field(errs.Invalid, "actor", "principal_in_workspace")
	case conSubjectsTask, conTransitionsTaskRef:
		return errs.E(errs.NotFound, op, map[string]string{"rule": "no_such_task"}, err)
	case conSubjectsPkey:
		return field(errs.Conflict, "subject_key", "already_added")
	}
	return postgres.Classify(op, err)
}

const taskColumns = `workspace_id, id, title, objective, kind, state, owner_id, assignee_id, revision,
	created_by, created_at, updated_at`

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(&t.WorkspaceID, &t.ID, &t.Title, &t.Objective, &t.Kind, &t.State, &t.OwnerID, &t.AssigneeID,
		&t.Revision, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt)
	// pgx returns timestamptz in time.Local; the domain uses UTC (§7.6).
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	return t, err
}

func insertTask(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, t Task) error {
	_, err := tx.Exec(ctx, `INSERT INTO tasks (workspace_id, id, title, objective, kind, state, owner_id, assignee_id,
		revision, created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		workspaceID, t.ID, t.Title, t.Objective, t.Kind, t.State, t.OwnerID, t.AssigneeID, t.Revision,
		t.CreatedBy, t.CreatedAt, t.UpdatedAt)
	return err
}

// transitionRow is one row of the append-only log; From is "" for the creation
// row and Reason "" when no reason was given, both stored as NULL.
type transitionRow struct {
	TaskID   uuid.UUID
	Revision int64
	From, To State
	Reason   string
	ActorID  uuid.UUID
	At       time.Time
}

func insertTransition(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, r transitionRow) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, reason, actor_id, at)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, NULLIF($6, ''), $7, $8)`,
		workspaceID, r.TaskID, r.Revision, string(r.From), r.To, r.Reason, r.ActorID, r.At)
	return err
}

// updateState is the conditional write of SQL-LOCK-01: it changes the task only
// if it is still at the expected revision and state, and advances the revision
// in the same statement. pgx.ErrNoRows means another writer got there first or
// the task does not exist; the caller re-reads to tell which (SQL-LOCK-02).
func updateState(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID, from, to State,
	expected int64, now time.Time) (Task, error) {
	return scanTask(tx.QueryRow(ctx, `UPDATE tasks SET state = $5, revision = revision + 1, updated_at = $6
		WHERE workspace_id = $1 AND id = $2 AND revision = $3 AND state = $4
		RETURNING `+taskColumns, workspaceID, id, expected, from, to, now))
}

func insertSubject(ctx context.Context, tx postgres.DBTX, workspaceID, taskID uuid.UUID, subjectKey string,
	addedBy uuid.UUID, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
		VALUES ($1, $2, $3, $4, $5)`, workspaceID, taskID, subjectKey, addedBy, at)
	return err
}
