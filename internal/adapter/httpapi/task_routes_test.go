package httpapi

import (
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The tests of the task routes of 09 §9.4 run the whole handler over HTTP against
// real PostgreSQL, like those of the tenancy routes, and assert in the same form
// (TEST-E2E-06, TEST-E2E-07). The brief over HTTP is compared with the CLI's in
// task_routes_cli_test.go, which has to be an external test package.

// taskCanary is put in every content field the task routes take, a title, an
// objective and a reason, and must appear in no log line and no error body
// (TEST-NEG-08).
const taskCanary = "canary-8c3e1f42-task-content"

// taskFields are the fields of a cohivela.task.v1 document that every response
// has; a response to a keyed request also has idempotency_key.
const taskFields = "id title objective kind state owner_id assignee_id revision created_by created_at updated_at"

// taskAPI is a tenancyAPI that can also count the rows the task module owns, so
// that a refused request is shown to have written nothing.
type taskAPI struct {
	*tenancyAPI
	pool *pgxpool.Pool
}

func newTaskAPI(t *testing.T) *taskAPI {
	t.Helper()
	return &taskAPI{tenancyAPI: newTenancyAPI(t), pool: postgrestest.Pool(t, postgrestest.URL(t))}
}

// taskRows is what a request leaves behind in a workspace: tasks, their moves,
// their subjects and the idempotency keys that were claimed.
type taskRows struct{ tasks, transitions, subjects, keys int }

// countTaskRows counts the rows of a workspace with assertion-only SELECTs
// (TEST-DB-08).
func countTaskRows(t *testing.T, pool *pgxpool.Pool, ws uuid.UUID) taskRows {
	t.Helper()
	var n taskRows
	err := postgrestest.In(pool, ws).QueryRow(postgrestest.Context(t), `SELECT
		(SELECT count(*) FROM tasks WHERE workspace_id = $1),
		(SELECT count(*) FROM task_transitions WHERE workspace_id = $1),
		(SELECT count(*) FROM task_subjects WHERE workspace_id = $1),
		(SELECT count(*) FROM idempotency_keys WHERE workspace_id = $1)`, ws).
		Scan(&n.tasks, &n.transitions, &n.subjects, &n.keys)
	if err != nil {
		t.Fatalf("count task rows: %v", err)
	}
	return n
}

func (h *taskAPI) rows(t *testing.T) taskRows { return countTaskRows(t, h.pool, h.f.ws.ID) }

func (h *taskAPI) wantRows(t *testing.T, name string, want taskRows) {
	t.Helper()
	if got := h.rows(t); got != want {
		t.Errorf("%s: the workspace's task rows are %+v, want %+v", name, got, want)
	}
}

// newTask creates a task through the service, as the person: in backlog, at
// revision 1, with no subject.
func (h *taskAPI) newTask(t *testing.T) task.Task {
	t.Helper()
	tk, err := h.f.svc.Tasks.Create(postgrestest.Context(t), h.f.human, task.CreateInput{
		Title: "Existing task", Objective: "It exists already", Kind: task.KindEngineering,
		OwnerID: h.f.human.PrincipalID, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// stored reads a task of the workspace through the service, as the CLI would.
func (h *taskAPI) stored(t *testing.T, id uuid.UUID) task.Task {
	t.Helper()
	tk, err := h.f.svc.Tasks.Get(postgrestest.Context(t), h.f.human, id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// wantTask asserts that the stored task is what want says, as documents.
func (h *taskAPI) wantTask(t *testing.T, name string, want task.Task) {
	t.Helper()
	got := asDocument(t, wire.NewTask(h.stored(t, want.ID), ""))
	if exp := asDocument(t, wire.NewTask(want, "")); !reflect.DeepEqual(got, exp) {
		t.Errorf("%s: the task changed:\n got %v\nwant %v", name, got, exp)
	}
}

func taskPath(id uuid.UUID, rest string) string { return "/tasks/" + id.String() + rest }

func moveBody(state string, revision int64) string {
	return `{"state":"` + state + `","expected_revision":` + strconv.FormatInt(revision, 10) + `}`
}

// anyCredential is every kind of caller the task routes admit, with the logins
// that are no step-up login: they need none (03 §3.7).
func (h *taskAPI) anyCredential() []struct{ who, credential, by string } {
	ada, bot, robot := h.f.human.PrincipalID.String(), h.f.agent.ID.String(), h.robot.ID.String()
	return []struct{ who, credential, by string }{
		{"a person with a fresh login", h.fresh(), ada},
		{"a person whose login is an hour old", h.login(offset(-time.Hour)), ada},
		{"a person whose ID token has no auth_time", h.login(nil), ada},
		{"an agent", h.f.token.Secret, bot},
		{"a service", h.robotToken.Secret, robot},
	}
}

func TestIntegrationPOSTTasksCreatesATaskAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	ada, bot := h.f.human.PrincipalID.String(), h.f.agent.ID.String()
	key := uuid.NewString()
	body := `{"title":"Cache ` + taskCanary + `","objective":"Pick a cache ` + taskCanary + `","owner":"ada","assignee":"bot"}`
	before := h.rows(t)

	first := h.do(t, jsonPost("/tasks", h.f.token.Secret, key, body))
	doc := first.success(t, "create", "cohivela.task.v1")
	wantKeys(t, "create", doc, append(strings.Fields(taskFields), "schema", "idempotency_key")...)
	// The kind is engineering when none is given, as the CLI's --kind defaults.
	if doc["kind"] != "engineering" || doc["state"] != "backlog" || doc["revision"] != float64(1) || doc["owner_id"] != ada ||
		doc["assignee_id"] != bot || doc["created_by"] != bot || doc["idempotency_key"] != key ||
		doc["title"] != "Cache "+taskCanary || doc["objective"] != "Pick a cache "+taskCanary {
		t.Errorf("create = %s", first.body)
	}
	id, err := uuid.Parse(doc["id"].(string))
	if err != nil {
		t.Fatalf("id %v is not a UUID", doc["id"])
	}
	if want := asDocument(t, wire.NewTask(h.stored(t, id), key)); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/tasks" || line["status"] != float64(200) || line["actor_kind"] != "agent" {
		t.Errorf("request line = %v", line)
	}
	after := h.rows(t)
	if want := (taskRows{before.tasks + 1, before.transitions + 1, before.subjects, before.keys + 1}); after != want {
		t.Errorf("rows after the first call = %+v, want %+v", after, want)
	}

	// A replay is a 200 with the same document, not a second task.
	replay := h.do(t, jsonPost("/tasks", h.f.token.Secret, key, body))
	replay.success(t, "replay", "cohivela.task.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantRows(t, "replay", after)
	h.do(t, jsonPost("/tasks", h.f.token.Secret, key, `{"title":"Another","objective":"o","owner":"ada","assignee":"bot"}`)).
		failure(t, "the same key, another body", 409, "idempotency_conflict", nil)
	h.wantRows(t, "the same key, another body", after)

	// Every kind of caller may create, a stale login included: no step-up.
	for _, c := range h.anyCredential() {
		d := h.do(t, jsonPost("/tasks", c.credential, uuid.NewString(), `{"title":"t","objective":"o","owner":"ada","kind":"research"}`)).
			success(t, c.who, "cohivela.task.v1")
		if d["kind"] != "research" || d["created_by"] != c.by || d["assignee_id"] != nil {
			t.Errorf("%s: create = %v, want kind research, created by the caller and no assignee", c.who, d)
		}
	}
	for _, kind := range []string{"engineering", "research", "operations", "other"} {
		d := h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), `{"title":"t","objective":"o","owner":"ada","kind":"`+kind+`"}`)).
			success(t, "kind "+kind, "cohivela.task.v1")
		if d["kind"] != kind {
			t.Errorf("kind %s: create = %v", kind, d)
		}
	}

	// An owner or an assignee may be a disabled principal, as in the CLI (09 §9.4).
	ctx := postgrestest.Context(t)
	disabled := map[string]tenancy.Principal{}
	for _, handle := range []string{"robot", "grace"} {
		p, err := h.f.svc.Tenancy.PrincipalByHandle(ctx, h.f.human, handle)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.svc.Tenancy.DisablePrincipal(ctx, h.f.human, tenancy.DisablePrincipalInput{PrincipalID: p.ID, Reason: "left", IdempotencyKey: uuid.NewString()}); err != nil {
			t.Fatal(err)
		}
		disabled[handle] = p
	}
	d := h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), `{"title":"t","objective":"o","owner":"grace","assignee":"robot"}`)).
		success(t, "a disabled owner and assignee", "cohivela.task.v1")
	if d["owner_id"] != disabled["grace"].ID.String() || d["assignee_id"] != disabled["robot"].ID.String() {
		t.Errorf("a disabled owner and assignee: create = %v, want grace as owner and robot as assignee", d)
	}
	before = h.rows(t)

	for _, tc := range []struct {
		name, body, field, rule string
	}{
		{"no title", `{"objective":"o","owner":"ada"}`, "title", "required"},
		{"an empty title", `{"title":"","objective":"o","owner":"ada"}`, "title", "required"},
		{"no objective", `{"title":"t","owner":"ada"}`, "objective", "required"},
		{"no owner", `{"title":"t","objective":"o"}`, "owner", "required"},
		{"an empty owner", `{"title":"t","objective":"o","owner":""}`, "owner", "required"},
		{"neither", `{}`, "title", "required"},
		{"a null document", `null`, "title", "required"},
		{"a kind that does not exist", `{"title":"t","objective":"o","owner":"ada","kind":"nope"}`, "kind", "unknown_kind"},
		{"an empty kind", `{"title":"t","objective":"o","owner":"ada","kind":""}`, "kind", "unknown_kind"},
		{"a title that is too long", `{"title":"` + strings.Repeat("t", 201) + `","objective":"o","owner":"ada"}`, "title", "max_chars"},
		{"an objective that is too long", `{"title":"t","objective":"` + strings.Repeat("o", 8193) + `","owner":"ada"}`, "objective", "max_bytes"},
		{"an owner that is not a handle", `{"title":"t","objective":"o","owner":"Bad Handle"}`, "owner", "format"},
		{"an assignee that is not a handle", `{"title":"t","objective":"o","owner":"ada","assignee":"Bad Handle"}`, "assignee", "format"},
		{"an owner who is not a person", `{"title":"` + taskCanary + `","objective":"o","owner":"bot"}`, "owner", "human_principal_in_workspace"},
		{"a kind that is a number", `{"title":"t","objective":"o","owner":"ada","kind":5}`, "body", "malformed"},
		{"a field of another route", `{"title":"t","objective":"o","owner":"ada","expected_revision":1}`, "body", "malformed"},
	} {
		res := h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), tc.body))
		res.failure(t, tc.name, 400, "invalid", map[string]string{"field": tc.field, "rule": tc.rule})
		if strings.Contains(res.body, taskCanary) {
			t.Errorf("%s: the error holds the title: %s", tc.name, res.body)
		}
	}
	h.wantRows(t, "the refused requests", before)

	// A handle nobody has is 404 and names the field the client sent; the owner is
	// resolved before the assignee, and nothing is written once either fails.
	for _, tc := range []struct {
		name, owner, assignee, field string
	}{
		{"an owner nobody has", "nobody", "", "owner"},
		{"an assignee nobody has", "ada", "nobody", "assignee"},
		{"neither exists", "nobody", "nobody-either", "owner"},
	} {
		body := `{"title":"` + taskCanary + `","objective":"o","owner":"` + tc.owner + `","assignee":"` + tc.assignee + `"}`
		res := h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), body))
		res.failure(t, tc.name, 404, "not_found", map[string]string{"field": tc.field, "rule": "no_such_principal"})
		if strings.Contains(res.body, taskCanary) {
			t.Errorf("%s: the error holds the title: %s", tc.name, res.body)
		}
	}
	h.wantRows(t, "the handles nobody has", before)

	// A handle that only another workspace has is no handle of this one
	// (TEST-NEG-01), and neither workspace changes.
	other := newFixture(t)
	if _, err := other.svc.Tenancy.AddPrincipal(ctx, other.human, tenancy.AddPrincipalInput{Handle: "zoe", Kind: tenancy.KindHuman, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	otherBefore := countTaskRows(t, h.pool, other.ws.ID)
	h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), `{"title":"t","objective":"o","owner":"zoe"}`)).
		failure(t, "an owner of another workspace", 404, "not_found", map[string]string{"field": "owner", "rule": "no_such_principal"})
	h.do(t, jsonPost("/tasks", h.fresh(), uuid.NewString(), `{"title":"t","objective":"o","owner":"ada","assignee":"zoe"}`)).
		failure(t, "an assignee of another workspace", 404, "not_found", map[string]string{"field": "assignee", "rule": "no_such_principal"})
	h.wantRows(t, "the handles of another workspace", before)
	if got := countTaskRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's task rows are %+v, want %+v", got, otherBefore)
	}

	if strings.Contains(h.logs.String(), taskCanary) {
		t.Errorf("the log holds the content of a task:\n%s", h.logs)
	}
}

func TestIntegrationGETTaskReturnsTheTaskToEveryKindOfCaller(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	tk := h.newTask(t)
	want := asDocument(t, wire.NewTask(tk, ""))

	for _, c := range h.anyCredential() {
		res := h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, ""), credential: c.credential})
		doc := res.success(t, c.who, "cohivela.task.v1")
		// A read carries no key, so the document has no idempotency_key, as in the CLI.
		wantKeys(t, c.who, doc, append(strings.Fields(taskFields), "schema")...)
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("%s: the document differs from the CLI's:\n got %v\nwant %v", c.who, doc, want)
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/tasks/{id}" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	// A GET never reads its body.
	h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, ""), credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		success(t, "a GET with a body", "cohivela.task.v1")

	// This route lists no query parameter.
	h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, ""), query: "revision=1", credential: h.fresh()}).
		failure(t, "an unknown query parameter", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, ""), query: "%zz", credential: h.fresh()}).
		failure(t, "a query that does not parse", 400, "invalid", map[string]string{"field": "query", "rule": "malformed"})

	// The id is a UUID in its canonical form, checked before the query.
	id := tk.ID.String()
	for _, bad := range []string{"not-a-uuid", "latest", strings.ReplaceAll(id, "-", ""), "urn:uuid:" + id, id + "0", "%7B" + id + "%7D"} {
		h.do(t, request{method: http.MethodGet, path: "/tasks/" + bad, query: "x=1", credential: h.fresh()}).
			failure(t, "a task id of "+bad, 400, "invalid", map[string]string{"field": "task_id", "rule": "uuid"})
	}
	unknown := uuid.NewString()
	h.do(t, request{method: http.MethodGet, path: "/tasks/" + unknown, credential: h.fresh()}).
		failure(t, "a task nobody created", 404, "not_found", map[string]string{"task_id": unknown})
}

func TestIntegrationPOSTTaskTransitionsMovesATaskGuardedByItsExpectedRevision(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	tk := h.newTask(t)
	path := taskPath(tk.ID, "/transitions")
	post := func(credential, body string, keys ...string) reply {
		return h.do(t, request{method: http.MethodPost, path: path, credential: credential, keys: keys, body: body})
	}
	before := h.rows(t)

	first := post(h.f.token.Secret, moveBody("ready", 1))
	doc := first.success(t, "move", "cohivela.task.v1")
	// A move carries no key, so its document has no idempotency_key, as in the CLI.
	wantKeys(t, "move", doc, append(strings.Fields(taskFields), "schema")...)
	if doc["id"] != tk.ID.String() || doc["state"] != "ready" || doc["revision"] != float64(2) {
		t.Errorf("move = %s", first.body)
	}
	if want := asDocument(t, wire.NewTask(h.stored(t, tk.ID), "")); !reflect.DeepEqual(doc, want) {
		t.Errorf("the document differs from the CLI's:\n got %v\nwant %v", doc, want)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/tasks/{id}/transitions" || line["status"] != float64(200) || line["actor_kind"] != "agent" {
		t.Errorf("request line = %v", line)
	}

	// The route takes no key, whatever Idempotency-Key lines the request carries.
	moved := post(h.fresh(), moveBody("in_progress", 2), "k-1", "k-2").success(t, "a move with two key lines", "cohivela.task.v1")
	if moved["state"] != "in_progress" || moved["revision"] != float64(3) {
		t.Errorf("a move with two key lines = %v", moved)
	}
	current := h.stored(t, tk.ID)
	rows := h.rows(t)
	if want := (taskRows{before.tasks, before.transitions + 2, before.subjects, before.keys}); rows != want {
		t.Errorf("rows after two moves = %+v, want %+v: a move claims no key", rows, want)
	}

	// A revision that is not the current one is refused with the current revision,
	// and a move is not replayed: the revision it expected is gone.
	post(h.f.token.Secret, moveBody("in_review", 2)).
		failure(t, "a stale revision", 409, "revision_conflict", map[string]string{"expected_revision": "2", "current_revision": "3"})
	post(h.f.token.Secret, moveBody("ready", 1)).
		failure(t, "the first move again", 409, "revision_conflict", map[string]string{"expected_revision": "1", "current_revision": "3"})
	post(h.f.token.Secret, moveBody("in_review", 4)).
		failure(t, "a revision from the future", 409, "revision_conflict", map[string]string{"expected_revision": "4", "current_revision": "3"})
	h.wantTask(t, "the stale moves", current)

	for _, tc := range []struct {
		name, body string
		details    map[string]string
	}{
		{"no expected revision", `{"state":"in_review"}`, map[string]string{"field": "expected_revision", "rule": "required"}},
		{"a null expected revision", `{"state":"in_review","expected_revision":null}`, map[string]string{"field": "expected_revision", "rule": "required"}},
		{"an expected revision of zero", `{"state":"in_review","expected_revision":0}`, map[string]string{"field": "expected_revision", "rule": "min_1"}},
		{"a negative expected revision", `{"state":"in_review","expected_revision":-1}`, map[string]string{"field": "expected_revision", "rule": "min_1"}},
		{"an expected revision that is a string", `{"state":"in_review","expected_revision":"3"}`, map[string]string{"field": "body", "rule": "malformed"}},
		{"an expected revision with a fraction", `{"state":"in_review","expected_revision":3.5}`, map[string]string{"field": "body", "rule": "malformed"}},
		{"no state", `{"expected_revision":3}`, map[string]string{"field": "state", "rule": "required"}},
		{"an empty state", `{"state":"","expected_revision":3}`, map[string]string{"field": "state", "rule": "required"}},
		{"neither", `{}`, map[string]string{"field": "state", "rule": "required"}},
		{"a state that does not exist", moveBody("nope", 3), map[string]string{"field": "state", "rule": "unknown_state"}},
		{"a move the state machine lacks", moveBody("ready", 3), map[string]string{"from": "in_progress", "to": "ready", "rule": "no_such_transition"}},
		{"a reason the move requires, missing", moveBody("blocked", 3), map[string]string{"field": "reason", "rule": "required"}},
		{"a reason that is too long", `{"state":"in_review","expected_revision":3,"reason":"` + strings.Repeat("r", 8193) + `"}`, map[string]string{"field": "reason", "rule": "max_bytes"}},
		{"a field of another route", `{"state":"in_review","expected_revision":3,"subject_key":"x"}`, map[string]string{"field": "body", "rule": "malformed"}},
	} {
		post(h.f.token.Secret, tc.body).failure(t, tc.name, 400, "invalid", tc.details)
	}
	h.wantTask(t, "the refused requests", current)
	h.wantRows(t, "the refused requests", rows)

	// The checks run in the order of 09 §9.4: the task id, then the query, then the body.
	h.do(t, request{method: http.MethodPost, path: "/tasks/not-a-uuid/transitions", query: "x=1", credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		failure(t, "a task id before the query", 400, "invalid", map[string]string{"field": "task_id", "rule": "uuid"})
	h.do(t, request{method: http.MethodPost, path: path, query: "x=1", credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		failure(t, "a query before the body", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	unknown := uuid.NewString()
	h.do(t, request{method: http.MethodPost, path: "/tasks/" + unknown + "/transitions", credential: h.fresh(), body: moveBody("ready", 1)}).
		failure(t, "a task nobody created", 404, "not_found", map[string]string{"task_id": unknown})

	// A reason is kept, and reaches no log line or error.
	blocked := post(h.f.token.Secret, `{"state":"blocked","expected_revision":3,"reason":"waiting `+taskCanary+`"}`).
		success(t, "a move with a reason", "cohivela.task.v1")
	if blocked["state"] != "blocked" || blocked["revision"] != float64(4) {
		t.Errorf("a move with a reason = %v", blocked)
	}
	post(h.f.token.Secret, moveBody("in_progress", 4)).success(t, "unblock", "cohivela.task.v1")
	post(h.fresh(), moveBody("in_review", 5)).success(t, "to review", "cohivela.task.v1")
	current = h.stored(t, tk.ID)
	rows = h.rows(t)
	if current.State != task.StateInReview || current.Revision != 6 {
		t.Fatalf("the task is %s at revision %d, want in_review at 6", current.State, current.Revision)
	}

	// Moves to done and cancelled, and reopening, are for a person (03 §3.7), and a
	// refused one leaves the task as it was.
	post(h.f.token.Secret, moveBody("done", 6)).
		failure(t, "an agent to done", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "agent"})
	post(h.robotToken.Secret, `{"state":"cancelled","expected_revision":6,"reason":"no longer needed"}`).
		failure(t, "a service to cancelled", 403, "forbidden", map[string]string{"rule": "kind_not_allowed", "actor_kind": "service"})
	h.wantTask(t, "the refused moves to done and cancelled", current)
	h.wantRows(t, "the refused moves to done and cancelled", rows)

	done := post(h.fresh(), moveBody("done", 6)).success(t, "a person to done", "cohivela.task.v1")
	if done["state"] != "done" || done["revision"] != float64(7) {
		t.Errorf("a person to done = %v", done)
	}
	current = h.stored(t, tk.ID)
	rows = h.rows(t)
	post(h.f.token.Secret, `{"state":"ready","expected_revision":7,"reason":"it came back"}`).
		failure(t, "an agent reopens", 403, "forbidden", map[string]string{"rule": "human_only", "from": "done", "to": "ready", "actor_kind": "agent"})
	post(h.robotToken.Secret, `{"state":"ready","expected_revision":7,"reason":"it came back"}`).
		failure(t, "a service reopens", 403, "forbidden", map[string]string{"rule": "human_only", "actor_kind": "service"})
	// The shape of the request is checked before the caller's authority (02 §2.6).
	post(h.f.token.Secret, moveBody("ready", 7)).
		failure(t, "an agent reopens without a reason", 400, "invalid", map[string]string{"field": "reason", "rule": "required"})
	h.wantTask(t, "the refused reopens", current)
	h.wantRows(t, "the refused reopens", rows)

	// A person reopens it, with a stale login: moving a task is no step-up operation.
	reopened := post(h.login(offset(-time.Hour)), `{"state":"ready","expected_revision":7,"reason":"it came back"}`).
		success(t, "a person reopens", "cohivela.task.v1")
	if reopened["state"] != "ready" || reopened["revision"] != float64(8) {
		t.Errorf("a person reopens = %v", reopened)
	}

	if strings.Contains(h.logs.String(), taskCanary) {
		t.Errorf("the log holds a reason:\n%s", h.logs)
	}
}

func TestIntegrationPOSTTaskSubjectsAddsASubjectAndAReplayReturnsTheSameDocument(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	tk := h.newTask(t)
	path := taskPath(tk.ID, "/subjects")
	key := uuid.NewString()
	before := h.rows(t)

	first := h.do(t, jsonPost(path, h.f.token.Secret, key, `{"subject_key":"docs/cache:engine"}`))
	doc := first.success(t, "add a subject", "cohivela.done.v1")
	wantKeys(t, "add a subject", doc, "schema", "idempotency_key")
	if doc["idempotency_key"] != key {
		t.Errorf("add a subject = %s", first.body)
	}
	if line := h.requestLog(t); line["route"] != "POST /v1/workspaces/{ws}/tasks/{id}/subjects" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	// The brief now names the subject, which has no decision record yet.
	b, err := h.f.svc.Briefs.Get(postgrestest.Context(t), h.f.human, tk.ID)
	if err != nil || len(b.Omissions) != 1 || b.Omissions[0].SubjectKey != "docs/cache:engine" {
		t.Errorf("brief omissions = %v (%v), want the one subject", b.Omissions, err)
	}
	after := h.rows(t)
	if want := (taskRows{before.tasks, before.transitions, before.subjects + 1, before.keys + 1}); after != want {
		t.Errorf("rows after the first call = %+v, want %+v", after, want)
	}

	replay := h.do(t, jsonPost(path, h.f.token.Secret, key, `{"subject_key":"docs/cache:engine"}`))
	replay.success(t, "replay", "cohivela.done.v1")
	if replay.body != first.body {
		t.Errorf("replay = %s, want the first document %s", replay.body, first.body)
	}
	h.wantRows(t, "replay", after)
	h.do(t, jsonPost(path, h.f.token.Secret, key, `{"subject_key":"docs/other"}`)).
		failure(t, "the same key, another subject", 409, "idempotency_conflict", nil)
	h.do(t, jsonPost(path, h.f.token.Secret, uuid.NewString(), `{"subject_key":"docs/cache:engine"}`)).
		failure(t, "a subject that is added already", 409, "conflict", map[string]string{"field": "subject_key", "rule": "already_added"})
	h.wantRows(t, "the refused requests", after)

	// Every kind of caller may add one, a stale login included: no step-up.
	for i, c := range h.anyCredential() {
		body := `{"subject_key":"by/caller-` + strconv.Itoa(i) + `"}`
		res := h.do(t, jsonPost(path, c.credential, uuid.NewString(), body))
		res.success(t, c.who, "cohivela.done.v1")
	}
	after = h.rows(t)

	for _, tc := range []struct {
		name, body, field, rule string
	}{
		{"no subject key", `{}`, "subject_key", "required"},
		{"an empty subject key", `{"subject_key":""}`, "subject_key", "required"},
		{"a subject key that is not one", `{"subject_key":"Bad Key"}`, "subject_key", "format"},
		{"a subject key that is too long", `{"subject_key":"` + strings.Repeat("k", 129) + `"}`, "subject_key", "format"},
		{"a field of another route", `{"subject_key":"a/b","state":"ready"}`, "body", "malformed"},
	} {
		h.do(t, jsonPost(path, h.fresh(), uuid.NewString(), tc.body)).
			failure(t, tc.name, 400, "invalid", map[string]string{"field": tc.field, "rule": tc.rule})
	}
	h.wantRows(t, "the refused requests", after)

	// The task id comes first, then the query, the key and the body.
	h.do(t, request{method: http.MethodPost, path: "/tasks/not-a-uuid/subjects", credential: h.fresh(), body: `{"subject_key":"a/b"}`}).
		failure(t, "a task id before the key", 400, "invalid", map[string]string{"field": "task_id", "rule": "uuid"})
	unknown := uuid.NewString()
	h.do(t, jsonPost("/tasks/"+unknown+"/subjects", h.fresh(), uuid.NewString(), `{"subject_key":"a/b"}`)).
		failure(t, "a task nobody created", 404, "not_found", map[string]string{"rule": "no_such_task"})
	h.wantRows(t, "the refused requests", after)
}

func TestIntegrationGETTaskBriefReturnsTheBriefOfTheTask(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	ctx := postgrestest.Context(t)
	tk := h.newTask(t)
	agent := tenancy.Actor{WorkspaceID: h.f.ws.ID, PrincipalID: h.f.agent.ID, Kind: tenancy.KindAgent}
	owner := h.f.human.PrincipalID
	if _, err := h.f.svc.Decisions.Propose(ctx, agent, decision.ProposeInput{
		SubjectKey: "cache/engine", OwnerID: &owner, Title: "Cache engine", Context: "Which cache",
		Chosen:         decision.Option{Key: "redis", Summary: "Use redis", Rationale: "It is already run"},
		Alternatives:   []decision.Alternative{{Key: "memcached", Summary: "Use memcached", RejectionReason: "No persistence"}},
		IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	// The subjects go in over HTTP: one with a proposal and one with no record.
	for _, subject := range []string{"cache/engine", "no/record"} {
		h.do(t, jsonPost(taskPath(tk.ID, "/subjects"), h.f.token.Secret, uuid.NewString(), `{"subject_key":"`+subject+`"}`)).
			success(t, "add "+subject, "cohivela.done.v1")
	}
	wantBrief, err := h.f.svc.Briefs.Get(ctx, h.f.human, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := asDocument(t, wire.NewBrief(wantBrief))
	generated := func(name string, doc map[string]any) {
		t.Helper()
		at := parseTime(t, doc["generated_at"])
		if d := time.Since(at); d < -time.Minute || d > time.Minute {
			t.Errorf("%s: generated_at = %v, want about now", name, at)
		}
		delete(doc, "generated_at")
	}
	generated("the service's brief", want)

	for _, c := range h.anyCredential() {
		res := h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, "/brief"), credential: c.credential})
		doc := res.success(t, c.who, "cohivela.brief.v1")
		wantKeys(t, c.who, doc, "schema", "generated_at", "task", "subjects", "omissions")
		generated(c.who, doc)
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("%s: the document differs from the service's brief:\n got %v\nwant %v", c.who, doc, want)
		}
	}
	if line := h.requestLog(t); line["route"] != "GET /v1/workspaces/{ws}/tasks/{id}/brief" || line["status"] != float64(200) {
		t.Errorf("request line = %v", line)
	}
	res := h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, "/brief"), credential: h.fresh()})
	doc := res.success(t, "the brief", "cohivela.brief.v1")
	subjects, _ := doc["subjects"].([]any)
	omissions, _ := doc["omissions"].([]any)
	// A subject with a record but no accepted revision is shown and also omitted,
	// since the brief has no answer for it yet; one with no record is only omitted.
	if len(subjects) != 1 || len(omissions) != 2 {
		t.Fatalf("the brief has %d subjects and %d omissions, want 1 and 2: %s", len(subjects), len(omissions), res.body)
	}
	if s, _ := subjects[0].(map[string]any); s["subject_key"] != "cache/engine" || s["latest_revision"] != float64(1) || s["pending"] == nil || s["accepted"] != nil {
		t.Errorf("the subject with a proposal = %v, want a pending revision 1 and no accepted one", s)
	}
	for i, wantOmission := range []struct{ key, reason string }{{"cache/engine", "no_accepted_revision"}, {"no/record", "no_decision_record"}} {
		if o, _ := omissions[i].(map[string]any); o["subject_key"] != wantOmission.key || o["reason"] != wantOmission.reason {
			t.Errorf("omission %d = %v, want %s with the reason %s", i, o, wantOmission.key, wantOmission.reason)
		}
	}

	// A GET never reads its body, and the route lists no query parameter.
	h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, "/brief"), credential: h.fresh(), body: "not json", contentType: "text/plain"}).
		success(t, "a GET with a body", "cohivela.brief.v1")
	h.do(t, request{method: http.MethodGet, path: taskPath(tk.ID, "/brief"), query: "revision_no=1", credential: h.fresh()}).
		failure(t, "an unknown query parameter", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
	h.do(t, request{method: http.MethodGet, path: "/tasks/not-a-uuid/brief", query: "x=1", credential: h.fresh()}).
		failure(t, "a task id before the query", 400, "invalid", map[string]string{"field": "task_id", "rule": "uuid"})
	unknown := uuid.NewString()
	h.do(t, request{method: http.MethodGet, path: "/tasks/" + unknown + "/brief", credential: h.fresh()}).
		failure(t, "a task nobody created", 404, "not_found", map[string]string{"task_id": unknown})
}

// TestIntegrationATaskOfAnotherWorkspaceIsNotFound is the cross-workspace case of
// TEST-NEG-01 for every route that names a task: a caller whose kind may do the
// operation gets 404, never 403, and neither workspace changes.
func TestIntegrationATaskOfAnotherWorkspaceIsNotFound(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	other := newFixture(t)
	ctx := postgrestest.Context(t)
	theirs, err := other.svc.Tasks.Create(ctx, other.human, task.CreateInput{Title: "Theirs", Objective: "Not yours", Kind: task.KindEngineering,
		OwnerID: other.human.PrincipalID, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.svc.Tasks.AddSubject(ctx, other.human, task.AddSubjectInput{TaskID: theirs.ID, SubjectKey: "theirs/subject", IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	before, otherBefore := h.rows(t), countTaskRows(t, h.pool, other.ws.ID)
	id := theirs.ID.String()

	for _, c := range []struct{ who, credential string }{{"an agent", h.f.token.Secret}, {"a person", h.fresh()}} {
		for _, tc := range []struct {
			name string
			req  request
			want map[string]string
		}{
			{"read", request{method: http.MethodGet, path: taskPath(theirs.ID, "")}, map[string]string{"task_id": id}},
			{"brief", request{method: http.MethodGet, path: taskPath(theirs.ID, "/brief")}, map[string]string{"task_id": id}},
			{"move", request{method: http.MethodPost, path: taskPath(theirs.ID, "/transitions"), body: moveBody("ready", 1)}, map[string]string{"task_id": id}},
			{"add a subject", jsonPost(taskPath(theirs.ID, "/subjects"), "", uuid.NewString(), `{"subject_key":"mine/subject"}`), map[string]string{"rule": "no_such_task"}},
		} {
			tc.req.credential = c.credential
			h.do(t, tc.req).failure(t, c.who+": "+tc.name, 404, "not_found", tc.want)
		}
	}
	h.wantRows(t, "the refused requests", before)
	if got := countTaskRows(t, h.pool, other.ws.ID); got != otherBefore {
		t.Errorf("the other workspace's task rows are %+v, want %+v", got, otherBefore)
	}
	if got, err := other.svc.Tasks.Get(ctx, other.human, theirs.ID); err != nil || got.State != task.StateBacklog || got.Revision != 1 {
		t.Errorf("the other workspace's task = (%v, %v), want it in backlog at revision 1", got, err)
	}
}

// The routes that take a request document, each with a valid one and the name of
// its first field, which a body over the limit fills.
func taskBodyRoutes(tk task.Task) []struct{ name, path, valid, first string } {
	return []struct{ name, path, valid, first string }{
		{"create a task", "/tasks", `{"title":"t","objective":"o","owner":"ada"}`, "title"},
		{"move a task", taskPath(tk.ID, "/transitions"), moveBody("ready", 1), "state"},
		{"add a subject", taskPath(tk.ID, "/subjects"), `{"subject_key":"a/b"}`, "subject_key"},
	}
}

func TestIntegrationEveryKeyedTaskRouteNeedsExactlyOneIdempotencyKey(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	tk := h.newTask(t)
	before := h.rows(t)
	for _, rt := range taskBodyRoutes(tk) {
		if rt.name == "move a task" {
			continue // a move is guarded by its expected revision, takes no key and ignores the header
		}
		post := func(name string, keys []string, rule string) {
			res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: keys, body: rt.valid})
			res.failure(t, rt.name+": "+name, 400, "invalid", map[string]string{"field": "idempotency_key", "rule": rule})
		}
		post("no key", nil, "required")
		post("two key lines", []string{uuid.NewString(), uuid.NewString()}, "repeated")
		// The service checks the format of the one key there is.
		for _, bad := range []string{"", "has\ttab", strings.Repeat("k", 129)} {
			post("a key that is not one", []string{bad}, "printable_ascii_1_128")
		}
		// The checks run in the order of 09 §9.4: the query, then the key, then the body.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), query: "x=1", body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": a query before the key", 400, "invalid", map[string]string{"field": "query", "rule": "unknown_parameter"})
		res = h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), body: "not json", contentType: "text/plain"})
		res.failure(t, rt.name+": the key before the body", 400, "invalid", map[string]string{"field": "idempotency_key", "rule": "required"})
	}
	h.wantRows(t, "the refused requests", before)
}

func TestIntegrationATaskRequestDocumentIsDecodedStrictly(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	tk := h.newTask(t)
	before := h.rows(t)
	for _, rt := range taskBodyRoutes(tk) {
		tests := []struct {
			name, contentType, body, rule string
		}{
			{"a field that does not exist", "", strings.TrimSuffix(rt.valid, "}") + `,"canary":"` + taskCanary + `"}`, "malformed"},
			{"a document that is a list", "", `[` + rt.valid + `]`, "malformed"},
			{"syntax that is not JSON", "", `{"` + rt.first + `":`, "malformed"},
			{"a second document", "", rt.valid + rt.valid, "trailing_data"},
			{"text after the document", "", rt.valid + ` x`, "trailing_data"},
			{"no body", "application/json", ``, "empty"},
			{"the wrong content type", "text/plain", rt.valid, "content_type"},
			{"another charset", "application/json; charset=latin1", rt.valid, "content_type"},
			{"a body over 1 MiB", "", `{"` + rt.first + `":"` + strings.Repeat("h", maxBody) + `"}`, "too_large"},
		}
		for _, c := range strictMemberCases(rt.valid, rt.first) {
			tests = append(tests, struct{ name, contentType, body, rule string }{c.name, "", c.body, "malformed"})
		}
		for _, tt := range tests {
			r := jsonPost(rt.path, h.fresh(), uuid.NewString(), tt.body)
			r.contentType = tt.contentType
			res := h.do(t, r)
			doc := res.failure(t, rt.name+": "+tt.name, 400, "invalid", map[string]string{"field": "body", "rule": tt.rule})
			if strings.Contains(res.body, taskCanary) || len(doc.Error.Message) > 200 {
				t.Errorf("%s: %s: the error echoes the document: %.200s", rt.name, tt.name, res.body)
			}
		}
		// A request with no body and no Content-Type at all.
		res := h.do(t, request{method: http.MethodPost, path: rt.path, credential: h.fresh(), keys: []string{uuid.NewString()}})
		res.failure(t, rt.name+": no body and no content type", 400, "invalid", map[string]string{"field": "body", "rule": "content_type"})
	}
	h.wantRows(t, "the refused requests", before)
	h.wantTask(t, "the refused requests", tk)
	if strings.Contains(h.logs.String(), taskCanary) {
		t.Errorf("the log holds the document:\n%s", h.logs)
	}
}

func TestIntegrationAnUnknownRouteOrMethodOfTheTaskRoutesIsNotFoundAfterAuthentication(t *testing.T) {
	t.Parallel()
	h := newTaskAPI(t)
	id := uuid.NewString()
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/tasks"},                        // there is no list of tasks
		{http.MethodPut, "/tasks"},                        // a route with another method
		{http.MethodPost, "/tasks/" + id},                 // a GET route
		{http.MethodDelete, "/tasks/" + id},               // likewise
		{http.MethodGet, "/tasks/" + id + "/transitions"}, // a POST route
		{http.MethodGet, "/tasks/" + id + "/subjects"},    // a POST route
		{http.MethodPost, "/tasks/" + id + "/brief"},      // a GET route
		{http.MethodGet, "/tasks/" + id + "/history"},     // no such route
	} {
		res := h.do(t, request{method: c.method, path: c.path, credential: h.fresh()})
		res.failure(t, c.method+" "+c.path, 404, "not_found", map[string]string{"rule": "no_such_route"})
		// Before authentication it is the one 401, which names no route.
		res = h.do(t, request{method: c.method, path: c.path})
		if res.status != 401 || res.body != unauthenticatedBody {
			t.Errorf("%s %s without a credential = %d %s, want the one 401", c.method, c.path, res.status, res.body)
		}
	}
}

// TestTheErrorsOfTheTaskRoutesNameTheFieldsOfTheRequest: the service names the
// IDs of the owner and the assignee and the state a move goes "to", where the
// request document has owner, assignee and state, so an error is renamed to the
// field the client sent (09 §9.4). Only the field detail changes. The assignee
// cannot be reached over HTTP, since its handle is resolved in the workspace
// first, so its mapping is tested here.
func TestTheErrorsOfTheTaskRoutesNameTheFieldsOfTheRequest(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	tests := []struct {
		name      string
		rename    func(error) error
		err       error
		wantField string // "" when the error has no field
	}{
		{"the owner", createTaskError, errs.E(errs.Invalid, "task.Create", map[string]string{"field": "owner_id", "rule": "human_principal_in_workspace"}, cause), "owner"},
		{"the assignee", createTaskError, errs.E(errs.Invalid, "task.Create", map[string]string{"field": "assignee_id", "rule": "principal_in_workspace"}, cause), "assignee"},
		{"the state of a move", moveTaskError, errs.E(errs.Invalid, "task.Transition", map[string]string{"field": "to", "rule": "unknown_state"}, cause), "state"},
		{"a field of a create that is the request's own", createTaskError, errs.E(errs.Invalid, "task.Create", map[string]string{"field": "title", "rule": "max_chars"}, cause), "title"},
		{"a field of a move that is the request's own", moveTaskError, errs.E(errs.Invalid, "task.Transition", map[string]string{"field": "expected_revision", "rule": "min_1"}, cause), "expected_revision"},
		{"the owner of a move, which has none", moveTaskError, errs.E(errs.Invalid, "task.Transition", map[string]string{"field": "owner_id", "rule": "x"}, cause), "owner_id"},
		{"the state of a create, which has none", createTaskError, errs.E(errs.Invalid, "task.Create", map[string]string{"field": "to", "rule": "x"}, cause), "to"},
		{"the values of a missing edge", moveTaskError, errs.E(errs.Invalid, "task.CheckTransition", map[string]string{"from": "done", "to": "backlog", "rule": "no_such_transition"}, cause), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orig, _ := errors.AsType[*errs.Error](tt.err)
			got, ok := errors.AsType[*errs.Error](tt.rename(tt.err))
			if !ok || got.Kind != orig.Kind || got.Op != orig.Op || !errors.Is(got, cause) {
				t.Fatalf("renamed error = %v, want the same kind, operation and cause", got)
			}
			if got.Detail["field"] != tt.wantField {
				t.Errorf("field = %q, want %q", got.Detail["field"], tt.wantField)
			}
			for k, v := range orig.Detail {
				if k != "field" && got.Detail[k] != v {
					t.Errorf("detail %s = %q, want the unchanged %q", k, got.Detail[k], v)
				}
			}
			if len(got.Detail) != len(orig.Detail) {
				t.Errorf("details = %v, want the keys of %v", got.Detail, orig.Detail)
			}
		})
	}
}
