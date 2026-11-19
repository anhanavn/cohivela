package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// The route that tests mount through handlerFor to exercise authed's step-up
// check. It exists in no production table.
const (
	stepUpProbeSegment = "test-step-up"
	stepUpProbePattern = "POST /v1/workspaces/{ws}/" + stepUpProbeSegment
)

func TestTheProductionRouteTableHasNoStepUpRouteYet(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestAPI(nil)
	table := a.routeTable()
	if len(table) == 0 {
		t.Fatal("the production route table is empty")
	}
	// This holds until the first step-up operation is routed; that change replaces
	// this check with the rows of 03 §3.7.
	for _, rt := range table {
		if rt.need != noStepUp {
			t.Errorf("route %q needs step-up; no product route does yet", rt.pattern)
		}
		if strings.Contains(rt.pattern, stepUpProbeSegment) {
			t.Errorf("route %q is the test-only step-up route, which no production table has", rt.pattern)
		}
		if rt.handler == nil {
			t.Errorf("route %q has no handler", rt.pattern)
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
