package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/brief"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// The text output of every command escapes the listed control characters of a
// field a principal wrote, so that they cannot rewrite the terminal or reorder
// what a person reads, and --json carries the same text unchanged, as data
// (09 §9.6).

// hostile is text that acts on a terminal or hides or reorders text when printed
// as it is: a CSI and an OSC sequence (ESC), a bell, a carriage return, DEL, four C1
// controls (NEL, CSI, OSC and DCS as single characters), and a right-to-left
// override, an isolate, a zero-width space, a byte order mark, an Arabic letter
// mark and a deprecated format control. A tab stays, as a newline would, and so
// does a zero-width joiner.
const hostile = "x\x1b[2J\x1b]0;owned\a\rspoof\x7f\u0085\u009b\u009d\u0090\u202e\u2066\u200b\ufeff\u061c\u206f\u200d y\tz"

// hostileEscaped is hostile as escape prints it.
const hostileEscaped = "x?[2J?]0;owned??spoof???????????\u200d y\tz"

// field is the hostile text of the field called name; shown is what the text
// output must print for it.
func field(name string) string { return name + " " + hostile }
func shown(name string) string { return name + " " + hostileEscaped }

// hasControl reports whether s holds a character that 09 §9.6 says the text output
// never prints: a control character other than a newline or a tab (C0, DEL or C1),
// or one of the bidirectional and format controls (the joiner and non-joiner and
// the soft hyphen are text). It is written from the design, not from escape.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		switch {
		case unicode.IsControl(r):
			return r != '\n' && r != '\t'
		case r == 0x061c, r == 0x200b, r == 0x200e, r == 0x200f, r == 0xfeff:
			return true
		}
		return r >= 0x202a && r <= 0x202e || r >= 0x2060 && r <= 0x2064 || r >= 0x2066 && r <= 0x206f
	})
}

// leaves returns every string of a decoded JSON value, keys not included.
func leaves(v any, into map[string]bool) map[string]bool {
	switch v := v.(type) {
	case string:
		into[v] = true
	case []any:
		for _, e := range v {
			leaves(e, into)
		}
	case map[string]any:
		for _, e := range v {
			leaves(e, into)
		}
	}
	return into
}

// wantEscapedInTextAndUnchangedInJSON renders doc through cmd.print in both modes
// and asserts, for each name, that the text has the escaped field and no control
// character at all, and that the JSON document still holds the field as it was.
func wantEscapedInTextAndUnchangedInJSON(t *testing.T, what string, doc any, text func(io.Writer), names []string) {
	t.Helper()
	render := func(asJSON bool) string {
		var out bytes.Buffer
		if err := (&cmd{stdout: &out, g: globals{json: asJSON}}).print(doc, text); err != nil {
			t.Fatalf("%s: print: %v", what, err)
		}
		return out.String()
	}
	out := render(false)
	if hasControl(out) {
		t.Errorf("%s: the text output holds a control character: %q", what, out)
	}
	var decoded any
	if err := json.Unmarshal([]byte(render(true)), &decoded); err != nil {
		t.Fatalf("%s: --json output: %v", what, err)
	}
	strs := leaves(decoded, map[string]bool{})
	for _, name := range names {
		if !strings.Contains(out, shown(name)) {
			t.Errorf("%s: the text output lacks the escaped %q: %q", what, name, out)
		}
		if !strs[field(name)] {
			t.Errorf("%s: --json lacks %q as it was written", what, name)
		}
	}
}

func TestEscapeReplacesEveryControlCharacterButNewlineAndTab(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                         "",
		"plain é 日本 😀":             "plain é 日本 😀",
		"a\nb\tc":                  "a\nb\tc",
		"\x1b[31mred\x1b[0m":       "?[31mred?[0m",
		"a\rb":                     "a?b",
		"bell\a":                   "bell?",
		"nul\x00":                  "nul?",
		"del\x7f":                  "del?",
		"\u0080\u0085\u009b\u009f": "????",
		"\u00a0\u00a1":             "\u00a0\u00a1", // the first characters after C1 are text
		hostile:                    hostileEscaped,
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
	// The named string types of the domain are text too.
	if got := escape(decision.OptionKey("key\x1b")); got != "key?" {
		t.Errorf("escape(OptionKey) = %q, want key?", got)
	}
}

// TestEscapeReplacesTheBidirectionalAndFormatControls: the characters that
// reorder or hide text are replaced like the controls, at both ends of each range
// of 09 §9.6, and what lies just outside is text.
func TestEscapeReplacesTheBidirectionalAndFormatControls(t *testing.T) {
	t.Parallel()
	for _, rg := range []struct {
		name     string
		from, to rune
	}{
		{"the Arabic letter mark", 0x061c, 0x061c},
		{"the zero-width space", 0x200b, 0x200b},
		{"the direction marks", 0x200e, 0x200f},
		{"embeddings and overrides", 0x202a, 0x202e},
		{"word joiner and invisible operators", 0x2060, 0x2064},
		{"isolates and the deprecated format controls", 0x2066, 0x206f},
		{"the byte order mark", 0xfeff, 0xfeff},
	} {
		for r := rg.from; r <= rg.to; r++ {
			if got, want := escape("a"+string(r)+"b"), "a?b"; got != want {
				t.Errorf("%s: escape(a%Ub) = %q, want %q", rg.name, r, got, want)
			}
		}
		// The neighbours stay: U+061B and U+061D, U+200A (a space) and U+200D (the
		// joiner), U+2010, U+2029 and U+202F, U+205F and U+2065 (unassigned), U+2070,
		// U+FEFE and U+FF00.
		for _, outside := range []rune{rg.from - 1, rg.to + 1} {
			if got := escape("a" + string(outside) + "b"); got != "a"+string(outside)+"b" {
				t.Errorf("%s: escape(a%Ub) = %q, want it kept", rg.name, outside, got)
			}
		}
	}
	for in, want := range map[string]string{
		"evil\u202Efdp.exe":                                "evil?fdp.exe", // a right-to-left override hides an extension
		"\u2066hidden\u2069 text":                          "?hidden? text",
		"\ufeffstart\u200b\u200e\u200fend":                 "?start???end",
		"a\u2060b\u2064c":                                  "a?b?c",
		"a\u061cb\u206ac\u206fd":                           "a?b?c?d",
		"line one\nline two\u202e\n":                       "line one\nline two?\n", // a newline stays, as designed
		"tab\there":                                        "tab\there",
		"שלום עולם مرحبا":                                  "שלום עולם مرحبا",                                  // right-to-left text itself is text
		"\U0001F468\u200d\U0001F469":                       "\U0001F468\u200d\U0001F469",                       // an emoji sequence keeps its joiner
		"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645": "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", // so does Persian with its non-joiner
		"soft\u00adhyphen":                                 "soft\u00adhyphen",
		"\u200c\u200d":                                     "\u200c\u200d",
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
	if got := escape(decision.OptionKey("key\u202e")); got != "key?" {
		t.Errorf("escape(OptionKey) = %q, want key?", got)
	}
}

func TestDecisionShowEscapesEveryFieldAPrincipalWrote(t *testing.T) {
	t.Parallel()
	by := uuid.MustParse("01890000-0000-7000-8000-00000000000a")
	v := decision.View{
		Record: decision.Record{SubjectKey: field("subject"), LatestRevisionNo: 2},
		Revisions: []decision.RevisionView{
			{
				Revision: decision.Revision{
					RevisionNo: 1, Title: field("first title"), ProposedVia: decision.ProposedViaAgent,
					Chosen:       decision.Option{Key: decision.OptionKey(field("first chosen key")), Summary: field("first chosen summary"), Rationale: field("first rationale")},
					Alternatives: []decision.Alternative{{Key: decision.OptionKey(field("alternative key")), Summary: field("alternative summary"), RejectionReason: field("alternative reason")}},
				},
				Status:   decision.StatusRejected,
				Decision: &decision.HumanDecision{RevisionNo: 1, Outcome: decision.OutcomeReject, Reason: field("reject reason"), DecidedBy: by, DecidedAt: time.Unix(0, 0).UTC()},
			},
			{
				Revision: decision.Revision{
					RevisionNo: 2, Title: field("second title"), ProposedVia: decision.ProposedViaAgent, Reconsiders: true, WhatChanged: field("what changed"),
					Chosen: decision.Option{Key: decision.OptionKey(field("second chosen key")), Summary: field("second chosen summary")},
				},
				Status: decision.StatusProposed,
				Reproposal: &decision.ReproposalMatch{OptionKey: decision.OptionKey(field("reproposed key")), Acknowledged: true,
					MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision},
			},
		},
	}
	names := []string{"subject", "first title", "first chosen key", "first chosen summary", "alternative key", "alternative summary", "alternative reason",
		"reject reason", "second title", "what changed", "second chosen key", "second chosen summary", "reproposed key"}
	wantEscapedInTextAndUnchangedInJSON(t, "decision show", wire.NewDecision(v), func(w io.Writer) { showText(w, v, 0) }, names)
	// One revision of it is the same.
	one, err := wire.OnlyRevision("cli.decision", wire.NewDecision(v), 1)
	if err != nil {
		t.Fatal(err)
	}
	wantEscapedInTextAndUnchangedInJSON(t, "decision show --revision 1", one, func(w io.Writer) { showText(w, v, 1) },
		[]string{"subject", "first title", "first chosen key", "first chosen summary", "alternative key", "alternative summary", "alternative reason", "reject reason"})
}

func TestBriefEscapesEveryFieldAPrincipalWrote(t *testing.T) {
	t.Parallel()
	agent := brief.Written{By: uuid.MustParse("01890000-0000-7000-8000-00000000000a"), Kind: tenancy.KindAgent, ProposedVia: decision.ProposedViaAgent}
	earlier := brief.Rejection{OptionKey: decision.OptionKey(field("rejected key")), Summary: field("rejected summary"), SummaryBy: agent,
		Reason: field("rejected reason"), ReasonBy: agent, RevisionNo: 1, Source: decision.MatchedSourceRejectedRevision}
	b := brief.Brief{
		Schema: brief.Schema, GeneratedAt: time.Unix(0, 0).UTC(),
		Task: brief.TaskSummary{ID: uuid.MustParse("01890000-0000-7000-8000-00000000000b"), Title: field("task title"), Objective: field("task objective"), CreatedBy: agent},
		Subjects: []brief.SubjectSection{{
			SubjectKey: field("subject"), LatestRevision: 2,
			Accepted: &brief.AcceptedView{RevisionNo: 1, Proposal: agent,
				Chosen: decision.Option{Key: decision.OptionKey(field("accepted key")), Summary: field("accepted summary"), Rationale: field("accepted rationale")}},
			RejectedOptions: []brief.RejectedOption{{Rejection: earlier}},
			Pending: &brief.PendingView{RevisionNo: 2, Proposal: agent,
				Chosen:           decision.Option{Key: decision.OptionKey(field("pending key")), Summary: field("pending summary")},
				Reproposal:       &decision.ReproposalMatch{OptionKey: decision.OptionKey(field("reproposed key")), MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision},
				EarlierRejection: &earlier},
		}},
		Omissions: []brief.Omission{{SubjectKey: field("omitted subject"), Reason: brief.OmissionNoDecisionRecord}},
	}
	names := []string{"task title", "task objective", "subject", "accepted key", "accepted summary", "accepted rationale", "rejected key", "rejected summary",
		"rejected reason", "pending key", "pending summary", "reproposed key", "omitted subject"}
	wantEscapedInTextAndUnchangedInJSON(t, "brief", wire.NewBrief(b), func(w io.Writer) { briefText(w, b) }, names)
}

func TestTaskTextEscapesTheTitle(t *testing.T) {
	t.Parallel()
	tk := task.Task{ID: uuid.MustParse("01890000-0000-7000-8000-00000000000c"), Title: field("task title"), Kind: task.KindEngineering, State: task.StateBacklog, Revision: 1}
	var text, jsonOut bytes.Buffer
	if err := printTask(&cmd{stdout: &text}, tk, ""); err != nil {
		t.Fatal(err)
	}
	if err := printTask(&cmd{stdout: &jsonOut, g: globals{json: true}}, tk, ""); err != nil {
		t.Fatal(err)
	}
	if hasControl(text.String()) || !strings.Contains(text.String(), "title: "+shown("task title")) {
		t.Errorf("text = %q, want the title escaped", text.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &doc); err != nil || doc["title"] != field("task title") {
		t.Errorf("--json = %q (%v), want the title as it was written", jsonOut.String(), err)
	}
}

// TestIntegrationEveryCommandEscapesWhatAPrincipalWrote runs the commands that
// print text a principal wrote, in both modes, against real PostgreSQL: the
// output of each, not only the printing function, escapes it, and --json does not.
func TestIntegrationEveryCommandEscapesWhatAPrincipalWrote(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ctx := postgrestest.Context(t)
	ws, human := env.Workspace(t)
	agent := env.Principal(t, human, tenancy.KindAgent)
	handleOf := func(a tenancy.Actor) string {
		t.Helper()
		p, err := env.Tenancy.Self(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return p.Handle
	}
	humanHandle, agentHandle := handleOf(human), handleOf(agent)
	cfg := config.Config{DatabaseURL: postgrestest.URL(t)}

	// run executes one command as who, and returns its stdout.
	run := func(who string, asJSON bool, args ...string) string {
		t.Helper()
		all := append([]string{"--workspace", ws.Slug, "--as", who}, args...)
		if asJSON {
			all = append(all, "--json")
		}
		var stdout, stderr bytes.Buffer
		if code := Run(ctx, cfg, all, &stdout, &stderr); code != ExitOK {
			t.Fatalf("cohivela %s: exit %d, stderr %q", args[0], code, stderr.String())
		}
		return stdout.String()
	}
	// both runs a command that reads (or an idempotent one) in the two modes.
	check := func(what, who string, args []string, names ...string) {
		t.Helper()
		text, js := run(who, false, args...), run(who, true, args...)
		if hasControl(text) {
			t.Errorf("%s: the text output holds a control character: %q", what, text)
		}
		var decoded any
		if err := json.Unmarshal([]byte(js), &decoded); err != nil {
			t.Fatalf("%s: --json output: %v", what, err)
		}
		strs := leaves(decoded, map[string]bool{})
		for _, name := range names {
			if !strings.Contains(text, shown(name)) {
				t.Errorf("%s: the text output lacks the escaped %q: %q", what, name, text)
			}
			if !strs[field(name)] {
				t.Errorf("%s: --json lacks %q as it was written", what, name)
			}
		}
	}

	// A task, whose title and objective are principal text.
	create := []string{"task", "create", "--title", field("task title"), "--objective", field("task objective"), "--owner", humanHandle}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(run(agentHandle, true, create...)), &made); err != nil || made.ID == "" {
		t.Fatalf("task create --json: %v", err)
	}
	if text := run(agentHandle, false, create...); hasControl(text) || !strings.Contains(text, "title: "+shown("task title")) {
		t.Errorf("task create: text = %q, want the title escaped", text)
	}
	check("task show", agentHandle, []string{"task", "show", made.ID}, "task title")

	// A decision proposed by the agent, then accepted with a reason by the person.
	const subject = "cache/engine"
	propose := []string{"decision", "propose", subject, "--title", field("title"), "--context", field("context"),
		"--choose", "redis:" + field("chosen summary"), "--rationale", field("rationale"), "--alt", "memcached:" + field("alternative summary") + ":" + field("alternative reason"),
		"--expected-latest-revision", "0", "--owner", humanHandle}
	var proposed struct {
		RevisionNo  int    `json:"revision_no"`
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal([]byte(run(agentHandle, true, propose...)), &proposed); err != nil || proposed.ContentHash == "" {
		t.Fatalf("decision propose --json: %v", err)
	}
	accept := []string{"decision", "accept", subject, "--revision", "1", "--hash", proposed.ContentHash, "--reason", field("accept reason")}
	run(humanHandle, true, accept...)
	check("decision show", agentHandle, []string{"decision", "show", subject},
		"title", "chosen summary", "alternative summary", "alternative reason", "accept reason")

	// The brief of a task that depends on it.
	run(agentHandle, true, "task", "subject", "add", made.ID, subject)
	check("brief", agentHandle, []string{"brief", made.ID},
		"task title", "task objective", "chosen summary", "rationale", "alternative summary", "alternative reason")

	// A dependency version, whose label is principal text.
	record := []string{"dependency", "record", "contract:x", "--label", field("version label"), "--hash", strings.Repeat("ab", 32)}
	if text := run(humanHandle, false, record...); hasControl(text) || !strings.Contains(text, "("+shown("version label")+") recorded") {
		t.Errorf("dependency record: text = %q, want the label escaped", text)
	}
	var version struct {
		Label string `json:"label"`
	}
	js := run(humanHandle, true, "dependency", "record", "contract:x", "--label", field("version label"), "--hash", strings.Repeat("cd", 32))
	if err := json.Unmarshal([]byte(js), &version); err != nil || version.Label != field("version label") {
		t.Errorf("dependency record --json = %q (%v), want the label as it was written", js, err)
	}
}
