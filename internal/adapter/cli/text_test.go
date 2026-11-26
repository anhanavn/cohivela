package cli

import (
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
)

// These tests hold the layout of 09 §9.6, Text output, against the documents the
// renderers are given, whatever backend made them: in remote mode every string of
// a document comes from the network.

// word is what a document holds in a field the system writes, or in a key, a
// handle or a slug: a character that acts on a terminal, a character that reorders
// text, and a newline and a tab in the middle.
const word = "\x1b[2J\u202E\n\tword"

// populate sets every string of v to a text with hostile characters, every pointer
// to a value, every slice to one element and every bool to flag: the fields a
// principal writes as free text to one that ends with a forged label, the others to
// word. It leaves what it cannot set (times, IDs).
func populate(v reflect.Value, flag bool, path string, free bool, freeNames map[string]bool) {
	switch v.Kind() {
	case reflect.String:
		if free {
			v.SetString(path + " " + hostile + "\n\tsecond\nforged line " + forgedLabel)
		} else {
			v.SetString(path + word)
		}
	case reflect.Bool:
		v.SetBool(flag)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		populate(v.Elem(), flag, path, free, freeNames)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		populate(s.Index(0), flag, path, free, freeNames)
		v.Set(s)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			// The reason of an omission is a word of the system, unlike the other reasons.
			isFree := freeNames[name] && v.Type().Name() != "BriefOmission"
			populate(v.Field(i), flag, path+"."+f.Name, isFree, freeNames)
		}
	}
}

// TestEveryStringOfADocumentIsEscaped fills every string of the document of each
// command with hostile text and prints it: nothing acts on the terminal, no
// field starts a line or adds one, no gutter stands outside a long field, and
// nothing follows a principal's text on its line. No field is named here: the
// document holds all of them, so a string a renderer forgets to escape is found.
func TestEveryStringOfADocumentIsEscaped(t *testing.T) {
	t.Parallel()
	// The names of the fields that hold text a principal wrote and that 09 §9.6 calls
	// free: the others are keys, handles and slugs, which stand inside a line, and the
	// words the system writes.
	freeNames := map[string]bool{"title": true, "summary": true, "label": true, "url": true, "subject": true, "objective": true, "context": true,
		"rationale": true, "rejection_reason": true, "reason": true, "what_changed": true, "earlier_reason": true, "display_name": true, "name": true}
	arg := "arg" + word // what a command line named: a handle, a subject key
	cases := []struct {
		name  string
		print func(io.Writer, bool, map[string]bool)
	}{
		{"whoami", printing(whoamiText)},
		{"workspace create", printing(workspaceText)},
		{"principal add", printing(principalAddedText)},
		{"principal list", printing(principalsText)},
		{"principal disable", printing(principalDisabledText)},
		{"identity link", printing(identityLinkedText(arg))},
		{"token issue", printing(tokenIssuedText(arg))},
		{"token list", printing(tokensText)},
		{"task", printing(taskText)},
		{"task subject add", printing(taskSubjectAddedText(uuid.Nil, arg))},
		{"decision propose", printing(proposedText(arg))},
		{"decision show", printing(showText)},
		{"decision accept", printing(decidedText(arg))},
		{"dependency declare", printing(declaredText(arg))},
		{"dependency record", printing(versionText)},
		{"validation record", printing(validatedText(arg))},
		{"revalidation list", printing(itemsText)},
		{"brief", printing(briefText)},
	}
	for _, c := range cases {
		for _, flag := range []bool{false, true} {
			var out strings.Builder
			c.print(&out, flag, freeNames)
			text := out.String()
			if !strings.Contains(text, "?[2J") {
				t.Errorf("%s (bools %t): the text output holds none of the hostile strings: %q", c.name, flag, text)
			}
			if hasControl(text) {
				t.Errorf("%s (bools %t): the text output holds a control character: %q", c.name, flag, text)
			}
			if strings.Contains(text, "\tword") || strings.Contains(text, "\tsecond") {
				t.Errorf("%s (bools %t): a tab of a field is printed as it is: %q", c.name, flag, text)
			}
			checkLayout(t, c.name, text)
		}
	}
}

// printing makes, for a renderer of the documents of type T, the function that
// populates a T and prints it.
func printing[T any](text func(io.Writer, T)) func(io.Writer, bool, map[string]bool) {
	return func(w io.Writer, flag bool, freeNames map[string]bool) {
		var doc T
		populate(reflect.ValueOf(&doc).Elem(), flag, "", false, freeNames)
		text(w, doc)
	}
}

// TestBriefTextIsTheDesignedLayout: the target output of 09 §9.6, in full.
func TestBriefTextIsTheDesignedLayout(t *testing.T) {
	t.Parallel()
	task := uuid.MustParse("01890000-0000-7000-8000-000000000001")
	human := uuid.MustParse("01890000-0000-7000-8000-000000000002")
	agent := uuid.MustParse("01890000-0000-7000-8000-000000000003")
	b := wire.Brief{
		GeneratedAt: time.Unix(0, 0).UTC(),
		Task:        wire.BriefTask{ID: task, Title: "Reserve IPs", Objective: "Implement reservation.\nCallers must not block.", CreatedBy: wire.Written{By: human, Kind: "human"}},
		Subjects: []wire.BriefSubject{{
			SubjectKey: "cache/engine", LatestRevision: 2,
			Accepted: &wire.BriefAccepted{RevisionNo: 1, Chosen: wire.Option{Key: "redis", Summary: "Use Redis", Rationale: "Latency.\nSimplicity."},
				Proposal: wire.Written{By: agent, Kind: "agent", ProposedVia: "agent"}},
			RejectedOptions: []wire.BriefRejected{{BriefRejection: wire.BriefRejection{OptionKey: "memcached", Summary: "Use Memcached", Reason: "No persistence.\nRestarts lose data.",
				SummaryBy: wire.Written{By: agent, Kind: "agent", ProposedVia: "agent"}, ReasonBy: wire.Written{By: human, Kind: "human"}, RevisionNo: 1, Source: "alternative"}}},
			Validity: wire.Assessment{State: "valid"},
			Pending: &wire.BriefPending{RevisionNo: 2, Chosen: wire.Option{Key: "memcached", Summary: "Memcached again"}, Proposal: wire.Written{By: agent, Kind: "agent", ProposedVia: "agent"},
				Reproposal:       &wire.Reproposal{OptionKey: "memcached", MatchedRevisionNo: 1},
				EarlierRejection: &wire.BriefRejection{Reason: "No persistence.", ReasonBy: wire.Written{By: human, Kind: "human"}, RevisionNo: 1}},
		}},
		Omissions: []wire.BriefOmission{{SubjectKey: "gone", Reason: "no_decision_record"}},
	}
	const (
		taskID = "01890000-0000-7000-8000-000000000001"
		hID    = "01890000-0000-7000-8000-000000000002"
		aID    = "01890000-0000-7000-8000-000000000003"
	)
	want := "brief for task " + taskID + ", generated at 1970-01-01T00:00:00Z\n" +
		"  title [by human " + hID + "]: Reserve IPs\n" +
		"  objective [by human " + hID + "]:\n" +
		"    | Implement reservation.\n" +
		"    | Callers must not block.\n" +
		"\n" +
		"cache/engine (latest revision 2; propose with --expected-latest-revision 2)\n" +
		"  accepted: revision 1, redis\n" +
		"    summary [by agent " + aID + " via agent]: Use Redis\n" +
		"    rationale [by agent " + aID + " via agent]:\n" +
		"      | Latency.\n" +
		"      | Simplicity.\n" +
		"  rejected: memcached (revision 1, alternative)\n" +
		"    summary [by agent " + aID + " via agent]: Use Memcached\n" +
		"    reason [by human " + hID + "]:\n" +
		"      | No persistence.\n" +
		"      | Restarts lose data.\n" +
		"  validity: valid; open revalidation items: 0\n" +
		"  pending: revision 2, memcached\n" +
		"    summary [by agent " + aID + " via agent]: Memcached again\n" +
		"    FLAG: re-proposes memcached, rejected in revision 1\n" +
		"      earlier reason [by human " + hID + "]:\n" +
		"        | No persistence.\n" +
		"\n" +
		"omitted: gone (no_decision_record)\n"
	var out strings.Builder
	briefText(&out, b)
	if out.String() != want {
		t.Errorf("brief text:\n%s\nwant:\n%s", out.String(), want)
	}
	checkLayout(t, "brief", out.String())
}

// TestDecisionShowPrintsWhatTheHashCovers: a person who accepts a revision sees its
// title, context, chosen option, rationale, alternatives with their reasons and
// references, which the content hash covers (09 §9.6).
func TestDecisionShowPrintsWhatTheHashCovers(t *testing.T) {
	t.Parallel()
	accepted := 1
	doc := wire.Decision{
		SubjectKey: "cache/engine", LatestRevisionNo: 1, AcceptedRevisionNo: &accepted,
		Revisions: []wire.Revision{{
			RevisionNo: 1, Status: "proposed", ProposedVia: "agent", Title: "Cache engine",
			Context: "Which cache?\nIt must survive restarts.",
			Chosen:  wire.Option{Key: "redis", Summary: "Use Redis", Rationale: "Latency.\nSimplicity."},
			Alternatives: []wire.Alternative{
				{Key: "memcached", Summary: "Use Memcached", RejectionReason: "No persistence."},
				{Key: "none", Summary: "No cache", RejectionReason: "Too slow.\nMeasured."},
			},
			References:  []wire.Reference{{Label: "Bench", URL: "https://example.com/bench"}},
			ContentHash: strings.Repeat("ab", 32),
		}},
	}
	want := "cache/engine: latest revision 1, accepted 1\n" +
		"\n" +
		"revision 1 [proposed] proposed via agent\n" +
		"  title: Cache engine\n" +
		"  context:\n" +
		"    | Which cache?\n" +
		"    | It must survive restarts.\n" +
		"  chosen: redis — Use Redis\n" +
		"  rationale:\n" +
		"    | Latency.\n" +
		"    | Simplicity.\n" +
		"  rejected alternative: memcached — Use Memcached\n" +
		"    reason:\n" +
		"      | No persistence.\n" +
		"  rejected alternative: none — No cache\n" +
		"    reason:\n" +
		"      | Too slow.\n" +
		"      | Measured.\n" +
		"  reference:\n" +
		"    label: Bench\n" +
		"    url: https://example.com/bench\n" +
		"  hash: " + strings.Repeat("ab", 32) + "\n"
	var out strings.Builder
	showText(&out, doc)
	if out.String() != want {
		t.Errorf("decision show text:\n%s\nwant:\n%s", out.String(), want)
	}
	checkLayout(t, "decision show", out.String())
}

// TestKeysAndHandlesStayInsideTheirLine: a key, a handle or a slug, whose
// characters are limited, may be followed by the system's words (09 §9.6), and a
// newline or a tab a remote server puts in one cannot add a line or a column.
func TestKeysAndHandlesStayInsideTheirLine(t *testing.T) {
	t.Parallel()
	id := uuid.MustParse("01890000-0000-7000-8000-000000000001")
	var out strings.Builder
	principalsText(&out, wire.Principals{Principals: []wire.Principal{{ID: id, Kind: "agent", Handle: "bo\nt\tx"}}})
	if want := "bo␤t␉x\tagent\t" + id.String() + "\n"; out.String() != want {
		t.Errorf("principal list = %q, want %q", out.String(), want)
	}
	out.Reset()
	taskSubjectAddedText(id, "a\nb")(&out, wire.Done{})
	if want := "task " + id.String() + " depends on a␤b\n"; out.String() != want {
		t.Errorf("task subject add = %q, want %q", out.String(), want)
	}
	out.Reset()
	versionText(&out, wire.Version{DependencyKey: "contract:x", Seq: 3, Label: "v3\nforged line " + forgedLabel, ContentHash: strings.Repeat("cd", 32)})
	if want := "contract:x version 3 recorded\n  label: v3␤forged line " + forgedLabel + "\n  content hash: " + strings.Repeat("cd", 32) + "\n"; out.String() != want {
		t.Errorf("dependency record = %q, want %q", out.String(), want)
	}
}
