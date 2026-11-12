package task_test

// Schema tests for the task tables (architecture/04-data-model.md §4.6).
// They use raw SQL because they test the constraints and grants beneath the
// service (TEST-DB-08, TEST-NEG-05, TEST-NEG-06); every statement runs in a
// rolled-back transaction as the application role.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// world is the setup every case starts from: two workspaces, a human and an
// agent in the first, a human in the second, and one task in each.
type world struct {
	ws1, ws2       string
	human1, agent1 string
	human2         string
	task1, task2   string
}

func newWorld(ctx context.Context, t testing.TB, tx pgx.Tx) world {
	t.Helper()
	var w world
	w.ws1, w.ws2 = insertWorkspace(ctx, t, tx), insertWorkspace(ctx, t, tx)
	w.human1 = insertPrincipal(ctx, t, tx, w.ws1, "human")
	w.agent1 = insertPrincipal(ctx, t, tx, w.ws1, "agent")
	w.human2 = insertPrincipal(ctx, t, tx, w.ws2, "human")
	w.task1 = insertTask(ctx, t, tx, w.ws1, w.human1)
	w.task2 = insertTask(ctx, t, tx, w.ws2, w.human2)
	return w
}

func insertWorkspace(ctx context.Context, t testing.TB, tx pgx.Tx) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO workspaces (id, slug, name, created_at)
		VALUES (uuidv7(), uuidv7()::text, 'Test workspace', now()) RETURNING id::text`).Scan(&id)
	if err != nil {
		t.Fatalf("insert workspace: %v", err)
	}
	return id
}

func insertPrincipal(ctx context.Context, t testing.TB, tx pgx.Tx, workspaceID, kind string) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO principals (workspace_id, id, kind, handle, display_name, created_at)
		VALUES ($1, uuidv7(), $2, uuidv7()::text, 'Test principal', now()) RETURNING id::text`,
		workspaceID, kind).Scan(&id)
	if err != nil {
		t.Fatalf("insert principal: %v", err)
	}
	return id
}

func insertTask(ctx context.Context, t testing.TB, tx pgx.Tx, workspaceID, ownerID string) string {
	t.Helper()
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO tasks (workspace_id, id, title, objective, kind, state, owner_id, created_by, created_at, updated_at)
		VALUES ($1, uuidv7(), 'Test task', 'Test objective', 'engineering', 'backlog', $2, $2, now(), now()) RETURNING id::text`,
		workspaceID, ownerID).Scan(&id)
	if err != nil {
		t.Fatalf("insert task: %v", err)
	}
	return id
}

// taskStmt inserts a valid task into the first workspace of a fresh world,
// after change has replaced some of its column values.
func taskStmt(change func(w world, row map[string]any)) func(context.Context, testing.TB, pgx.Tx) (string, []any) {
	return func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
		w := newWorld(ctx, t, tx)
		row := map[string]any{
			"id": nil, "title": "Title", "objective": "Objective", "kind": "research", "state": "ready",
			"owner_id": w.human1, "owner_kind": "human", "assignee_id": nil, "revision": int64(1), "created_by": w.agent1,
		}
		change(w, row)
		return `INSERT INTO tasks (workspace_id, id, title, objective, kind, state, owner_id, owner_kind, assignee_id, revision, created_by, created_at, updated_at)
			VALUES ($1, coalesce($2::uuid, uuidv7()), $3, $4, $5, $6, $7, $8, $9, $10, $11, now(), now())`,
			[]any{w.ws1, row["id"], row["title"], row["objective"], row["kind"], row["state"], row["owner_id"],
				row["owner_kind"], row["assignee_id"], row["revision"], row["created_by"]}
	}
}

// set returns a change that sets one column to a fixed value.
func set(column string, value any) func(world, map[string]any) {
	return func(_ world, row map[string]any) { row[column] = value }
}

// transitionStmt inserts a transition of the first task; reason nil is NULL.
func transitionStmt(revision int64, from, to any, reason any) func(context.Context, testing.TB, pgx.Tx) (string, []any) {
	return func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
		w := newWorld(ctx, t, tx)
		return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, reason, actor_id, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now())`, []any{w.ws1, w.task1, revision, from, to, reason, w.human1}
	}
}

// subjectStmt adds subject to the first task.
func subjectStmt(subject string) func(context.Context, testing.TB, pgx.Tx) (string, []any) {
	return func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
		w := newWorld(ctx, t, tx)
		return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
			VALUES ($1, $2, $3, $4, now())`, []any{w.ws1, w.task1, subject, w.agent1}
	}
}

func TestIntegrationTaskConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	long := strings.Repeat("é", 4097) // 4,097 characters, 8,194 bytes

	pt.RunViolations(t, pool, []pt.Violation{
		{Name: "duplicate id", Constraint: "tasks_pkey", Code: pt.CodeUniqueViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["id"] = w.task1 })},
		{Name: "empty title", Constraint: "tasks_title_check", Code: pt.CodeCheckViolation, Setup: taskStmt(set("title", ""))},
		{Name: "title over 200 characters", Constraint: "tasks_title_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(set("title", strings.Repeat("é", 201)))},
		{Name: "empty objective", Constraint: "tasks_objective_check", Code: pt.CodeCheckViolation, Setup: taskStmt(set("objective", ""))},
		{Name: "objective over 8192 bytes", Constraint: "tasks_objective_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(set("objective", long))},
		{Name: "unknown kind", Constraint: "tasks_kind_check", Code: pt.CodeCheckViolation, Setup: taskStmt(set("kind", "chore"))},
		{Name: "unknown state", Constraint: "tasks_state_check", Code: pt.CodeCheckViolation, Setup: taskStmt(set("state", "doing"))},
		{Name: "owner kind other than human", Constraint: "tasks_owner_kind_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["owner_kind"], row["owner_id"] = "agent", w.agent1 })},
		{Name: "revision zero", Constraint: "tasks_revision_check", Code: pt.CodeCheckViolation, Setup: taskStmt(set("revision", int64(0)))},
		{Name: "owner is an agent", Constraint: "tasks_owner_kind_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["owner_id"] = w.agent1 })},
		{Name: "owner in another workspace", Constraint: "tasks_owner_kind_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["owner_id"] = w.human2 })},
		{Name: "assignee in another workspace", Constraint: "tasks_assignee_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["assignee_id"] = w.human2 })},
		{Name: "creator in another workspace", Constraint: "tasks_created_by_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(func(w world, row map[string]any) { row["created_by"] = w.human2 })},

		{Name: "duplicate revision", Constraint: "task_transitions_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				const ins = `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, reason, actor_id, at)
					VALUES ($1, $2, 2, 'backlog', 'ready', NULL, $3, now())`
				if _, err := tx.Exec(ctx, ins, w.ws1, w.task1, w.agent1); err != nil {
					t.Fatalf("first transition: %v", err)
				}
				return ins, []any{w.ws1, w.task1, w.human1}
			}},
		{Name: "revision zero", Constraint: "task_transitions_revision_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(0, "backlog", "ready", nil)},
		{Name: "creation row with a from state", Constraint: "task_transitions_creation_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(1, "backlog", "ready", nil)},
		{Name: "later row without a from state", Constraint: "task_transitions_creation_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, nil, "ready", nil)},
		{Name: "unknown from state", Constraint: "task_transitions_from_state_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "doing", "ready", nil)},
		{Name: "unknown to state", Constraint: "task_transitions_to_state_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "backlog", "doing", nil)},
		{Name: "empty reason", Constraint: "task_transitions_reason_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "ready", "blocked", "")},
		{Name: "reason over 8192 bytes", Constraint: "task_transitions_reason_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "ready", "blocked", long)},
		{Name: "blocking without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "ready", "blocked", nil)},
		{Name: "cancelling without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "backlog", "cancelled", nil)},
		{Name: "reopening done without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "done", "ready", nil)},
		{Name: "reopening cancelled without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "cancelled", "ready", nil)},
		{Name: "back from review without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(2, "in_review", "in_progress", nil)},
		{Name: "task in another workspace", Constraint: "task_transitions_task_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
					VALUES ($1, $2, 2, 'backlog', 'ready', $3, now())`, []any{w.ws1, w.task2, w.human1}
			}},
		{Name: "actor in another workspace", Constraint: "task_transitions_actor_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
					VALUES ($1, $2, 2, 'backlog', 'ready', $3, now())`, []any{w.ws1, w.task1, w.human2}
			}},

		{Name: "duplicate subject", Constraint: "task_subjects_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				const ins = `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'contract:reserve-ip', $3, now())`
				if _, err := tx.Exec(ctx, ins, w.ws1, w.task1, w.human1); err != nil {
					t.Fatalf("first subject: %v", err)
				}
				return ins, []any{w.ws1, w.task1, w.agent1}
			}},
		{Name: "empty subject key", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt("")},
		{Name: "subject key over 128 characters", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation,
			Setup: subjectStmt(strings.Repeat("k", 129))},
		{Name: "subject key upper case", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt("Billing")},
		{Name: "subject key with equals sign", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt("a=b")},
		{Name: "subject key with newline", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt("a\nb")},
		{Name: "task in another workspace", Constraint: "task_subjects_task_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'billing', $3, now())`, []any{w.ws1, w.task2, w.human1}
			}},
		{Name: "added by a principal in another workspace", Constraint: "task_subjects_added_by_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
				w := newWorld(ctx, t, tx)
				return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'billing', $3, now())`, []any{w.ws1, w.task1, w.human2}
			}},
	})
}

func TestIntegrationTaskConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RunAllowed(t, pool, []pt.Allowed{
		{Name: "title of 200 multibyte characters", Setup: taskStmt(set("title", strings.Repeat("é", 200)))},
		{Name: "objective of 8192 bytes", Setup: taskStmt(set("objective", strings.Repeat("é", 4096)))},
		{Name: "no assignee", Setup: taskStmt(set("assignee_id", nil))},
		{Name: "agent assignee in the same workspace", Setup: taskStmt(func(w world, row map[string]any) { row["assignee_id"] = w.agent1 })},
		{Name: "move without a reason where none is required", Setup: transitionStmt(2, "backlog", "ready", nil)},
		{Name: "reason of 8192 bytes", Setup: transitionStmt(2, "ready", "blocked", strings.Repeat("é", 4096))},
		{Name: "creation row", Setup: func(ctx context.Context, t testing.TB, tx pgx.Tx) (string, []any) {
			w := newWorld(ctx, t, tx)
			return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
				VALUES ($1, $2, 1, NULL, 'backlog', $3, now())`, []any{w.ws1, w.task1, w.agent1}
		}},
		{Name: "subject key of 128 characters from the full alphabet",
			Setup: subjectStmt("contract:reserve-ip/v1.2_" + strings.Repeat("z", 103))},
		{Name: "subject key with no decision record", Setup: subjectStmt("billing")},
	})
}

// TestIntegrationTaskConstraintsAreAllTested fails when a constraint is added
// without a violating test above. tasks_workspace_id_id contains the primary
// key, so no row can violate it alone; it is the target of the transition and
// subject foreign keys tested above.
func TestIntegrationTaskConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RequireConstraintsCovered(t, pool, []string{"tasks", "task_transitions", "task_subjects"}, []string{
		"tasks_pkey", "tasks_workspace_id_id", "tasks_title_check", "tasks_objective_check", "tasks_kind_check",
		"tasks_state_check", "tasks_owner_kind_check", "tasks_revision_check", "tasks_owner_kind_fk",
		"tasks_assignee_fk", "tasks_created_by_fk",
		"task_transitions_pkey", "task_transitions_revision_check", "task_transitions_creation_check",
		"task_transitions_from_state_check", "task_transitions_to_state_check", "task_transitions_reason_check",
		"task_transitions_reason_required_check", "task_transitions_task_fk", "task_transitions_actor_fk",
		"task_subjects_pkey", "task_subjects_subject_key_check", "task_subjects_task_fk", "task_subjects_added_by_fk",
	})
}

func TestIntegrationTaskGrantsFollowTheMutableColumns(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	pt.RequireAppGrants(t, pool, map[string][]string{
		"tasks":            {"INSERT", "SELECT", "UPDATE(assignee_id)", "UPDATE(revision)", "UPDATE(state)", "UPDATE(updated_at)"},
		"task_transitions": {"INSERT", "SELECT"},
		"task_subjects":    {"INSERT", "SELECT"},
	})
}

func TestIntegrationAppRoleCannotChangeTaskHistory(t *testing.T) {
	t.Parallel()
	pool := pt.Pool(t, pt.URL(t))
	denied := []struct{ name, sql string }{ // $1 workspace, $2 task
		{"change a task's title", `UPDATE tasks SET title = 'Renamed' WHERE workspace_id = $1 AND id = $2`},
		{"change a task's owner", `UPDATE tasks SET owner_id = owner_id WHERE workspace_id = $1 AND id = $2`},
		{"rewrite a transition", `UPDATE task_transitions SET reason = 'Rewritten' WHERE workspace_id = $1 AND task_id = $2`},
		{"rewrite a subject", `UPDATE task_subjects SET subject_key = 'other' WHERE workspace_id = $1 AND task_id = $2`},
		{"delete a task", `DELETE FROM tasks WHERE workspace_id = $1 AND id = $2`},
		{"delete a transition", `DELETE FROM task_transitions WHERE workspace_id = $1 AND task_id = $2`},
		{"delete a subject", `DELETE FROM task_subjects WHERE workspace_id = $1 AND task_id = $2`},
		{"truncate transitions", `TRUNCATE task_transitions`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			pt.InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
				w := newWorld(ctx, t, tx)
				args := []any{w.ws1, w.task1}
				if !strings.Contains(d.sql, "$1") {
					args = nil
				}
				_, err := tx.Exec(ctx, d.sql, args...)
				pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
			})
		})
	}

	t.Run("update the mutable task columns", func(t *testing.T) {
		t.Parallel()
		pt.InRollbackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
			w := newWorld(ctx, t, tx)
			tag, err := tx.Exec(ctx, `UPDATE tasks SET state = 'ready', assignee_id = $3, revision = revision + 1, updated_at = now()
				WHERE workspace_id = $1 AND id = $2`, w.ws1, w.task1, w.agent1)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("update = (%v rows, %v), want (1, nil)", tag.RowsAffected(), err)
			}
		})
	})
}
