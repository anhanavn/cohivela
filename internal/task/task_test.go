package task

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// expectedEdges is written out by hand from architecture/03-domain-model.md §3.5,
// independently of the production table, so a mistake in either shows up here.
// Each entry is "from>to" mapped to {humanOnly, reasonRequired}.
var expectedEdges = map[string][2]bool{
	"backlog>ready":         {false, false},
	"ready>in_progress":     {false, false},
	"in_progress>in_review": {false, false},
	"in_review>in_progress": {false, true},
	"in_review>done":        {true, false},
	"backlog>blocked":       {false, true},
	"ready>blocked":         {false, true},
	"in_progress>blocked":   {false, true},
	"in_review>blocked":     {false, true},
	"blocked>ready":         {false, false},
	"blocked>in_progress":   {false, false},
	"backlog>cancelled":     {true, true},
	"ready>cancelled":       {true, true},
	"in_progress>cancelled": {true, true},
	"in_review>cancelled":   {true, true},
	"blocked>cancelled":     {true, true},
	"done>ready":            {true, true},
	"cancelled>ready":       {true, true},
}

var allStates = []State{"backlog", "ready", "in_progress", "in_review", "blocked", "done", "cancelled"}
var allKinds = []tenancy.Kind{"human", "agent", "service"}

// TestCheckTransitionFullProduct checks every from × to × actor kind × reason
// combination, including from = to, against expectedEdges (TEST-UNIT-02).
func TestCheckTransitionFullProduct(t *testing.T) {
	t.Parallel()
	for _, from := range allStates {
		for _, to := range allStates {
			for _, kind := range allKinds {
				for _, reason := range []string{"", "callers time out under load"} {
					edge, exists := expectedEdges[string(from)+">"+string(to)]
					var want errs.Kind
					switch {
					case !exists:
						want = errs.Invalid
					case edge[1] && reason == "":
						want = errs.Invalid
					case edge[0] && kind != tenancy.KindHuman:
						want = errs.Forbidden
					}
					err := CheckTransition(from, to, kind, reason)
					if got := errs.KindOf(err); got != want {
						t.Errorf("CheckTransition(%s, %s, %s, reason=%q) kind = %q, want %q", from, to, kind, reason, got, want)
					}
				}
			}
		}
	}
}

func TestCheckTransitionRejectsBadInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		from   State
		to     State
		kind   tenancy.Kind
		reason string
		want   errs.Kind
	}{
		{name: "unknown from state is invalid", from: "archived", to: StateReady, kind: tenancy.KindHuman, want: errs.Invalid},
		{name: "unknown to state is invalid", from: StateBacklog, to: "Ready", kind: tenancy.KindHuman, want: errs.Invalid},
		{name: "unknown actor kind is invalid", from: StateBacklog, to: StateReady, kind: "robot", want: errs.Invalid},
		{name: "whitespace-only reason counts as missing", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: " \n\t", want: errs.Invalid},
		{name: "reason at the byte limit passes", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: strings.Repeat("a", MaxReasonBytes)},
		{name: "reason one byte over the limit is invalid", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: strings.Repeat("a", MaxReasonBytes+1), want: errs.Invalid},
		{name: "multi-byte reason over the byte limit is invalid", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: strings.Repeat("é", MaxReasonBytes/2) + "a", want: errs.Invalid},
		{name: "invalid UTF-8 reason is invalid", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: "bad \xff byte", want: errs.Invalid},
		{name: "NUL in reason is invalid", from: StateReady, to: StateBlocked, kind: tenancy.KindAgent, reason: "a\x00b", want: errs.Invalid},
		{name: "optional reason is accepted and validated", from: StateBacklog, to: StateReady, kind: tenancy.KindAgent, reason: "a\x00b", want: errs.Invalid},
		{name: "missing reason is reported before authority", from: StateInProgress, to: StateCancelled, kind: tenancy.KindAgent, want: errs.Invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := errs.KindOf(CheckTransition(tt.from, tt.to, tt.kind, tt.reason)); got != tt.want {
				t.Errorf("kind = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCheckTransitionNeverEchoesInput puts a canary in every caller-supplied
// argument and checks that no error message repeats it (GO-ERR-06).
func TestCheckTransitionNeverEchoesInput(t *testing.T) {
	t.Parallel()
	const canary = "canary-input-9c41"
	tests := []struct {
		name   string
		from   State
		to     State
		kind   tenancy.Kind
		reason string
	}{
		{name: "canary as from state", from: canary, to: StateReady, kind: tenancy.KindHuman},
		{name: "canary as to state", from: StateBacklog, to: canary, kind: tenancy.KindHuman},
		{name: "canary as actor kind", from: StateBacklog, to: StateReady, kind: canary},
		{name: "canary as reason on an illegal edge", from: StateDone, to: StateBlocked, kind: tenancy.KindHuman, reason: canary},
		{name: "canary as reason with a forbidden move", from: StateInReview, to: StateDone, kind: tenancy.KindAgent, reason: canary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := CheckTransition(tt.from, tt.to, tt.kind, tt.reason)
			if err == nil {
				t.Fatal("CheckTransition() = nil, want an error")
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q repeats caller input; details must name the field and rule instead", err.Error())
			}
		})
	}
}

func TestCheckTransitionNamesFieldAndRule(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		err    error
		detail map[string]string
	}{
		{name: "missing reason names the reason field", err: CheckTransition(StateReady, StateBlocked, tenancy.KindAgent, ""), detail: map[string]string{"field": "reason", "rule": "required"}},
		{name: "unknown target names the to field", err: CheckTransition(StateReady, "nope", tenancy.KindAgent, ""), detail: map[string]string{"field": "to", "rule": "unknown_state"}},
		{name: "illegal edge names both states", err: CheckTransition(StateDone, StateBlocked, tenancy.KindHuman, "x"), detail: map[string]string{"from": "done", "to": "blocked", "rule": "no_such_transition"}},
		{name: "forbidden move names the rule", err: CheckTransition(StateInReview, StateDone, tenancy.KindAgent, ""), detail: map[string]string{"from": "in_review", "to": "done", "actor_kind": "agent", "rule": "human_only"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var e *errs.Error
			if !errors.As(tt.err, &e) {
				t.Fatalf("error %v is not an *errs.Error", tt.err)
			}
			for k, want := range tt.detail {
				if got := e.Detail[k]; got != want {
					t.Errorf("Detail[%q] = %q, want %q", k, got, want)
				}
			}
			if len(e.Detail) != len(tt.detail) {
				t.Errorf("Detail = %v, want exactly %v", e.Detail, tt.detail)
			}
		})
	}
}

func TestAllowedTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		from State
		kind tenancy.Kind
		want []State
	}{
		{name: "agent in review can only send back or block", from: StateInReview, kind: tenancy.KindAgent, want: []State{StateInProgress, StateBlocked}},
		{name: "human in review can also finish or cancel", from: StateInReview, kind: tenancy.KindHuman, want: []State{StateInProgress, StateBlocked, StateDone, StateCancelled}},
		{name: "agent cannot reopen done work", from: StateDone, kind: tenancy.KindAgent, want: nil},
		{name: "human can reopen done work", from: StateDone, kind: tenancy.KindHuman, want: []State{StateReady}},
		{name: "service is treated like an agent for human-only moves", from: StateBlocked, kind: tenancy.KindService, want: []State{StateReady, StateInProgress}},
		{name: "unknown state has no targets", from: "archived", kind: tenancy.KindHuman, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := AllowedTargets(tt.from, tt.kind); !slices.Equal(got, tt.want) {
				t.Errorf("AllowedTargets(%s, %s) = %v, want %v", tt.from, tt.kind, got, tt.want)
			}
		})
	}
}

func TestCheckExpectedRevision(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		current, expected int64
		want              errs.Kind
	}{
		{name: "matching revision passes", current: 3, expected: 3},
		{name: "stale revision is a conflict", current: 4, expected: 3, want: errs.RevisionConflict},
		{name: "future revision is a conflict", current: 3, expected: 9, want: errs.RevisionConflict},
		{name: "zero expected revision is invalid", current: 1, expected: 0, want: errs.Invalid},
		{name: "negative expected revision is invalid", current: 1, expected: -1, want: errs.Invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := errs.KindOf(CheckExpectedRevision(tt.current, tt.expected)); got != tt.want {
				t.Errorf("kind = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRevisionConflictReportsCurrentRevision(t *testing.T) {
	t.Parallel()
	var e *errs.Error
	if !errors.As(CheckExpectedRevision(4, 3), &e) {
		t.Fatal("CheckExpectedRevision(4, 3) is not an *errs.Error")
	}
	if got := e.Detail["current_revision"]; got != "4" {
		t.Errorf("Detail[current_revision] = %q, want %q: the caller needs it to re-read", got, "4")
	}
}

func TestStateAndKindValidity(t *testing.T) {
	t.Parallel()
	for _, s := range allStates {
		if !s.Valid() {
			t.Errorf("State(%q).Valid() = false, want true", s)
		}
	}
	for _, k := range []Kind{"engineering", "research", "operations", "other"} {
		if !k.Valid() {
			t.Errorf("Kind(%q).Valid() = false, want true", k)
		}
	}
	if State("Done").Valid() || Kind("bug").Valid() || tenancy.Kind("admin").Valid() {
		t.Errorf("an undefined state or kind reported Valid() = true")
	}
}

// TestReasonEncodingIsCheckedBeforeLength pins the rule order every text field
// shares (platform/text): a reason both too long and badly encoded reports the
// encoding rule.
func TestReasonEncodingIsCheckedBeforeLength(t *testing.T) {
	t.Parallel()
	err := CheckTransition(StateReady, StateBlocked, tenancy.KindHuman, strings.Repeat("a", MaxReasonBytes)+"\x00")
	if errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), "rule=utf8_without_nul") {
		t.Errorf("error = %v, want invalid with rule=utf8_without_nul", err)
	}
}
