package task_test

// Schema tests for the task tables (architecture/04-data-model.md §4.6).
// Setup rows come from the services (TEST-DB-05); the statements under test are
// raw SQL because they test the constraints and grants beneath the service
// (TEST-DB-08, TEST-NEG-05, TEST-NEG-06), each in a rolled-back transaction as
// the application role.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// world is the setup every case starts from: two workspaces, a human and an
// agent in the first, a human in the second, and one task in each.
type world struct {
	ws1, ws2       string
	human1, agent1 string
	human2         string
	task1, task2   string
}

func newWorld(t testing.TB, env tenancytest.Env) world {
	t.Helper()
	ws1, human1 := env.Workspace(t)
	ws2, human2 := env.Workspace(t)
	agent1 := env.Principal(t, human1, tenancy.KindAgent)
	w := world{ws1: ws1.ID.String(), ws2: ws2.ID.String(), human1: human1.PrincipalID.String(),
		agent1: agent1.PrincipalID.String(), human2: human2.PrincipalID.String()}
	w.task1, w.task2 = insertTask(t, env, human1), insertTask(t, env, human2)
	return w
}

// insertTask creates a task owned by human through the task service.
func insertTask(t testing.TB, env tenancytest.Env, human tenancy.Actor) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tk, err := task.NewService(env.Pool, env.Clock, env.IDs).Create(ctx, human, task.CreateInput{IdempotencyKey: tenancytest.NewKey(),
		Title: "Test task", Objective: "Test objective", Kind: task.KindEngineering, OwnerID: human.PrincipalID})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return tk.ID.String()
}

// taskStmt inserts a valid task into the first workspace of a fresh world,
// after change has replaced some of its column values.
func taskStmt(env tenancytest.Env, change func(w world, row map[string]any)) func(context.Context, testing.TB) (string, []any) {
	return func(ctx context.Context, t testing.TB) (string, []any) {
		w := newWorld(t, env)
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
func transitionStmt(env tenancytest.Env, revision int64, from, to any, reason any) func(context.Context, testing.TB) (string, []any) {
	return func(ctx context.Context, t testing.TB) (string, []any) {
		w := newWorld(t, env)
		return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, reason, actor_id, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now())`, []any{w.ws1, w.task1, revision, from, to, reason, w.human1}
	}
}

// subjectStmt adds subject to the first task.
func subjectStmt(env tenancytest.Env, subject string) func(context.Context, testing.TB) (string, []any) {
	return func(ctx context.Context, t testing.TB) (string, []any) {
		w := newWorld(t, env)
		return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
			VALUES ($1, $2, $3, $4, now())`, []any{w.ws1, w.task1, subject, w.agent1}
	}
}

// taskViolations lists one or more violating statements per constraint.
func taskViolations(env tenancytest.Env) []pt.Violation {
	long := strings.Repeat("é", 4097) // 4,097 characters, 8,194 bytes
	return []pt.Violation{
		{Name: "duplicate id", Constraint: "tasks_pkey", Code: pt.CodeUniqueViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["id"] = w.task1 })},
		{Name: "empty title", Constraint: "tasks_title_check", Code: pt.CodeCheckViolation, Setup: taskStmt(env, set("title", ""))},
		{Name: "title over 200 characters", Constraint: "tasks_title_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(env, set("title", strings.Repeat("é", 201)))},
		{Name: "empty objective", Constraint: "tasks_objective_check", Code: pt.CodeCheckViolation, Setup: taskStmt(env, set("objective", ""))},
		{Name: "objective over 8192 bytes", Constraint: "tasks_objective_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(env, set("objective", long))},
		{Name: "unknown kind", Constraint: "tasks_kind_check", Code: pt.CodeCheckViolation, Setup: taskStmt(env, set("kind", "chore"))},
		{Name: "unknown state", Constraint: "tasks_state_check", Code: pt.CodeCheckViolation, Setup: taskStmt(env, set("state", "doing"))},
		{Name: "owner kind other than human", Constraint: "tasks_owner_kind_check", Code: pt.CodeCheckViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["owner_kind"], row["owner_id"] = "agent", w.agent1 })},
		{Name: "revision zero", Constraint: "tasks_revision_check", Code: pt.CodeCheckViolation, Setup: taskStmt(env, set("revision", int64(0)))},
		{Name: "owner is an agent", Constraint: "tasks_owner_kind_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["owner_id"] = w.agent1 })},
		{Name: "owner in another workspace", Constraint: "tasks_owner_kind_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["owner_id"] = w.human2 })},
		{Name: "assignee in another workspace", Constraint: "tasks_assignee_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["assignee_id"] = w.human2 })},
		{Name: "creator in another workspace", Constraint: "tasks_created_by_fk", Code: pt.CodeForeignKeyViolation,
			Setup: taskStmt(env, func(w world, row map[string]any) { row["created_by"] = w.human2 })},

		{Name: "duplicate revision", Constraint: "task_transitions_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				// The service wrote revision 1 when it created the task.
				return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, reason, actor_id, at)
					VALUES ($1, $2, 1, NULL, 'backlog', NULL, $3, now())`, []any{w.ws1, w.task1, w.human1}
			}},
		{Name: "revision zero", Constraint: "task_transitions_revision_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 0, "backlog", "ready", nil)},
		{Name: "creation row with a from state", Constraint: "task_transitions_creation_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 1, "backlog", "ready", nil)},
		{Name: "later row without a from state", Constraint: "task_transitions_creation_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, nil, "ready", nil)},
		{Name: "unknown from state", Constraint: "task_transitions_from_state_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "doing", "ready", nil)},
		{Name: "unknown to state", Constraint: "task_transitions_to_state_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "backlog", "doing", nil)},
		{Name: "empty reason", Constraint: "task_transitions_reason_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "ready", "blocked", "")},
		{Name: "reason over 8192 bytes", Constraint: "task_transitions_reason_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "ready", "blocked", long)},
		{Name: "blocking without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "ready", "blocked", nil)},
		{Name: "cancelling without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "backlog", "cancelled", nil)},
		{Name: "reopening done without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "done", "ready", nil)},
		{Name: "reopening cancelled without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "cancelled", "ready", nil)},
		{Name: "back from review without a reason", Constraint: "task_transitions_reason_required_check", Code: pt.CodeCheckViolation,
			Setup: transitionStmt(env, 2, "in_review", "in_progress", nil)},
		{Name: "task in another workspace", Constraint: "task_transitions_task_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
					VALUES ($1, $2, 2, 'backlog', 'ready', $3, now())`, []any{w.ws1, w.task2, w.human1}
			}},
		{Name: "actor in another workspace", Constraint: "task_transitions_actor_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				return `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
					VALUES ($1, $2, 2, 'backlog', 'ready', $3, now())`, []any{w.ws1, w.task1, w.human2}
			}},

		{Name: "duplicate subject", Constraint: "task_subjects_pkey", Code: pt.CodeUniqueViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'contract:reserve-ip', $3, now()), ($1, $2, 'contract:reserve-ip', $4, now())`,
					[]any{w.ws1, w.task1, w.human1, w.agent1}
			}},
		{Name: "empty subject key", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt(env, "")},
		{Name: "subject key over 128 characters", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation,
			Setup: subjectStmt(env, strings.Repeat("k", 129))},
		{Name: "subject key upper case", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt(env, "Billing")},
		{Name: "subject key with equals sign", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt(env, "a=b")},
		{Name: "subject key with newline", Constraint: "task_subjects_subject_key_check", Code: pt.CodeCheckViolation, Setup: subjectStmt(env, "a\nb")},
		{Name: "task in another workspace", Constraint: "task_subjects_task_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'billing', $3, now())`, []any{w.ws1, w.task2, w.human1}
			}},
		{Name: "added by a principal in another workspace", Constraint: "task_subjects_added_by_fk", Code: pt.CodeForeignKeyViolation,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				w := newWorld(t, env)
				return `INSERT INTO task_subjects (workspace_id, task_id, subject_key, added_by, added_at)
					VALUES ($1, $2, 'billing', $3, now())`, []any{w.ws1, w.task1, w.human2}
			}},
	}
}

func TestIntegrationTaskConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunViolations(t, env.Pool, taskViolations(env))
}

func TestIntegrationTaskConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunAllowed(t, env.Pool, []pt.Allowed{
		{Name: "title of 200 multibyte characters", Setup: taskStmt(env, set("title", strings.Repeat("é", 200)))},
		{Name: "objective of 8192 bytes", Setup: taskStmt(env, set("objective", strings.Repeat("é", 4096)))},
		{Name: "no assignee", Setup: taskStmt(env, set("assignee_id", nil))},
		{Name: "agent assignee in the same workspace", Setup: taskStmt(env, func(w world, row map[string]any) { row["assignee_id"] = w.agent1 })},
		{Name: "move without a reason where none is required", Setup: transitionStmt(env, 2, "backlog", "ready", nil)},
		{Name: "reason of 8192 bytes", Setup: transitionStmt(env, 2, "ready", "blocked", strings.Repeat("é", 4096))},
		{Name: "subject key of 128 characters from the full alphabet",
			Setup: subjectStmt(env, "contract:reserve-ip/v1.2_"+strings.Repeat("z", 103))},
		{Name: "subject key with no decision record", Setup: subjectStmt(env, "billing")},
	})
}

// TestIntegrationTaskConstraintsAreAllTested fails when a constraint on a task
// table has no violating case above.
func TestIntegrationTaskConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RequireConstraintsCovered(t, env.Pool, []string{"tasks", "task_transitions", "task_subjects"}, taskViolations(env), map[string]string{
		"tasks_workspace_id_id": "contains the primary key; target of the transition and subject foreign keys, proven by their tests",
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
	env := tenancytest.NewEnv(t)
	pool := env.Pool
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
			w := newWorld(t, env)
			pt.InRollbackTx(t, pool, pt.WorkspaceOf(t, []any{w.ws1}), func(ctx context.Context, tx pgx.Tx) {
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
		w := newWorld(t, env)
		pt.InRollbackTx(t, pool, pt.WorkspaceOf(t, []any{w.ws1}), func(ctx context.Context, tx pgx.Tx) {
			tag, err := tx.Exec(ctx, `UPDATE tasks SET state = 'ready', assignee_id = $3, revision = revision + 1, updated_at = now()
				WHERE workspace_id = $1 AND id = $2`, w.ws1, w.task1, w.agent1)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("update = (%v rows, %v), want (1, nil)", tag.RowsAffected(), err)
			}
		})
	})
}
