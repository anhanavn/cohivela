package task

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// GetTx reads a task of the workspace inside the caller's transaction. A task
// that does not exist, or exists in another workspace, is errs.NotFound
// (SQL-ERR-05).
func GetTx(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID) (Task, error) {
	const op = "task.GetTx"
	t, err := scanTask(tx.QueryRow(ctx, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id = $1 AND id = $2`,
		workspaceID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, errs.E(errs.NotFound, op, map[string]string{"task_id": id.String()}, err)
	}
	if err != nil {
		return Task{}, postgres.Classify(op, err)
	}
	return t, nil
}

// SubjectsOf lists the subject keys a task of the workspace depends on, in key
// order. A task without subjects, or not in the workspace, has none.
func SubjectsOf(ctx context.Context, tx postgres.DBTX, workspaceID, taskID uuid.UUID) ([]string, error) {
	const op = "task.SubjectsOf"
	rows, err := tx.Query(ctx, `SELECT subject_key FROM task_subjects
		WHERE workspace_id = $1 AND task_id = $2 ORDER BY subject_key COLLATE "C"`, workspaceID, taskID)
	if err != nil {
		return nil, postgres.Classify(op, err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, postgres.Classify(op, err)
	}
	return keys, nil
}
