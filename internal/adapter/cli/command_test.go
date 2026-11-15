package cli

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestSplitGlobalsTakesGlobalFlagsAnywhere(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Workspace: "env-ws", Actor: "env-actor"}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"defaults from the environment", []string{"principal", "list"}, "env-ws env-actor  false [principal list]"},
		{"before the command", []string{"--workspace", "w", "--as=a", "principal", "list"}, "w a  false [principal list]"},
		{"after the command, with = and a key", []string{"task", "show", "x", "--json", "--idempotency-key=k", "--as", "b"}, "env-ws b k true [task show x]"},
		{"other flags pass through", []string{"decision", "show", "s", "--revision", "2"}, "env-ws env-actor  false [decision show s --revision 2]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g, rest, err := splitGlobals(tt.args, cfg)
			if got := fmt.Sprint(g.workspace, " ", g.actor, " ", g.key, " ", g.json, " ", rest); err != nil || got != tt.want {
				t.Errorf("splitGlobals = %q (%v), want %q", got, err, tt.want)
			}
		})
	}
	for _, bad := range [][]string{{"--as"}, {"--json=1", "x"}} {
		if _, _, err := splitGlobals(bad, cfg); !errors.Is(err, errUsage) {
			t.Errorf("splitGlobals(%v) = %v, want a usage error", bad, err)
		}
	}
}

func TestFlagsAcceptPositionalsAndFlagsInAnyOrder(t *testing.T) {
	t.Parallel()
	f := newFlags("decision propose")
	title := f.String("title", "", "")
	var alts multi
	f.Var(&alts, "alt", "")
	pos, err := f.parse([]string{"--alt", "a:A:x", "storage:s", "--title", "T", "--alt", "b:B:y"}, 1)
	if err != nil || fmt.Sprint(pos) != "[storage:s]" || *title != "T" || fmt.Sprint(alts) != "[a:A:x b:B:y]" {
		t.Errorf("parse = (%v, %v), title %q, alts %v", pos, err, *title, alts)
	}
	if _, err := newFlags("task show").parse([]string{"a", "b"}, 1); !errors.Is(err, errUsage) {
		t.Errorf("two positionals for one: %v, want a usage error", err)
	}
	if _, err := newFlags("task show").parse([]string{"--nope", "a"}, 1); !errors.Is(err, errUsage) {
		t.Errorf("unknown flag: %v, want a usage error", err)
	}
	if err := required("x", map[string]string{"b": "", "a": ""}); err == nil || !strings.Contains(err.Error(), "--a") {
		t.Errorf("required = %v, want the first missing flag in name order", err)
	}
}

func TestParseCompoundFlagValues(t *testing.T) {
	t.Parallel()
	if a, err := parseAlternative("v1-sync:Synchronous:callers time out: under load"); err != nil || a.Key != "v1-sync" || a.Summary != "Synchronous" ||
		a.RejectionReason != "callers time out: under load" {
		t.Errorf("parseAlternative = (%+v, %v), want the reason to keep its colon", a, err)
	}
	if o, err := parseOption("redis:Use Redis: fast"); err != nil || o.Key != "redis" || o.Summary != "Use Redis: fast" {
		t.Errorf("parseOption = (%+v, %v)", o, err)
	}
	if r, err := parseReference("Bench=https://e.com/?a=b"); err != nil || r.Label != "Bench" || r.URL != "https://e.com/?a=b" {
		t.Errorf("parseReference = (%+v, %v)", r, err)
	}
	for name, err := range map[string]error{
		"alt without a reason": func() error { _, err := parseAlternative("a:b"); return err }(),
		"option without a key": func() error { _, err := parseOption("nokey"); return err }(),
		"short hash":           func() error { _, err := parseHash("op", "hash", "abcd"); return err }(),
		"non-numeric revision": func() error { _, err := parseInt("op", "revision", "two"); return err }(),
	} {
		if errs.KindOf(err) != errs.Invalid {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	if h, err := parseHash("op", "hash", strings.Repeat("AB", 32)); err != nil || h[0] != 0xab {
		t.Errorf("parseHash upper case = (%x, %v)", h, err)
	}
}

func TestGeneratedKeyIsReportedOnStderrInBothModes(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	text := &cmd{stderr: &stderr}
	if k := text.key(); k == "" || stderr.String() != "idempotency key: "+k+"\n" || text.key() != k {
		t.Errorf("text key = %q, stderr %q, want it reported once and reused", k, stderr.String())
	}
	stderr.Reset()
	js := &cmd{stderr: &stderr, g: globals{json: true}}
	if k := js.key(); k == "" || stderr.String() != "idempotency key: "+k+"\n" {
		t.Errorf("json key = %q, stderr %q, want it on stderr too, so a failed call can be retried", k, stderr.String())
	}
	stderr.Reset()
	given := &cmd{stderr: &stderr, g: globals{key: "mine"}}
	if k := given.key(); k != "mine" || stderr.Len() != 0 {
		t.Errorf("given key = %q, stderr %q", k, stderr.String())
	}
}

func TestParseLifetimeBoundsDays(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{"1d": 24 * time.Hour, "365d": 365 * 24 * time.Hour, "720h": 720 * time.Hour} {
		if got, err := parseLifetime(in); err != nil || got != want {
			t.Errorf("parseLifetime(%q) = (%v, %v), want %v", in, got, err, want)
		}
	}
	for in, rule := range map[string]string{"366d": "rule=max_365_days", "9223372036854775807d": "rule=max_365_days", "0d": "rule=days_or_duration",
		"-1d": "rule=days_or_duration", "soon": "rule=days_or_duration"} {
		if _, err := parseLifetime(in); errs.KindOf(err) != errs.Invalid || !strings.Contains(err.Error(), rule) {
			t.Errorf("parseLifetime(%q) = %v, want invalid %s", in, err, rule)
		}
	}
}
