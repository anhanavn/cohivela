package task_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// canary marks content; it must never appear in an error (TEST-NEG-08).
const canary = "canary-task-content-9"

// fixture is one workspace with a human, an agent and a service, and a second
// workspace with its own human.
type fixture struct {
	env                   tenancytest.Env
	tasks                 *task.Service
	human, agent, service tenancy.Actor
	otherHuman            tenancy.Actor
}

func newFixture(t testing.TB) fixture {
	t.Helper()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, other := env.Workspace(t)
	return fixture{
		env: env, tasks: task.NewService(env.Pool, env.Clock, env.IDs),
		human: human, agent: env.Principal(t, human, tenancy.KindAgent),
		service: env.Principal(t, human, tenancy.KindService), otherHuman: other,
	}
}

func (f fixture) create(t testing.TB, actor tenancy.Actor) task.Task {
	t.Helper()
	tk, err := f.tasks.Create(postgrestest.Context(t), actor, task.CreateInput{IdempotencyKey: tenancytest.NewKey(),
		Title: "Reserve IPs", Objective: "Reserve addresses for the new cluster", Kind: task.KindEngineering, OwnerID: f.human.PrincipalID,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return tk
}

// counts returns the tasks and transition rows of a workspace: assertion-only SELECTs (TEST-DB-08).
func (f fixture) counts(t testing.TB, workspaceID uuid.UUID) (tasks, transitions int) {
	t.Helper()
	err := postgrestest.In(f.env.Pool, workspaceID).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM tasks WHERE workspace_id = $1),
		(SELECT count(*) FROM task_transitions WHERE workspace_id = $1)`, workspaceID).Scan(&tasks, &transitions)
	if err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return tasks, transitions
}

// claims counts the idempotency claims of a workspace: an assertion-only SELECT.
func (f fixture) claims(t testing.TB, workspaceID uuid.UUID) int {
	t.Helper()
	var n int
	if err := postgrestest.In(f.env.Pool, workspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1`, workspaceID).Scan(&n); err != nil {
		t.Fatalf("count claims: %v", err)
	}
	return n
}

func requireKind(t testing.TB, err error, kind errs.Kind, detail string) {
	t.Helper()
	if errs.KindOf(err) != kind {
		t.Fatalf("error = %v, want kind %q", err, kind)
	}
	if detail != "" && !strings.Contains(err.Error(), detail) {
		t.Errorf("error = %v, want detail %s", err, detail)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error = %v leaks content", err)
	}
}

func TestIntegrationCreateStartsInBacklogWithItsCreationRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	for _, actor := range []tenancy.Actor{f.human, f.agent, f.service} {
		assignee := f.agent.PrincipalID
		tk, err := f.tasks.Create(ctx, actor, task.CreateInput{IdempotencyKey: tenancytest.NewKey(), Title: "Title", Objective: "Objective", Kind: task.KindResearch,
			OwnerID: f.human.PrincipalID, AssigneeID: &assignee})
		if err != nil {
			t.Fatalf("Create by %s = %v", actor.Kind, err)
		}
		if tk.State != task.StateBacklog || tk.Revision != 1 || tk.CreatedBy != actor.PrincipalID || *tk.AssigneeID != assignee {
			t.Errorf("created task = %+v, want backlog at revision 1 by %s", tk, actor.Kind)
		}
		got, err := f.tasks.Get(ctx, f.human, tk.ID)
		if err != nil || got.Title != tk.Title || !got.CreatedAt.Equal(tk.CreatedAt) || got.CreatedAt.Location() != time.UTC {
			t.Errorf("Get = (%+v, %v), want the stored task in UTC", got, err)
		}
		var from *string
		var to string
		if err := postgrestest.In(f.env.Pool, actor.WorkspaceID).QueryRow(ctx, `SELECT from_state, to_state FROM task_transitions
			WHERE workspace_id = $1 AND task_id = $2 AND revision = 1`, actor.WorkspaceID, tk.ID).Scan(&from, &to); err != nil || from != nil || to != "backlog" {
			t.Errorf("creation row = (%v, %q, %v), want (NULL, backlog)", from, to, err)
		}
	}
}

func TestIntegrationCreateRejectsBadInputAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	nilID := uuid.Nil
	foreign := f.otherHuman.PrincipalID
	valid := func(change func(*task.CreateInput)) task.CreateInput {
		in := task.CreateInput{IdempotencyKey: tenancytest.NewKey(), Title: "Title", Objective: "Objective", Kind: task.KindOther, OwnerID: f.human.PrincipalID}
		change(&in)
		return in
	}
	tests := []struct {
		name   string
		in     task.CreateInput
		kind   errs.Kind
		detail string
	}{
		{"empty title", valid(func(in *task.CreateInput) { in.Title = "" }), errs.Invalid, "field=title"},
		{"title over 200 characters", valid(func(in *task.CreateInput) { in.Title = canary + strings.Repeat("é", 200) }), errs.Invalid, "field=title"},
		{"title with NUL", valid(func(in *task.CreateInput) { in.Title = canary + "\x00" }), errs.Invalid, "field=title"},
		{"objective over 8192 bytes", valid(func(in *task.CreateInput) { in.Objective = canary + strings.Repeat("é", 4096) }), errs.Invalid, "field=objective"},
		{"invalid UTF-8 objective", valid(func(in *task.CreateInput) { in.Objective = canary + "\xff" }), errs.Invalid, "field=objective"},
		{"unknown kind", valid(func(in *task.CreateInput) { in.Kind = "chore" }), errs.Invalid, "field=kind"},
		{"missing owner", valid(func(in *task.CreateInput) { in.OwnerID = uuid.Nil }), errs.Invalid, "field=owner_id"},
		{"nil assignee id", valid(func(in *task.CreateInput) { in.AssigneeID = &nilID }), errs.Invalid, "field=assignee_id"},
		{"agent owner", valid(func(in *task.CreateInput) { in.OwnerID = f.agent.PrincipalID }), errs.Invalid, "rule=human_principal_in_workspace"},
		{"owner in another workspace", valid(func(in *task.CreateInput) { in.OwnerID = foreign }), errs.Invalid, "rule=human_principal_in_workspace"},
		{"assignee in another workspace", valid(func(in *task.CreateInput) { in.AssigneeID = &foreign }), errs.Invalid, "field=assignee_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beforeTasks, beforeLog := f.counts(t, f.human.WorkspaceID)
			beforeClaims := f.claims(t, f.human.WorkspaceID)
			_, err := f.tasks.Create(postgrestest.Context(t), f.agent, tt.in)
			requireKind(t, err, tt.kind, tt.detail)
			if tasks, log := f.counts(t, f.human.WorkspaceID); tasks != beforeTasks || log != beforeLog {
				t.Errorf("rows = (%d, %d), want (%d, %d): nothing written", tasks, log, beforeTasks, beforeLog)
			}
			if claims := f.claims(t, f.human.WorkspaceID); claims != beforeClaims {
				t.Errorf("idempotency claims = %d, want %d: the key stays unclaimed", claims, beforeClaims)
			}
		})
	}
}

func TestIntegrationGetIsScopedToTheActorsWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.create(t, f.human)
	_, err := f.tasks.Get(postgrestest.Context(t), f.otherHuman, tk.ID)
	requireKind(t, err, errs.NotFound, "task_id="+tk.ID.String())
	_, err = f.tasks.Get(postgrestest.Context(t), f.human, f.env.IDs.New())
	requireKind(t, err, errs.NotFound, "")
}

func TestIntegrationTransitionMovesTheTaskAndLogsEachMove(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	tk := f.create(t, f.agent)
	steps := []struct {
		actor  tenancy.Actor
		to     task.State
		reason string
	}{
		{f.agent, task.StateReady, ""},
		{f.agent, task.StateInProgress, ""},
		{f.service, task.StateBlocked, "Waiting for the network team"},
		{f.agent, task.StateInProgress, ""},
		{f.agent, task.StateInReview, ""},
		{f.human, task.StateDone, ""},
		{f.human, task.StateReady, "Reopened: the cluster grew"},
	}
	for i, s := range steps {
		next, err := f.tasks.Transition(ctx, s.actor, task.TransitionInput{TaskID: tk.ID, To: s.to, ExpectedRevision: tk.Revision, Reason: s.reason})
		if err != nil {
			t.Fatalf("step %d to %s = %v", i, s.to, err)
		}
		if next.State != s.to || next.Revision != tk.Revision+1 || !next.UpdatedAt.After(tk.UpdatedAt) {
			t.Fatalf("step %d = %+v, want %s at revision %d", i, next, s.to, tk.Revision+1)
		}
		var from string
		var reason *string
		var actorID uuid.UUID
		if err := postgrestest.In(f.env.Pool, tk.WorkspaceID).QueryRow(ctx, `SELECT from_state, reason, actor_id FROM task_transitions
			WHERE workspace_id = $1 AND task_id = $2 AND revision = $3`, tk.WorkspaceID, tk.ID, next.Revision).Scan(&from, &reason, &actorID); err != nil {
			t.Fatalf("step %d log row: %v", i, err)
		}
		if from != string(tk.State) || actorID != s.actor.PrincipalID || (reason == nil) != (s.reason == "") {
			t.Errorf("step %d log row = (%s, %v, %s), want (%s, reason %q, %s)", i, from, reason, actorID, tk.State, s.reason, s.actor.PrincipalID)
		}
		tk = next
	}
	if _, log := f.counts(t, tk.WorkspaceID); log != 1+len(steps) {
		t.Errorf("transition rows = %d, want %d", log, 1+len(steps))
	}
}

func TestIntegrationTransitionRefusesAndChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	tk := f.create(t, f.human) // backlog, revision 1
	ready, err := f.tasks.Transition(ctx, f.human, task.TransitionInput{TaskID: tk.ID, To: task.StateReady, ExpectedRevision: 1})
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	done := f.create(t, f.human)
	for _, to := range []task.State{task.StateReady, task.StateInProgress, task.StateInReview, task.StateDone} {
		next, err := f.tasks.Transition(ctx, f.human, task.TransitionInput{TaskID: done.ID, To: to, ExpectedRevision: done.Revision})
		if err != nil {
			t.Fatalf("setup move to %s: %v", to, err)
		}
		done = next
	}

	tests := []struct {
		name   string
		actor  tenancy.Actor
		target task.Task
		in     task.TransitionInput
		kind   errs.Kind
		detail string
	}{
		{"stale expected revision", f.agent, ready, task.TransitionInput{To: task.StateInProgress, ExpectedRevision: 1}, errs.RevisionConflict, "current_revision=2"},
		{"expected revision ahead", f.agent, ready, task.TransitionInput{To: task.StateInProgress, ExpectedRevision: 9}, errs.RevisionConflict, "current_revision=2"},
		{"expected revision zero", f.agent, ready, task.TransitionInput{To: task.StateInProgress, ExpectedRevision: 0}, errs.Invalid, "field=expected_revision"},
		{"unknown target state", f.agent, ready, task.TransitionInput{To: "doing", ExpectedRevision: 2}, errs.Invalid, "field=to"},
		{"edge the machine lacks", f.agent, ready, task.TransitionInput{To: task.StateInReview, ExpectedRevision: 2}, errs.Invalid, "rule=no_such_transition"},
		{"blocking without a reason", f.agent, ready, task.TransitionInput{To: task.StateBlocked, ExpectedRevision: 2, Reason: "  "}, errs.Invalid, "field=reason"},
		{"reason over 8192 bytes", f.agent, ready, task.TransitionInput{To: task.StateBlocked, ExpectedRevision: 2, Reason: canary + strings.Repeat("é", 4096)}, errs.Invalid, "field=reason"},
		{"agent cancels", f.agent, ready, task.TransitionInput{To: task.StateCancelled, ExpectedRevision: 2, Reason: canary}, errs.Forbidden, ""},
		{"service cancels", f.service, ready, task.TransitionInput{To: task.StateCancelled, ExpectedRevision: 2, Reason: canary}, errs.Forbidden, ""},
		{"service finishes", f.service, ready, task.TransitionInput{To: task.StateDone, ExpectedRevision: 2}, errs.Forbidden, ""},
		{"agent finishes", f.agent, ready, task.TransitionInput{To: task.StateDone, ExpectedRevision: 2}, errs.Forbidden, ""},
		{"agent reopens", f.agent, done, task.TransitionInput{To: task.StateReady, ExpectedRevision: 5, Reason: canary}, errs.Forbidden, ""},
		{"service reopens", f.service, done, task.TransitionInput{To: task.StateReady, ExpectedRevision: 5, Reason: canary}, errs.Forbidden, ""},
		{"task in another workspace", f.otherHuman, ready, task.TransitionInput{To: task.StateInProgress, ExpectedRevision: 2}, errs.NotFound, ""},
		{"unknown task", f.human, task.Task{ID: f.env.IDs.New()}, task.TransitionInput{To: task.StateInProgress, ExpectedRevision: 1}, errs.NotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, beforeLog := f.counts(t, f.human.WorkspaceID)
			tt.in.TaskID = tt.target.ID
			_, err := f.tasks.Transition(postgrestest.Context(t), tt.actor, tt.in)
			requireKind(t, err, tt.kind, tt.detail)
			if tt.target.WorkspaceID != uuid.Nil {
				if now, err := f.tasks.Get(postgrestest.Context(t), f.human, tt.target.ID); err != nil || now.Revision != tt.target.Revision || now.State != tt.target.State {
					t.Errorf("task after refusal = (%+v, %v), want unchanged at %s revision %d", now, err, tt.target.State, tt.target.Revision)
				}
			}
			if _, log := f.counts(t, f.human.WorkspaceID); log != beforeLog {
				t.Errorf("transition rows = %d, want %d", log, beforeLog)
			}
		})
	}
}

func TestIntegrationConcurrentTransitionsFromOneRevisionHaveOneWinner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range 10 { // repeat to vary the interleaving
		tk := f.create(t, f.human)
		var winner task.Task
		var mu sync.Mutex
		move := func(actor tenancy.Actor, to task.State) func() error {
			return func() error {
				out, err := f.tasks.Transition(postgrestest.Context(t), actor, task.TransitionInput{TaskID: tk.ID, To: to, ExpectedRevision: 1, Reason: "Concurrent move"})
				if err == nil {
					mu.Lock()
					winner = out
					mu.Unlock()
				}
				return err
			}
		}
		errA, errB := postgrestest.Race(move(f.agent, task.StateReady), move(f.human, task.StateBlocked))
		if (errA == nil) == (errB == nil) {
			t.Fatalf("round %d: errors = (%v, %v), want exactly one winner", i, errA, errB)
		}
		loser := errA
		if loser == nil {
			loser = errB
		}
		requireKind(t, loser, errs.RevisionConflict, "current_revision=2")
		got, err := f.tasks.Get(postgrestest.Context(t), f.human, tk.ID)
		if err != nil || got.Revision != 2 || got.State != winner.State {
			t.Errorf("round %d: task = (%+v, %v), want the winner's state at revision 2", i, got, err)
		}
		var rows int
		if err := postgrestest.In(f.env.Pool, tk.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM task_transitions WHERE workspace_id = $1 AND task_id = $2`,
			tk.WorkspaceID, tk.ID).Scan(&rows); err != nil || rows != 2 {
			t.Errorf("round %d: transition rows = (%d, %v), want 2", i, rows, err)
		}
	}
}

func TestIntegrationAddSubject(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	tk := f.create(t, f.human)
	for _, key := range []string{"network:ip-plan", "contract:reserve-ip", "billing"} {
		if err := f.tasks.AddSubject(ctx, f.agent, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: tk.ID, SubjectKey: key}); err != nil {
			t.Fatalf("AddSubject(%s) = %v", key, err)
		}
	}
	tests := []struct {
		name   string
		actor  tenancy.Actor
		in     task.AddSubjectInput
		kind   errs.Kind
		detail string
	}{
		{"same subject again", f.service, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: tk.ID, SubjectKey: "billing"}, errs.Conflict, "rule=already_added"},
		{"malformed key", f.agent, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: tk.ID, SubjectKey: "Billing " + canary}, errs.Invalid, "field=subject_key"},
		{"missing task id", f.agent, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), SubjectKey: "x"}, errs.Invalid, "field=task_id"},
		{"task in another workspace", f.otherHuman, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: tk.ID, SubjectKey: "other"}, errs.NotFound, "rule=no_such_task"},
		{"unknown task", f.agent, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: f.env.IDs.New(), SubjectKey: "other"}, errs.NotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := f.claims(t, tt.actor.WorkspaceID)
			requireKind(t, f.tasks.AddSubject(postgrestest.Context(t), tt.actor, tt.in), tt.kind, tt.detail)
			if after := f.claims(t, tt.actor.WorkspaceID); after != before {
				t.Errorf("idempotency claims = %d, want %d: the key stays unclaimed", after, before)
			}
		})
	}

	tx, err := postgrestest.In(f.env.Pool, tk.WorkspaceID).Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only use
	got, err := task.SubjectsOf(ctx, tx, tk.WorkspaceID, tk.ID)
	if want := []string{"billing", "contract:reserve-ip", "network:ip-plan"}; err != nil || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("SubjectsOf = (%v, %v), want %v", got, err, want)
	}
	if got, err := task.SubjectsOf(ctx, tx, f.otherHuman.WorkspaceID, tk.ID); err != nil || len(got) != 0 {
		t.Errorf("SubjectsOf from another workspace = (%v, %v), want none", got, err)
	}
	if _, err := task.GetTx(ctx, tx, f.otherHuman.WorkspaceID, tk.ID); errs.KindOf(err) != errs.NotFound {
		t.Errorf("GetTx from another workspace = %v, want not_found", err)
	}
}

func TestIntegrationConcurrentAddSubjectHasOneWinner(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.create(t, f.human)
	add := func(actor tenancy.Actor) func() error {
		return func() error {
			return f.tasks.AddSubject(postgrestest.Context(t), actor, task.AddSubjectInput{IdempotencyKey: tenancytest.NewKey(), TaskID: tk.ID, SubjectKey: "contract:reserve-ip"})
		}
	}
	errA, errB := postgrestest.Race(add(f.agent), add(f.human))
	if (errA == nil) == (errB == nil) {
		t.Fatalf("errors = (%v, %v), want exactly one winner", errA, errB)
	}
	if errA == nil {
		errA = errB
	}
	requireKind(t, errA, errs.Conflict, "rule=already_added")
	var rows int
	if err := postgrestest.In(f.env.Pool, tk.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM task_subjects WHERE workspace_id = $1 AND task_id = $2`,
		tk.WorkspaceID, tk.ID).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("subject rows = (%d, %v), want 1", rows, err)
	}
}

// TestIntegrationTransitionBlockedOnTheRowLockLosesCleanly forces the
// interleaving in which the service has already read revision 1 and its
// conditional update waits on another writer's row lock (TEST-CONC-04). When
// that writer commits revision 2, the update matches no row and the service
// re-reads to report the conflict (SQL-LOCK-02).
func TestIntegrationTransitionBlockedOnTheRowLockLosesCleanly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := postgrestest.Context(t)
	tk := f.create(t, f.human)

	holder, err := postgrestest.In(f.env.Pool, tk.WorkspaceID).Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }() // no-op after commit
	// The competing writer: same conditional shape as the store, plus its log row.
	if _, err := holder.Exec(ctx, `UPDATE tasks SET state = 'ready', revision = 2, updated_at = updated_at
		WHERE workspace_id = $1 AND id = $2 AND revision = 1`, tk.WorkspaceID, tk.ID); err != nil {
		t.Fatalf("holder update: %v", err)
	}
	if _, err := holder.Exec(ctx, `INSERT INTO task_transitions (workspace_id, task_id, revision, from_state, to_state, actor_id, at)
		VALUES ($1, $2, 2, 'backlog', 'ready', $3, $4)`, tk.WorkspaceID, tk.ID, f.human.PrincipalID, f.env.Clock.Now()); err != nil {
		t.Fatalf("holder log row: %v", err)
	}
	pid := holder.Conn().PgConn().PID()

	done := make(chan error, 1)
	go func() {
		_, err := f.tasks.Transition(ctx, f.agent, task.TransitionInput{TaskID: tk.ID, To: task.StateReady, ExpectedRevision: 1})
		done <- err
	}()
	// Bounded poll until the service's update waits on the holder (TEST-GEN-07).
	deadline := time.Now().Add(5 * time.Second)
	for {
		var blocked bool
		if err := f.env.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatalf("poll: %v", err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the service never blocked on the row lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("holder commit: %v", err)
	}
	requireKind(t, <-done, errs.RevisionConflict, "current_revision=2")
	if _, log := f.counts(t, tk.WorkspaceID); log != 2 {
		t.Errorf("transition rows = %d, want 2 (creation and the holder's)", log)
	}
}

// TestIntegrationDisabledPrincipalMayOwnAndBeAssigned pins architecture §3.5:
// disabling stops a principal from acting, not from being accountable.
func TestIntegrationDisabledPrincipalMayOwnAndBeAssigned(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.env.Principal(t, f.human, tenancy.KindHuman)
	// No tenancy operation disables a principal yet; TEST-DB-08 allows this UPDATE.
	if err := postgrestest.In(f.env.Pool, f.human.WorkspaceID).Exec(postgrestest.Context(t), `UPDATE principals SET disabled_at = $3 WHERE workspace_id = $1 AND id IN ($2, $4)`,
		f.human.WorkspaceID, owner.PrincipalID, f.env.Clock.Now(), f.agent.PrincipalID); err != nil {
		t.Fatalf("disable: %v", err)
	}
	assignee := f.agent.PrincipalID
	tk, err := f.tasks.Create(postgrestest.Context(t), f.human, task.CreateInput{IdempotencyKey: tenancytest.NewKey(), Title: "T", Objective: "O",
		Kind: task.KindOther, OwnerID: owner.PrincipalID, AssigneeID: &assignee})
	if err != nil || tk.OwnerID != owner.PrincipalID || *tk.AssigneeID != assignee {
		t.Errorf("Create with a disabled owner and assignee = (%+v, %v), want success", tk, err)
	}
}
