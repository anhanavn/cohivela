package task_test

import (
	"sync"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// TEST-CONC-03 for task.create and task.add_subject.

func TestIntegrationConcurrentCreatesWithOneKeyHaveOneEffect(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := task.CreateInput{Title: "Title", Objective: "Objective", Kind: task.KindOther, OwnerID: f.human.PrincipalID, IdempotencyKey: tenancytest.NewKey()}
	var mu sync.Mutex
	var got []task.Task
	create := func() error {
		tk, err := f.tasks.Create(postgrestest.Context(t), f.agent, in)
		mu.Lock()
		got = append(got, tk)
		mu.Unlock()
		return err
	}
	beforeTasks, beforeLog := f.counts(t, f.human.WorkspaceID)
	if errA, errB := postgrestest.Race(create, create); errA != nil || errB != nil {
		t.Fatalf("errors = (%v, %v), want both nil", errA, errB)
	}
	if got[0].ID != got[1].ID {
		t.Errorf("task IDs = %s and %s, want the same task", got[0].ID, got[1].ID)
	}
	if tasks, log := f.counts(t, f.human.WorkspaceID); tasks != beforeTasks+1 || log != beforeLog+1 {
		t.Errorf("rows = (%d, %d), want (%d, %d): one task, one creation row", tasks, log, beforeTasks+1, beforeLog+1)
	}

	// A sequential retry replays too, and returns the task as it is now.
	moved, err := f.tasks.Transition(postgrestest.Context(t), f.agent, task.TransitionInput{TaskID: got[0].ID, To: task.StateReady, ExpectedRevision: 1})
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	replay, err := f.tasks.Create(postgrestest.Context(t), f.agent, in)
	if err != nil || replay.ID != got[0].ID || replay.Revision != moved.Revision {
		t.Errorf("replay = (%+v, %v), want the same task at revision %d", replay, err, moved.Revision)
	}
}

func TestIntegrationCreateKeyReusedWithAnotherRequestConflicts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := task.CreateInput{Title: "Title", Objective: "Objective", Kind: task.KindOther, OwnerID: f.human.PrincipalID, IdempotencyKey: tenancytest.NewKey()}
	if _, err := f.tasks.Create(postgrestest.Context(t), f.agent, in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	beforeTasks, beforeLog := f.counts(t, f.human.WorkspaceID)
	changed := in
	changed.Title = "Another title " + canary
	_, err := f.tasks.Create(postgrestest.Context(t), f.agent, changed)
	requireKind(t, err, errs.IdempotencyConflict, "operation=task.create")
	if tasks, log := f.counts(t, f.human.WorkspaceID); tasks != beforeTasks || log != beforeLog {
		t.Errorf("rows = (%d, %d), want (%d, %d): nothing written", tasks, log, beforeTasks, beforeLog)
	}
}

func TestIntegrationIdempotencyKeysAreScopedByPrincipalAndOperation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	key := tenancytest.NewKey()
	in := task.CreateInput{Title: "Title", Objective: "Objective", Kind: task.KindOther, OwnerID: f.human.PrincipalID, IdempotencyKey: key}
	a, err := f.tasks.Create(postgrestest.Context(t), f.agent, in)
	if err != nil {
		t.Fatalf("agent create: %v", err)
	}
	b, err := f.tasks.Create(postgrestest.Context(t), f.service, in) // another principal, same key
	if err != nil || b.ID == a.ID {
		t.Errorf("same key by another principal = (%s, %v), want a separate task", b.ID, err)
	}
	// The same principal and key for another operation is a separate claim.
	if err := f.tasks.AddSubject(postgrestest.Context(t), f.agent, task.AddSubjectInput{TaskID: a.ID, SubjectKey: "billing", IdempotencyKey: key}); err != nil {
		t.Errorf("same key for task.add_subject = %v, want nil", err)
	}
}

// TestIntegrationFailedCreateLeavesTheKeyFree retries a key after a failure
// that happened inside the claim's transaction: the retry must run, not
// replay or conflict (TEST-NEG-04).
func TestIntegrationFailedCreateLeavesTheKeyFree(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := task.CreateInput{Title: "Title", Objective: "Objective", Kind: task.KindOther, OwnerID: f.agent.PrincipalID, IdempotencyKey: tenancytest.NewKey()}
	_, err := f.tasks.Create(postgrestest.Context(t), f.agent, in)
	requireKind(t, err, errs.Invalid, "rule=human_principal_in_workspace")
	in.OwnerID = f.human.PrincipalID
	if tk, err := f.tasks.Create(postgrestest.Context(t), f.agent, in); err != nil || tk.OwnerID != f.human.PrincipalID {
		t.Errorf("retry with the same key = (%+v, %v), want a new task", tk, err)
	}
}

func TestIntegrationAddSubjectReplaysAndConflicts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.create(t, f.human)
	in := task.AddSubjectInput{TaskID: tk.ID, SubjectKey: "contract:reserve-ip", IdempotencyKey: tenancytest.NewKey()}
	add := func() error { return f.tasks.AddSubject(postgrestest.Context(t), f.agent, in) }
	if errA, errB := postgrestest.Race(add, add); errA != nil || errB != nil {
		t.Fatalf("concurrent retries = (%v, %v), want both nil", errA, errB)
	}
	changed := in
	changed.SubjectKey = "billing"
	requireKind(t, f.tasks.AddSubject(postgrestest.Context(t), f.agent, changed), errs.IdempotencyConflict, "operation=task.add_subject")
	var rows int
	if err := postgrestest.In(f.env.Pool, tk.WorkspaceID).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM task_subjects WHERE workspace_id = $1 AND task_id = $2`,
		tk.WorkspaceID, tk.ID).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("subject rows = (%d, %v), want 1", rows, err)
	}
}
