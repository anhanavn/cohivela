package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// The route that tests mount through handlerFor to exercise authed's step-up
// check. It exists in no production table.
const (
	stepUpProbeSegment = "test-step-up"
	stepUpProbePattern = "POST /v1/workspaces/{ws}/" + stepUpProbeSegment
)

// needName spells a stepUpNeed for a failure message.
func needName(n stepUpNeed) string {
	if n == stepUp {
		return "stepUp"
	}
	return "noStepUp"
}

// TestTheProductionRouteTableHasTheWrittenOutNeeds lists every production route
// with its step-up need, written out here and never derived from the table. It
// fails when the table has a route the list lacks, when the list has one the
// table lacks, and when a route's need in the table differs from the one below
// (TEST-E2E-08). A route that is built later is added to the list in the change
// that builds it. Each stepUp entry names the bold row of 03 §3.7 it is.
func TestTheProductionRouteTableHasTheWrittenOutNeeds(t *testing.T) {
	t.Parallel()
	const ws = "/v1/workspaces/{ws}"
	want := map[string]stepUpNeed{
		"GET " + ws + "/me": noStepUp, // not an operation of 03 §3.7

		"GET " + ws + "/principals": noStepUp, // "List principals": no step-up

		// 03 §3.7, "Add a principal" (bold).
		"POST " + ws + "/principals": stepUp,
		// 03 §3.7, "Server mode: disable a principal" (bold).
		"POST " + ws + "/principals/{handle}/disable": stepUp,
		// 03 §3.7, "Server mode: link an identity" (bold).
		"POST " + ws + "/principals/{handle}/identities": stepUp,

		// 03 §3.7, "Server mode: list tokens (never their secrets)": not bold, so no step-up.
		"GET " + ws + "/tokens": noStepUp,
		// 03 §3.7, "Server mode: issue or revoke a token" (bold), issue.
		"POST " + ws + "/tokens": stepUp,
		// 03 §3.7, "Server mode: issue or revoke a token" (bold), revoke.
		"POST " + ws + "/tokens/{id}/revoke": stepUp,

		// 03 §3.7, "Create task (with optional assignee), add subject": not bold, so no step-up.
		"POST " + ws + "/tasks": noStepUp,
		// A read of one task: no row of 03 §3.7 that is bold covers it, so no step-up.
		"GET " + ws + "/tasks/{id}": noStepUp,
		// 03 §3.7, "Move task" and "Move task to done or cancelled, reopen": not bold, so no
		// step-up; the human-only moves are the service's check, not a recent login.
		"POST " + ws + "/tasks/{id}/transitions": noStepUp,
		// 03 §3.7, "Create task (with optional assignee), add subject": not bold, so no step-up.
		"POST " + ws + "/tasks/{id}/subjects": noStepUp,
		// 03 §3.7, "Read a brief, a record or history": not bold, so no step-up.
		"GET " + ws + "/tasks/{id}/brief": noStepUp,

		// 03 §3.7, "Propose revision (the first one creates the record)": not bold, so no step-up.
		"POST " + ws + "/decisions/{subject}/revisions": noStepUp,
		// 03 §3.7, "Read a brief, a record or history": not bold, so no step-up.
		"GET " + ws + "/decisions/{subject}": noStepUp,
		// 03 §3.7, "Accept or reject a revision" (bold).
		"POST " + ws + "/decisions/{subject}/revisions/{n}/decision": stepUp,

		// 03 §3.7, "Declare a dependency" (bold).
		"POST " + ws + "/decisions/{subject}/dependencies": stepUp,
		// 03 §3.7, "Record a dependency version": not bold, so no step-up; who may record is
		// the service's check.
		"POST " + ws + "/dependencies/{key}/versions": noStepUp,
		// 03 §3.7, "Record a validation" (bold).
		"POST " + ws + "/decisions/{subject}/validations": stepUp,
		// 03 §3.7, "Run the revalidation scan": not bold, so no step-up.
		"POST " + ws + "/revalidation/scan": noStepUp,
		// 03 §3.7, "List revalidation items": not bold, so no step-up.
		"GET " + ws + "/revalidation/items": noStepUp,

		// The catch-alls answer 404 after authentication, and decide nothing.
		ws:       noStepUp,
		ws + "/": noStepUp,
	}
	a, _, _ := newTestAPI(nil)
	got := map[string]stepUpNeed{}
	for _, rt := range a.routeTable() {
		if _, dup := got[rt.pattern]; dup {
			t.Errorf("route %q is in the production table twice", rt.pattern)
		}
		got[rt.pattern] = rt.need
		if rt.handler == nil {
			t.Errorf("route %q has no handler", rt.pattern)
		}
		if strings.Contains(rt.pattern, stepUpProbeSegment) {
			t.Errorf("route %q is the test-only step-up route, which no production table has", rt.pattern)
		}
	}
	for pattern, need := range want {
		switch gotNeed, ok := got[pattern]; {
		case !ok:
			t.Errorf("the list has route %q, which the production table lacks", pattern)
		case gotNeed != need:
			t.Errorf("route %q needs %s in the production table, want %s", pattern, needName(gotNeed), needName(need))
		}
	}
	for pattern := range got {
		if _, ok := want[pattern]; !ok {
			t.Errorf("the production table has route %q, which the written-out list lacks", pattern)
		}
	}
}

// TestEveryProductionRouteAnswersTheOne401ToARequestWithoutACredential walks the
// production table itself, so that a route added later is covered without a
// line here: before authentication nothing of a route shows, not even whether it
// exists (§9.4), and no service is reached.
func TestEveryProductionRouteAnswersTheOne401ToARequestWithoutACredential(t *testing.T) {
	t.Parallel()
	a, logs, clk := newTestAPI(nil)
	h := a.handler()
	filler := strings.NewReplacer("{ws}", "acme", "{handle}", "bot", "{id}", "0198a000-0000-7000-8000-000000000001",
		"{subject}", "docs%2Fcache%3Aengine", "{key}", "contract%3Areserve-ip", "{n}", "1")
	routes := a.routeTable()
	for _, rt := range routes {
		method, target, found := strings.Cut(rt.pattern, " ")
		if !found { // a pattern for every method
			method, target = http.MethodGet, rt.pattern
		}
		// Every request comes from one address, which has 10 tokens before
		// authentication (§9.7): the clock moves on so that a table with more routes
		// than that is still answered by each route, and no limit decides this test.
		clk.advance(time.Second)
		w := do(h, method, filler.Replace(target), nil, strings.NewReader(`{"handle":"x","kind":"agent"}`))
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Body.String() != mustJSON(t, unauthenticatedDoc) {
			t.Errorf("%s = %d %s (WWW-Authenticate %q), want the one 401", rt.pattern, w.Code, w.Body, w.Header().Get("WWW-Authenticate"))
		}
	}
	lines := logs.lines(t)
	if len(lines) != len(routes) {
		t.Fatalf("%d log lines for %d requests", len(lines), len(routes))
	}
	for i, rt := range routes {
		if lines[i]["failure_reason"] != "no_bearer_credential" || lines[i]["route"] != rt.pattern {
			t.Errorf("log line of %s = %v, want its pattern and the reason no_bearer_credential", rt.pattern, lines[i])
		}
	}
}

func TestARouteThatDoesNotSayWhatItNeedsNeedsStepUp(t *testing.T) {
	t.Parallel()
	if got := (route{}).need; got != stepUp {
		t.Errorf("the zero need = %d, want stepUp (%d): a route that forgets it must not be the looser one", got, stepUp)
	}
}

// TestReadyzLogsTheSQLStateWhenTheDatabaseCausedTheFailure: the public body of a
// failed /readyz names nothing, so the log line is where an operator finds the
// SQLSTATE and the reason; only a 5-character SQLSTATE code is ever logged
// (§9.7).
func TestReadyzLogsTheSQLStateWhenTheDatabaseCausedTheFailure(t *testing.T) {
	t.Parallel()
	cause := errors.New(canaryCause)
	tests := []struct {
		name     string
		err      error
		reason   string
		sqlstate string // "" when the line must not carry the attribute
	}{
		{"the version table is missing", errs.E(errs.Unavailable, "migrations.CheckCurrent", map[string]string{"rule": "schema_behind", "sqlstate": "42P01"}, cause), "schema_behind", "42P01"},
		{"the database refuses the connection", errs.E(errs.Unavailable, "postgres.Classify", map[string]string{"sqlstate": "53300"}, cause), "not_ready", "53300"},
		{"a reason and no SQLSTATE", errs.E(errs.Unavailable, "migrations.CheckCurrent", map[string]string{"rule": "schema_ahead"}, nil), "schema_ahead", ""},
		{"an outage with no SQLSTATE", errs.E(errs.Unavailable, "app.Ready", nil, cause), "not_ready", ""},
		{"an error that is not an errs.Error", cause, "not_ready", ""},
		{"a value that is not a SQLSTATE is never logged", errs.E(errs.Unavailable, "op", map[string]string{"sqlstate": canaryCause}, nil), "not_ready", ""},
	}
	const body = `{"schema":"cohivela.error.v1","error":{"code":"unavailable","message":"not ready","details":{}}}` + "\n"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a, logs, _ := newTestAPI(func(context.Context) error { return tt.err })
			w := do(a.handler(), http.MethodGet, "/readyz", nil, nil)
			if w.Code != 503 || w.Body.String() != body {
				t.Errorf("readyz = %d %q, want 503 %q: the body names nothing", w.Code, w.Body, body)
			}
			if strings.Contains(logs.String(), canaryCause) {
				t.Errorf("log holds text of the error:\n%s", logs)
			}
			lines := logs.lines(t)
			if len(lines) != 1 {
				t.Fatalf("log has %d lines, want the one request line:\n%s", len(lines), logs)
			}
			line := lines[0]
			if line["status"] != float64(503) || line["level"] != "WARN" || line["failure_reason"] != tt.reason {
				t.Errorf("log line = %v, want status 503 at WARN with failure_reason %s", line, tt.reason)
			}
			if got, has := line["sqlstate"]; has != (tt.sqlstate != "") || (has && got != tt.sqlstate) {
				t.Errorf("log line sqlstate = %v (present: %v), want %q", got, has, tt.sqlstate)
			}
		})
	}
}

func TestReadyzThatSucceedsLogsNoSQLState(t *testing.T) {
	t.Parallel()
	a, logs, _ := newTestAPI(func(context.Context) error { return nil })
	if w := do(a.handler(), http.MethodGet, "/readyz", nil, nil); w.Code != 200 {
		t.Fatalf("readyz = %d %s", w.Code, w.Body)
	}
	if line := logs.lines(t)[0]; line["sqlstate"] != nil || line["failure_reason"] != nil {
		t.Errorf("log line = %v, want no sqlstate and no failure_reason", line)
	}
}
