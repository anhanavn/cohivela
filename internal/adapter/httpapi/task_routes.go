package httpapi

import (
	"net/http"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The routes of tasks and briefs (09 §9.4). They read their request in the order
// of §9.4 like the tenancy routes: the task {id} first, then the query, then the
// Idempotency-Key header and the body, then the handles, then the one service
// call. None is a step-up route: creating and moving a task decide nothing, and
// the human-only moves (03 §3.7) are the service's check.

func (a *api) createTask(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.createTask"
	var doc wire.CreateTaskRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"title", doc.Title}, textField{"objective", doc.Objective}, textField{"owner", doc.Owner})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	// A kind that is absent is the default the CLI's --kind has; one that is given
	// is the service's to check, an empty one included.
	in := task.CreateInput{Title: doc.Title, Objective: doc.Objective, Kind: task.KindEngineering, IdempotencyKey: key}
	if doc.Kind != nil {
		in.Kind = task.Kind(*doc.Kind)
	}
	owner, err := a.principalByHandle(r, actor, "owner", doc.Owner)
	if err != nil {
		fail(w, r, err)
		return
	}
	in.OwnerID = owner.ID
	if doc.Assignee != "" {
		assignee, err := a.principalByHandle(r, actor, "assignee", doc.Assignee)
		if err != nil {
			fail(w, r, err)
			return
		}
		in.AssigneeID = &assignee.ID
	}
	t, err := a.svc.Tasks.Create(r.Context(), actor, in)
	if err != nil {
		fail(w, r, createTaskError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewTask(t, key))
}

// createTaskError names, in an error of task.Create, the fields of the request
// document: the service speaks of the IDs of the owner and the assignee, which the
// client gave as handles (ADR-0018).
func createTaskError(err error) error {
	return renameFields(err, map[string]string{"owner_id": "owner", "assignee_id": "assignee"})
}

// moveTaskError names, in an error of task.Transition, the field of the request
// document: the service speaks of the state a move goes "to", which the client
// sent as state. The from and to of a missing edge are details that hold values,
// and stay.
func moveTaskError(err error) error {
	return renameFields(err, map[string]string{"to": "state"})
}

func (a *api) getTask(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	id, err := pathUUID(r, "id", "task_id")
	if err == nil {
		_, err = queryParams(r)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	t, err := a.svc.Tasks.Get(r.Context(), actor, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewTask(t, ""))
}

// transitionTask takes no key: the expected revision guards the move, as in the
// CLI, so the Idempotency-Key header is ignored (09 §9.4).
func (a *api) transitionTask(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.transitionTask"
	var doc wire.TransitionTaskRequest
	id, err := pathUUID(r, "id", "task_id")
	if err == nil {
		_, err = queryParams(r)
	}
	if err == nil {
		err = decodeJSON(r, &doc)
	}
	if err == nil {
		err = requireText(op, textField{"state", doc.State})
	}
	if err == nil && doc.ExpectedRevision == nil {
		// A pointer, so that a missing revision differs from a 0, which the service
		// refuses as below 1 (09 §9.4).
		err = errs.InvalidField(op, "expected_revision", "required")
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	t, err := a.svc.Tasks.Transition(r.Context(), actor, task.TransitionInput{
		TaskID: id, To: task.State(doc.State), ExpectedRevision: *doc.ExpectedRevision, Reason: doc.Reason,
	})
	if err != nil {
		fail(w, r, moveTaskError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewTask(t, ""))
}

func (a *api) addTaskSubject(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.addTaskSubject"
	var doc wire.AddTaskSubjectRequest
	id, err := pathUUID(r, "id", "task_id")
	var key string
	if err == nil {
		key, err = readKeyed(r, &doc)
	}
	if err == nil {
		err = requireText(op, textField{"subject_key", doc.SubjectKey})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := a.svc.Tasks.AddSubject(r.Context(), actor, task.AddSubjectInput{TaskID: id, SubjectKey: doc.SubjectKey, IdempotencyKey: key}); err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewDone(key))
}

func (a *api) getBrief(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	id, err := pathUUID(r, "id", "task_id")
	if err == nil {
		_, err = queryParams(r)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	b, err := a.svc.Briefs.Get(r.Context(), actor, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewBrief(b))
}
