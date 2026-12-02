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

// The text output of every command escapes the characters of a field that act on
// a terminal, hide or reorder text, and shows a newline and a tab in a field as
// visible symbols; --json carries the same text unchanged, as data (09 §9.6, Text
// output). The expectations below are written from the design, not from the code.

// hostile is text that acts on a terminal or hides or reorders text when printed
// as it is: a CSI and an OSC sequence (ESC), a bell, a carriage return, DEL, four C1
// controls (NEL, CSI, OSC and DCS as single characters), and a right-to-left
// override, an isolate, a zero-width space, a byte order mark, an Arabic letter
// mark and a deprecated format control. A tab is in it, and a zero-width joiner,
// which is text.
const hostile = "x\x1b[2J\x1b]0;owned\a\rspoof\x7f\u0085\u009b\u009d\u0090\u202E\u2066\u200b\ufeff\u061C\u206f\u200d y\tz"

// hostileShown is hostile as a short field prints it: the tab is ␉.
const hostileShown = "x?[2J?]0;owned??spoof???????????\u200d y␉z"

// forgedLabel is what a text writes at its end to look like the system's label of
// its author.
const forgedLabel = "[by human 00000000-0000-0000-0000-000000000000]"

// field is the text of the field called name as a principal writes it: hostile
// characters on its first line, then a line that starts with a tab, then a line that
// looks like a line of the output and ends with a forged label.
func field(name string) string {
	return name + " " + hostile + "\n\tsecond\nforged line " + forgedLabel
}

// shown is the first line of field(name) as it is printed.
func shown(name string) string { return name + " " + hostileShown }

// wantShort is field(name) as a short field prints it: on one line.
func wantShort(name string) string {
	return shown(name) + "␤␉second␤forged line " + forgedLabel
}

// wantLong is field(name) as a long field prints it: the lines of a block.
func wantLong(name string) []string {
	return []string{"| " + shown(name), "| ␉second", "| forged line " + forgedLabel}
}

// hasControl reports whether s holds a character that 09 §9.6 says the text output
// never prints: a control character other than a newline or a tab (C0, DEL or C1),
// one of the format controls that reorder or hide text, a line or paragraph
// separator, a tag character or a variation selector other than the emoji ones. The
// joiner and non-joiner and the soft hyphen are text. It is written from the design,
// not from escape.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		switch {
		case unicode.IsControl(r):
			return r != '\n' && r != '\t'
		case r == 0x061c, r == 0x200b, r == 0x200e, r == 0x200f, r == 0x2028, r == 0x2029, r == 0xfeff,
			r >= 0x180b && r <= 0x180f, r >= 0xfe00 && r <= 0xfe0d, r >= 0xe0000 && r <= 0xe0fff:
			return true
		}
		return r >= 0x202a && r <= 0x202e || r >= 0x2060 && r <= 0x2064 || r >= 0x2066 && r <= 0x206f
	})
}

// checkLayout asserts what 09 §9.6 says of every output, whatever the text: no
// line starts with text a principal wrote unless it is behind the gutter of a long
// field, a gutter line stands only under the label of a long field or under another
// gutter line, and nothing the system writes follows a principal's text on a line
// (the text of every test ends with forgedLabel, so a line that holds it ends with
// it).
func checkLayout(t *testing.T, what, out string) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for i, l := range lines {
		trimmed := strings.TrimLeft(l, " ")
		indent := len(l) - len(trimmed)
		if strings.HasPrefix(trimmed, "| ") {
			prev := ""
			if i > 0 {
				prev = lines[i-1]
			}
			prevTrimmed := strings.TrimLeft(prev, " ")
			prevIndent := len(prev) - len(prevTrimmed)
			label := strings.HasSuffix(prev, ":") && prevIndent == indent-2
			gutter := strings.HasPrefix(prevTrimmed, "| ") && prevIndent == indent
			if !label && !gutter {
				t.Errorf("%s: line %d, %q, is behind a gutter that is not under the label of a long field", what, i+1, l)
			}
		} else {
			for _, forged := range []string{"forged line", "second", "word", "␉", "[by human 0000"} {
				if strings.HasPrefix(trimmed, forged) {
					t.Errorf("%s: line %d, %q, starts with text a principal wrote and no gutter", what, i+1, l)
				}
			}
		}
		if strings.Contains(l, forgedLabel) && !strings.HasSuffix(l, forgedLabel) {
			t.Errorf("%s: line %d, %q, has something after a principal's text", what, i+1, l)
		}
	}
}

// hasBlock reports whether out holds the lines of block one under the other, at the
// same indentation, after a line that ends with ":" and is two spaces to the left.
func hasBlock(out string, block []string) bool {
	lines := strings.Split(out, "\n")
	for i := 1; i+len(block) <= len(lines); i++ {
		first := strings.TrimLeft(lines[i], " ")
		if first != block[0] {
			continue
		}
		indent := len(lines[i]) - len(first)
		match := strings.HasSuffix(lines[i-1], ":") && len(lines[i-1])-len(strings.TrimLeft(lines[i-1], " ")) == indent-2
		for j, want := range block {
			match = match && lines[i+j] == strings.Repeat(" ", indent)+want
		}
		if match {
			return true
		}
	}
	return false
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

// checkText renders doc through emit in both modes. In text, each of the short
// fields is on one line with its newlines and tabs visible, each of the long ones is
// a block, no control character is printed and the layout rules hold; with --json,
// every field is in the document as it was written. The names are those of field.
func checkText[T any](t *testing.T, what string, doc T, text func(io.Writer, T), shortNames, longNames []string) {
	t.Helper()
	render := func(asJSON bool) string {
		var out bytes.Buffer
		if err := emit(&cmd{stdout: &out, g: globals{json: asJSON}}, document[T]{Doc: doc}, text); err != nil {
			t.Fatalf("%s: print: %v", what, err)
		}
		return out.String()
	}
	out := render(false)
	if hasControl(out) {
		t.Errorf("%s: the text output holds a control character: %q", what, out)
	}
	checkLayout(t, what, out)
	for _, name := range shortNames {
		if !strings.Contains(out, wantShort(name)+"\n") {
			t.Errorf("%s: the text output lacks %q as a short field: %q", what, name, out)
		}
	}
	for _, name := range longNames {
		if !hasBlock(out, wantLong(name)) {
			t.Errorf("%s: the text output lacks %q as a long field: %q", what, name, out)
		}
	}
	var decoded any
	if err := json.Unmarshal([]byte(render(true)), &decoded); err != nil {
		t.Fatalf("%s: --json output: %v", what, err)
	}
	strs := leaves(decoded, map[string]bool{})
	for _, name := range append(append([]string{}, shortNames...), longNames...) {
		if !strs[field(name)] {
			t.Errorf("%s: --json lacks %q as it was written", what, name)
		}
	}
}

// TestEscapeFollowsTheUnicodePropertyRule: what 09 §9.6 says is replaced by "?" is,
// and what it says stays, stays. Each row is a class of the design, with the
// characters of its ends, and some that are inside.
func TestEscapeFollowsTheUnicodePropertyRule(t *testing.T) {
	t.Parallel()
	type span struct{ from, to rune }
	one := func(r rune) span { return span{r, r} }
	replacedClasses := []struct {
		name  string
		spans []span
	}{
		{"C0 controls but newline and tab", []span{{0x00, 0x08}, {0x0b, 0x1f}}},
		{"DEL", []span{one(0x7f)}},
		{"C1 controls", []span{{0x80, 0x9f}}},
		{"Arabic letter mark", []span{one(0x061c)}},
		{"zero-width space", []span{one(0x200b)}},
		{"direction marks", []span{{0x200e, 0x200f}}},
		{"line and paragraph separators", []span{{0x2028, 0x2029}}},
		{"embeddings and overrides", []span{{0x202a, 0x202e}}},
		{"word joiner and invisible operators", []span{{0x2060, 0x2064}}},
		{"isolates and deprecated format controls, with the unassigned U+2065 between", []span{{0x2065, 0x206f}}},
		{"byte order mark", []span{one(0xfeff)}},
		{"Mongolian vowel separator", []span{one(0x180e)}},
		{"Mongolian free variation selectors", []span{{0x180b, 0x180d}, one(0x180f)}},
		{"variation selectors but the two of emoji", []span{{0xfe00, 0xfe0d}}},
		{"supplementary variation selectors", []span{{0xe0100, 0xe01ef}}},
		{"tag characters", []span{one(0xe0001), {0xe0020, 0xe007f}}},
		{"the rest of the default ignorable code points of the tag block", []span{one(0xe0000), {0xe0002, 0xe001f}, {0xe0080, 0xe00ff}, {0xe01f0, 0xe0fff}}},
		{"combining grapheme joiner", []span{one(0x034f)}},
		{"Hangul fillers", []span{{0x115f, 0x1160}, one(0x3164), one(0xffa0)}},
		{"Khmer inherent vowels", []span{{0x17b4, 0x17b5}}},
		{"unassigned default ignorable code points of the specials block", []span{{0xfff0, 0xfff8}}},
		{"interlinear annotation characters", []span{{0xfff9, 0xfffb}}},
		{"musical symbol format controls", []span{{0x1d173, 0x1d17a}}},
		{"shorthand format controls", []span{{0x1bca0, 0x1bca3}}},
	}
	for _, c := range replacedClasses {
		for _, s := range c.spans {
			for r := s.from; r <= s.to; r++ {
				if got, want := escape("a"+string(r)+"b"), "a?b"; got != want {
					t.Errorf("%s: escape(a%Ub) = %q, want %q", c.name, r, got, want)
				}
			}
		}
	}

	keptClasses := []struct {
		name  string
		spans []span
	}{
		{"printable ASCII", []span{{0x20, 0x7e}}},
		{"newline and tab, which the layout shows", []span{one('\n'), one('\t')}},
		{"soft hyphen", []span{one(0x00ad)}},
		{"zero-width non-joiner and joiner", []span{{0x200c, 0x200d}}},
		{"variation selectors of emoji", []span{{0xfe0e, 0xfe0f}}},
		{"characters with Prepended_Concatenation_Mark", []span{{0x0600, 0x0605}, one(0x06dd), one(0x070f), {0x0890, 0x0891}, one(0x08e2), one(0x110bd), one(0x110cd)}},
		{"Egyptian hieroglyph format controls", []span{{0x13430, 0x1343f}}},
		{"blank-looking characters", []span{one(0x00a0), {0x2000, 0x200a}, one(0x202f), one(0x205f), one(0x2800), one(0x3000)}},
		{"letters of written languages", []span{one('é'), one('ß'), one('Я'), one('ש'), one('م'), one('日'), one('本'), one(0x0e01), one(0x0915)}},
		{"emoji", []span{one(0x1f600), one(0x1f468), one(0x1f3f3)}},
		{"combining marks", []span{one(0x0301), one(0x20d0), one(0x0e31)}},
		{"neighbours of the replaced ranges", []span{one(0x061b), one(0x061d), one(0x2027), one(0x2070), one(0x180a), one(0x1810), one(0xfdff), one(0xfefe), one(0xff00), one(0xffa1), one(0x3163)}},
	}
	for _, c := range keptClasses {
		for _, s := range c.spans {
			for r := s.from; r <= s.to; r++ {
				if in := "a" + string(r) + "b"; escape(in) != in {
					t.Errorf("%s: escape(a%Ub) = %q, want it kept", c.name, r, escape(in))
				}
			}
		}
	}
}

// TestEscapeReplacesNothingElse: every letter, mark, number, punctuation, symbol and
// space character stays, but those the design lists, in the whole of Unicode.
func TestEscapeReplacesNothingElse(t *testing.T) {
	t.Parallel()
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue // surrogates are not characters of a Go string
		}
		ordinary := unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs, unicode.Co) &&
			!unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
		if in := string(r); ordinary && escape(in) != in {
			t.Fatalf("escape(%U) = %q, want it kept: it is not in a class of 09 §9.6", r, escape(in))
		}
		// Whatever the category, a character is replaced or kept, never dropped or changed.
		if got := escape(string(r)); got != string(r) && got != "?" {
			t.Fatalf("escape(%U) = %q, want the character or ?", r, got)
		}
	}
}

func TestEscapeKeepsNewlineAndTabAndTheTextAround(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                                   "",
		"plain é 日本 😀":                       "plain é 日本 😀",
		"a\nb\tc":                            "a\nb\tc",
		"\x1b[31mred\x1b[0m":                 "?[31mred?[0m",
		"a\rb":                               "a?b",
		"bell\a":                             "bell?",
		"nul\x00":                            "nul?",
		"del\x7f":                            "del?",
		"\u0080\u0085\u009b\u009f":           "????",
		" ¡":                                 " ¡",
		"evil\u202Efdp.exe":                  "evil?fdp.exe", // a right-to-left override hides an extension
		"שלום עולם مرحبا":                    "שלום עולם مرحبا",
		"\U0001F468\u200d\U0001F469":         "\U0001F468\u200d\U0001F469", // an emoji sequence keeps its joiner
		"می\u200cخ":                          "می\u200cخ",                  // Persian keeps its non-joiner
		"❤\ufe0f ❤\ufe0e":                    "❤\ufe0f ❤\ufe0e",            // emoji and text presentation
		"❤\ufe00":                            "❤?",                         // another variation selector
		"flag\U0001F3F4\U000E0067\U000E007F": "flag\U0001F3F4??",           // tag characters of a flag are lost
		"a\u2028b\u2029c":                    "a?b?c",
		"a\xffb":                             "a�b", // a byte that is not UTF-8
		hostile:                              "x?[2J?]0;owned??spoof???????????\u200d y\tz",
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
	// The named string types of the domain are text too.
	if got := escape(decision.OptionKey("key\x1b\u202E")); got != "key??" {
		t.Errorf("escape(OptionKey) = %q, want key??", got)
	}
}

// TestShortFieldsStayOnOneLine and TestLongFieldsAreBlocks: the two layouts of 09
// §9.6, each against the lines the design gives.
func TestShortFieldsStayOnOneLine(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"a":           "a",
		"a\nb":        "a␤b",
		"a\tb":        "a␉b",
		"a\n\tb\n":    "a␤␉b␤",
		"a\r\nb":      "a?␤b",
		"a\u2028b\nc": "a?b␤c",
		"\x1b[2J\nx":  "?[2J␤x",
		"already ␤":   "already ␤", // a symbol written by a principal looks the same: §9.10
	} {
		if got := short(in); got != want {
			t.Errorf("short(%q) = %q, want %q", in, got, want)
		}
		if strings.ContainsAny(short(in), "\n\t") {
			t.Errorf("short(%q) = %q holds a newline or a tab", in, short(in))
		}
	}
	var out bytes.Buffer
	writeShort(&out, 2, "title [by human X]", "a\nb\tc")
	if want := "  title [by human X]: a␤b␉c\n"; out.String() != want {
		t.Errorf("writeShort = %q, want %q", out.String(), want)
	}
}

func TestLongFieldsAreBlocks(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, text string
		indent     int
		want       string
	}{
		{"one line", "Implement reservation.", 2, "  objective:\n    | Implement reservation.\n"},
		{"two lines, as the design shows", "Implement reservation.\nCallers must not block.", 2,
			"  objective:\n    | Implement reservation.\n    | Callers must not block.\n"},
		{"a tab", "a\n\tb", 4, "    objective:\n      | a\n      | ␉b\n"},
		{"a carriage return and an escape", "a\r\nb\x1b[2J", 2, "  objective:\n    | a?\n    | b?[2J\n"},
		{"a blank line and a last newline", "a\n\nb\n", 2, "  objective:\n    | a\n    | \n    | b\n    | \n"},
		{"a line that looks like a label and a gutter", "title [by human X]: y\n| z", 2, "  objective:\n    | title [by human X]: y\n    | | z\n"},
		{"empty", "", 2, "  objective:\n    | \n"},
	} {
		var out bytes.Buffer
		writeLong(&out, c.indent, "objective", c.text)
		if out.String() != c.want {
			t.Errorf("%s: writeLong = %q, want %q", c.name, out.String(), c.want)
		}
	}
}

func TestByEscapesTheWordsOfTheLabel(t *testing.T) {
	t.Parallel()
	id := uuid.MustParse("01890000-0000-7000-8000-00000000000a")
	for _, c := range []struct {
		in   wire.Written
		want string
	}{
		{wire.Written{By: id, Kind: "human"}, "[by human 01890000-0000-7000-8000-00000000000a]"},
		{wire.Written{By: id, Kind: "agent", ProposedVia: "agent"}, "[by agent 01890000-0000-7000-8000-00000000000a via agent]"},
		{wire.Written{By: id, Kind: "ag\nent\x1b", ProposedVia: "vi\ta\u202E"}, "[by ag␤ent? 01890000-0000-7000-8000-00000000000a via vi␉a?]"},
	} {
		if got := by(c.in); got != c.want {
			t.Errorf("by(%+v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDecisionShowEscapesEveryFieldAPrincipalWrote(t *testing.T) {
	t.Parallel()
	by := uuid.MustParse("01890000-0000-7000-8000-00000000000a")
	v := decision.View{
		Record: decision.Record{SubjectKey: "subject", LatestRevisionNo: 2},
		Revisions: []decision.RevisionView{
			{
				Revision: decision.Revision{
					RevisionNo: 1, Title: field("first title"), Context: field("first context"), ProposedVia: decision.ProposedViaAgent,
					Chosen:       decision.Option{Key: "first-key", Summary: field("first chosen summary"), Rationale: field("first rationale")},
					Alternatives: []decision.Alternative{{Key: "alt-key", Summary: field("alternative summary"), RejectionReason: field("alternative reason")}},
					References:   []decision.Reference{{Label: field("reference label"), URL: field("reference url")}},
				},
				Status:   decision.StatusRejected,
				Decision: &decision.HumanDecision{RevisionNo: 1, Outcome: decision.OutcomeReject, Reason: field("reject reason"), DecidedBy: by, DecidedAt: time.Unix(0, 0).UTC()},
			},
			{
				Revision: decision.Revision{
					RevisionNo: 2, Title: field("second title"), Context: field("second context"), ProposedVia: decision.ProposedViaAgent, Reconsiders: true, WhatChanged: field("what changed"),
					Chosen: decision.Option{Key: "second-key", Summary: field("second chosen summary"), Rationale: field("second rationale")},
				},
				Status: decision.StatusProposed,
				Reproposal: &decision.ReproposalMatch{OptionKey: "second-key", Acknowledged: true,
					MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision},
			},
		},
	}
	doc := wire.NewDecision(v)
	doc.Revisions[1].Reproposal.EarlierReason = field("earlier reason")
	checkText(t, "decision show", doc, showText,
		[]string{"first title", "first chosen summary", "alternative summary", "reference label", "reference url", "second title", "second chosen summary"},
		[]string{"first context", "first rationale", "alternative reason", "reject reason", "second context", "second rationale", "what changed", "earlier reason"})
	// One revision of it is the same.
	one, err := wire.OnlyRevision("cli.decision", doc, 1)
	if err != nil {
		t.Fatal(err)
	}
	checkText(t, "decision show --revision 1", one, showText,
		[]string{"first title", "first chosen summary", "alternative summary", "reference label", "reference url"},
		[]string{"first context", "first rationale", "alternative reason", "reject reason"})
}

func TestBriefEscapesEveryFieldAPrincipalWrote(t *testing.T) {
	t.Parallel()
	agent := brief.Written{By: uuid.MustParse("01890000-0000-7000-8000-00000000000a"), Kind: tenancy.KindAgent, ProposedVia: decision.ProposedViaAgent}
	earlier := brief.Rejection{OptionKey: "rejected-key", Summary: field("rejected summary"), SummaryBy: agent,
		Reason: field("rejected reason"), ReasonBy: agent, RevisionNo: 1, Source: decision.MatchedSourceRejectedRevision}
	b := brief.Brief{
		Schema: brief.Schema, GeneratedAt: time.Unix(0, 0).UTC(),
		Task: brief.TaskSummary{ID: uuid.MustParse("01890000-0000-7000-8000-00000000000b"), Title: field("task title"), Objective: field("task objective"), CreatedBy: agent},
		Subjects: []brief.SubjectSection{{
			SubjectKey: "subject", LatestRevision: 2,
			Accepted: &brief.AcceptedView{RevisionNo: 1, Proposal: agent,
				Chosen: decision.Option{Key: "accepted-key", Summary: field("accepted summary"), Rationale: field("accepted rationale")}},
			RejectedOptions: []brief.RejectedOption{{Rejection: earlier}},
			Pending: &brief.PendingView{RevisionNo: 2, Proposal: agent,
				Chosen:           decision.Option{Key: "pending-key", Summary: field("pending summary")},
				Reproposal:       &decision.ReproposalMatch{OptionKey: "rejected-key", MatchedRevisionNo: 1, MatchedSource: decision.MatchedSourceRejectedRevision},
				EarlierRejection: &earlier},
		}},
		Omissions: []brief.Omission{{SubjectKey: "omitted", Reason: brief.OmissionNoDecisionRecord}},
	}
	checkText(t, "brief", wire.NewBrief(b), briefText,
		[]string{"task title", "accepted summary", "rejected summary", "pending summary"},
		[]string{"task objective", "accepted rationale", "rejected reason"})
	// The flag's reason stands in a block of its own, behind its author label.
	var out bytes.Buffer
	briefText(&out, wire.NewBrief(b))
	if !strings.Contains(out.String(), "earlier reason [by agent 01890000-0000-7000-8000-00000000000a via agent]:\n") {
		t.Errorf("brief lacks the earlier reason of the flag as a block under its label:\n%s", out.String())
	}
}

func TestTaskTextEscapesTheTitle(t *testing.T) {
	t.Parallel()
	tk := task.Task{ID: uuid.MustParse("01890000-0000-7000-8000-00000000000c"), Title: field("task title"), Kind: task.KindEngineering, State: task.StateBacklog, Revision: 1}
	checkText(t, "task", wire.NewTask(tk, ""), taskText, []string{"task title"}, nil)
}

// TestWorkspaceCreateEscapesTheSubject: the subject of the first human's identity
// is whatever the identity provider calls them, up to 255 characters of any kind, and
// it ends the line that names the link (09 §9.6).
func TestWorkspaceCreateEscapesTheSubject(t *testing.T) {
	t.Parallel()
	doc := wire.WorkspaceCreated{
		ID: uuid.MustParse("01890000-0000-7000-8000-00000000000d"), Slug: "payments",
		FirstHuman:         wire.Principal{ID: uuid.MustParse("01890000-0000-7000-8000-00000000000e"), Handle: "lead", Kind: "human"},
		FirstHumanIdentity: &wire.FirstHumanIdentity{Issuer: "https://issuer.example", Subject: "sub\n\tforged line " + forgedLabel},
	}
	var out bytes.Buffer
	workspaceText(&out, doc)
	want := "workspace payments created (id 01890000-0000-7000-8000-00000000000d)\n" +
		"first human lead (id 01890000-0000-7000-8000-00000000000e)\n" +
		"lead linked to https://issuer.example sub␤␉forged line " + forgedLabel + "\n"
	if out.String() != want {
		t.Errorf("workspace create text = %q, want %q", out.String(), want)
	}
	checkLayout(t, "workspace create", out.String())
	checkText(t, "workspace create", wire.WorkspaceCreated{FirstHuman: wire.Principal{Handle: "lead"},
		FirstHumanIdentity: &wire.FirstHumanIdentity{Issuer: "https://issuer.example", Subject: field("subject")}}, workspaceText, []string{"subject"}, nil)
}

// TestIntegrationEveryCommandEscapesWhatAPrincipalWrote runs the commands that
// print text a principal wrote, in both modes, against real PostgreSQL: the output
// of each, not only the printing function, escapes it, shows its newlines and tabs
// as 09 §9.6 says, and --json does not change it.
func TestIntegrationEveryCommandEscapesWhatAPrincipalWrote(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	ws, human := env.Workspace(t)
	agent := env.Principal(t, human, tenancy.KindAgent)
	colleague := env.Principal(t, human, tenancy.KindHuman)
	// Each call, each command included, has a deadline of its own: about twenty
	// commands run here, each opening a pool, and one budget made at the start would
	// run out under load.
	handleOf := func(a tenancy.Actor) string {
		t.Helper()
		p, err := env.Tenancy.Self(postgrestest.Context(t), a)
		if err != nil {
			t.Fatal(err)
		}
		return p.Handle
	}
	humanHandle, agentHandle, colleagueHandle := handleOf(human), handleOf(agent), handleOf(colleague)
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), OIDCIssuer: testIssuer}

	// run executes one command as who, and returns its stdout.
	run := func(who string, asJSON bool, args ...string) string {
		t.Helper()
		all := append([]string{"--workspace", ws.Slug, "--as", who}, args...)
		if asJSON {
			all = append(all, "--json")
		}
		var stdout, stderr bytes.Buffer
		if code := Run(postgrestest.Context(t), cfg, all, &stdout, &stderr); code != ExitOK {
			t.Fatalf("cohivela %s: exit %d, stderr %q", args[0], code, stderr.String())
		}
		return stdout.String()
	}
	// check runs a command that reads (or an idempotent one) in the two modes.
	check := func(what, who string, args []string, shortNames, longNames []string) {
		t.Helper()
		text, js := run(who, false, args...), run(who, true, args...)
		if hasControl(text) {
			t.Errorf("%s: the text output holds a control character: %q", what, text)
		}
		checkLayout(t, what, text)
		for _, name := range shortNames {
			if !strings.Contains(text, wantShort(name)+"\n") {
				t.Errorf("%s: the text output lacks %q as a short field: %q", what, name, text)
			}
		}
		for _, name := range longNames {
			if !hasBlock(text, wantLong(name)) {
				t.Errorf("%s: the text output lacks %q as a long field: %q", what, name, text)
			}
		}
		var decoded any
		if err := json.Unmarshal([]byte(js), &decoded); err != nil {
			t.Fatalf("%s: --json output: %v", what, err)
		}
		strs := leaves(decoded, map[string]bool{})
		for _, name := range append(append([]string{}, shortNames...), longNames...) {
			if !strs[field(name)] {
				t.Errorf("%s: --json lacks %q as it was written", what, name)
			}
		}
	}

	// A task, whose title is short text and whose objective is long.
	create := []string{"task", "create", "--title", field("task title"), "--objective", field("task objective"), "--owner", humanHandle}
	var made struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(run(agentHandle, true, create...)), &made); err != nil || made.ID == "" {
		t.Fatalf("task create --json: %v", err)
	}
	check("task create", agentHandle, create, []string{"task title"}, nil)
	check("task show", agentHandle, []string{"task", "show", made.ID}, []string{"task title"}, nil)
	// A move changes the task, so each mode makes its own.
	text := run(agentHandle, false, "task", "move", made.ID, "ready", "--expected-revision", "1")
	if !strings.Contains(text, "  title: "+wantShort("task title")+"\n") || hasControl(text) {
		t.Errorf("task move: text = %q, want the title on one line, escaped", text)
	}
	checkLayout(t, "task move", text)
	var moved struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(run(agentHandle, true, "task", "move", made.ID, "in_progress", "--expected-revision", "2")), &moved); err != nil || moved.Title != field("task title") {
		t.Errorf("task move --json: title %q (%v), want it as it was written", moved.Title, err)
	}

	// A decision proposed by the agent, then accepted with a reason by the person.
	const subject = "cache/engine"
	propose := []string{"decision", "propose", subject, "--title", field("title"), "--context", field("context"),
		"--choose", "redis:" + field("chosen summary"), "--rationale", field("rationale"), "--alt", "memcached:" + field("alternative summary") + ":" + field("alternative reason"),
		"--ref", "label=https://example.com/", "--expected-latest-revision", "0", "--owner", humanHandle}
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
		[]string{"title", "chosen summary", "alternative summary"}, []string{"context", "rationale", "alternative reason", "accept reason"})

	// The brief of a task that depends on it.
	run(agentHandle, true, "task", "subject", "add", made.ID, subject)
	check("brief", agentHandle, []string{"brief", made.ID},
		[]string{"task title", "chosen summary", "alternative summary"}, []string{"task objective", "rationale", "alternative reason"})

	// A dependency version, whose label is short text, and a token, whose label is the last field of its line.
	record := []string{"dependency", "record", "contract:x", "--label", field("version label"), "--hash", strings.Repeat("ab", 32)}
	if text := run(humanHandle, false, record...); !strings.Contains(text, "  label: "+wantShort("version label")+"\n") || hasControl(text) {
		t.Errorf("dependency record: text = %q, want the label escaped on a line of its own", text)
	}
	issue := []string{"token", "issue", agentHandle, "--label", field("token label")}
	run(humanHandle, true, issue...)
	if text := run(humanHandle, false, "token", "list"); !strings.Contains(text, "\t"+wantShort("token label")+"\n") || hasControl(text) {
		t.Errorf("token list: text = %q, want the label escaped at the end of its line", text)
	}
	var version struct {
		Label string `json:"label"`
	}
	js := run(humanHandle, true, "dependency", "record", "contract:x", "--label", field("version label"), "--hash", strings.Repeat("cd", 32))
	if err := json.Unmarshal([]byte(js), &version); err != nil || version.Label != field("version label") {
		t.Errorf("dependency record --json = %q (%v), want the label as it was written", js, err)
	}

	// An identity, whose subject is the last field of its line.
	link := []string{"identity", "link", colleagueHandle, "--issuer", testIssuer, "--subject", field("link subject")}
	if text := run(humanHandle, false, link...); !strings.HasSuffix(text, " "+wantShort("link subject")+"\n") || hasControl(text) {
		t.Errorf("identity link: text = %q, want the subject escaped at the end of its line", text)
	}

	// A workspace whose first human is linked to a subject of the same kind.
	slug := env.IDs.New().String()
	var stdout, stderr bytes.Buffer
	code := Run(postgrestest.Context(t), cfg, []string{"workspace", "create", slug, "--name", "Payments", "--first-human", "lead", "--first-human-issuer", testIssuer,
		"--first-human-subject", field("workspace subject")}, &stdout, &stderr)
	if want := " " + wantShort("workspace subject") + "\n"; code != ExitOK || !strings.HasSuffix(stdout.String(), want) || hasControl(stdout.String()) {
		t.Errorf("workspace create: exit %d, stdout %q, stderr %q, want the subject escaped at the end of the last line", code, stdout.String(), stderr.String())
	}
	checkLayout(t, "workspace create", stdout.String())
}
