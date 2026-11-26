package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// fakeBackend records what a command asked of its backend, as one line per call:
// the method, then the arguments and the request document as JSON. It answers with
// empty documents, or with err.
type fakeBackend struct {
	calls []string
	err   error // returned by every method, before it asks for the key
	asks  bool  // the method asks for the key
}

func (f *fakeBackend) record(method string, key keyFunc, parts ...any) error {
	if f.err != nil {
		return f.err
	}
	var b strings.Builder
	b.WriteString(method)
	if key != nil {
		parts = append([]any{key()}, parts...)
	}
	for _, p := range parts {
		b.WriteByte(' ')
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(p)
		s := b.String()
		b.Reset()
		b.WriteString(strings.TrimSuffix(s, "\n"))
	}
	f.calls = append(f.calls, b.String())
	return nil
}

func (f *fakeBackend) whoami(context.Context) (document[wire.Me], error) {
	return document[wire.Me]{}, f.record("whoami", nil)
}
func (f *fakeBackend) addPrincipal(_ context.Context, key keyFunc, in wire.AddPrincipalRequest) (document[wire.PrincipalDoc], error) {
	return document[wire.PrincipalDoc]{}, f.record("addPrincipal", key, in)
}
func (f *fakeBackend) listPrincipals(context.Context) (document[wire.Principals], error) {
	return document[wire.Principals]{}, f.record("listPrincipals", nil)
}
func (f *fakeBackend) disablePrincipal(_ context.Context, handle string, key keyFunc, in wire.DisablePrincipalRequest) (document[wire.PrincipalDoc], error) {
	return document[wire.PrincipalDoc]{}, f.record("disablePrincipal", key, handle, in)
}
func (f *fakeBackend) linkIdentity(_ context.Context, handle string, key keyFunc, in wire.LinkIdentityRequest) (document[wire.Identity], error) {
	return document[wire.Identity]{}, f.record("linkIdentity", key, handle, in)
}
func (f *fakeBackend) issueToken(_ context.Context, key keyFunc, in wire.IssueTokenRequest) (document[wire.IssuedToken], error) {
	return document[wire.IssuedToken]{}, f.record("issueToken", key, in)
}
func (f *fakeBackend) listTokens(context.Context) (document[wire.Tokens], error) {
	return document[wire.Tokens]{}, f.record("listTokens", nil)
}
func (f *fakeBackend) revokeToken(_ context.Context, id uuid.UUID) (document[wire.RevocationDoc], error) {
	return document[wire.RevocationDoc]{}, f.record("revokeToken", nil, id)
}
func (f *fakeBackend) createTask(_ context.Context, key keyFunc, in wire.CreateTaskRequest) (document[wire.Task], error) {
	return document[wire.Task]{}, f.record("createTask", key, in)
}
func (f *fakeBackend) getTask(_ context.Context, id uuid.UUID) (document[wire.Task], error) {
	return document[wire.Task]{}, f.record("getTask", nil, id)
}
func (f *fakeBackend) transitionTask(_ context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (document[wire.Task], error) {
	return document[wire.Task]{}, f.record("transitionTask", nil, id, in)
}
func (f *fakeBackend) addTaskSubject(_ context.Context, id uuid.UUID, key keyFunc, in wire.AddTaskSubjectRequest) (document[wire.Done], error) {
	return document[wire.Done]{}, f.record("addTaskSubject", key, id, in)
}
func (f *fakeBackend) getBrief(_ context.Context, id uuid.UUID) (document[wire.Brief], error) {
	return document[wire.Brief]{}, f.record("getBrief", nil, id)
}
func (f *fakeBackend) proposeRevision(_ context.Context, subject string, key keyFunc, in wire.ProposeRevisionRequest) (document[wire.Proposed], error) {
	return document[wire.Proposed]{}, f.record("proposeRevision", key, subject, in)
}
func (f *fakeBackend) showDecision(_ context.Context, subject string, revisionNo int) (document[wire.Decision], error) {
	return document[wire.Decision]{}, f.record("showDecision", nil, subject, revisionNo)
}
func (f *fakeBackend) decideRevision(_ context.Context, subject string, revisionNo int, key keyFunc, in wire.DecideRevisionRequest) (document[wire.Decided], error) {
	return document[wire.Decided]{}, f.record("decideRevision", key, subject, revisionNo, in)
}
func (f *fakeBackend) declareDependency(_ context.Context, subject string, key keyFunc, in wire.DeclareDependencyRequest) (document[wire.Declared], error) {
	return document[wire.Declared]{}, f.record("declareDependency", key, subject, in)
}
func (f *fakeBackend) recordVersion(_ context.Context, dependencyKey string, key keyFunc, in wire.RecordVersionRequest) (document[wire.Version], error) {
	return document[wire.Version]{}, f.record("recordVersion", key, dependencyKey, in)
}
func (f *fakeBackend) recordValidation(_ context.Context, subject string, key keyFunc, in wire.ValidateRequest) (document[wire.ValidationDoc], error) {
	return document[wire.ValidationDoc]{}, f.record("recordValidation", key, subject, in)
}
func (f *fakeBackend) scanRevalidation(context.Context) (document[wire.Scan], error) {
	return document[wire.Scan]{}, f.record("scanRevalidation", nil)
}
func (f *fakeBackend) listRevalidationItems(_ context.Context, state string) (document[wire.Items], error) {
	return document[wire.Items]{}, f.record("listRevalidationItems", nil, state)
}

var _ backend = (*fakeBackend)(nil)

const (
	testTaskID = "01890000-0000-7000-8000-00000000000a"
	testHash   = "ab01cd02ef03ab04cd05ef06ab07cd08ef09ab0acd0bef0cab0dcd0eef0fab10"
)

// TestCommandsMapFlagsToTheRequestOfTheirRoute is the mapping of 09 §9.6 and
// ADR-0019 in one table: the line of a command, and the one call that it makes of
// its backend with the request document of the route, as the document is written.
// No flag reaches a backend and nothing is mapped twice.
func TestCommandsMapFlagsToTheRequestOfTheirRoute(t *testing.T) {
	t.Parallel()
	contract := filepath.Join(t.TempDir(), "contract.txt")
	if err := os.WriteFile(contract, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"whoami", []string{"whoami"}, `whoami`},
		{"principal add", []string{"principal", "add", "bot", "--kind", "agent", "--name", "Build Bot"},
			`addPrincipal "k1" {"handle":"bot","kind":"agent","display_name":"Build Bot"}`},
		{"principal list", []string{"principal", "list"}, `listPrincipals`},
		{"principal disable", []string{"principal", "disable", "bob", "--reason", "left"},
			`disablePrincipal "k1" "bob" {"reason":"left"}`},
		{"identity link", []string{"identity", "link", "carol", "--issuer", "https://i.example", "--subject", "s"},
			`linkIdentity "k1" "carol" {"issuer":"https://i.example","subject":"s"}`},
		{"token issue without a lifetime sends none", []string{"token", "issue", "bot", "--label", "ci"},
			`issueToken "k1" {"holder":"bot","label":"ci","expires_in":null}`},
		{"token issue with an empty lifetime sends none", []string{"token", "issue", "bot", "--label", "ci", "--expires-in", ""},
			`issueToken "k1" {"holder":"bot","label":"ci","expires_in":null}`},
		{"token issue sends the lifetime as it was written", []string{"token", "issue", "bot", "--label", "ci", "--expires-in", "30d"},
			`issueToken "k1" {"holder":"bot","label":"ci","expires_in":"30d"}`},
		{"token list", []string{"token", "list"}, `listTokens`},
		{"token revoke", []string{"token", "revoke", testTaskID}, `revokeToken "` + testTaskID + `"`},
		{"task create sends the default kind", []string{"task", "create", "--title", "T", "--objective", "O", "--owner", "alice"},
			`createTask "k1" {"title":"T","objective":"O","owner":"alice","kind":"engineering","assignee":""}`},
		{"task create with a kind and an assignee", []string{"task", "create", "--title", "T", "--objective", "O", "--owner", "alice", "--kind", "research", "--assignee", "carol"},
			`createTask "k1" {"title":"T","objective":"O","owner":"alice","kind":"research","assignee":"carol"}`},
		{"task create with an empty kind sends it", []string{"task", "create", "--title", "T", "--objective", "O", "--owner", "alice", "--kind", ""},
			`createTask "k1" {"title":"T","objective":"O","owner":"alice","kind":"","assignee":""}`},
		{"task show", []string{"task", "show", testTaskID}, `getTask "` + testTaskID + `"`},
		{"task move", []string{"task", "move", testTaskID, "ready", "--expected-revision", "3", "--reason", "r"},
			`transitionTask "` + testTaskID + `" {"state":"ready","expected_revision":3,"reason":"r"}`},
		{"task subject add", []string{"task", "subject", "add", testTaskID, "cache/engine"},
			`addTaskSubject "k1" "` + testTaskID + `" {"subject_key":"cache/engine"}`},
		{"brief", []string{"brief", testTaskID}, `getBrief "` + testTaskID + `"`},
		{"decision propose with everything", []string{"decision", "propose", "cache/engine", "--title", "T", "--context", "C", "--choose", "redis:Redis: fast",
			"--rationale", "R", "--alt", "mc:Memcached:no: persistence", "--ref", "Bench=https://e.example/?a=b", "--expected-latest-revision", "0",
			"--owner", "alice", "--reconsider", "--what-changed", "W"},
			`proposeRevision "k1" "cache/engine" {"title":"T","context":"C","chosen":{"key":"redis","summary":"Redis: fast","rationale":"R"},` +
				`"alternatives":[{"key":"mc","summary":"Memcached","rejection_reason":"no: persistence"}],"references":[{"label":"Bench","url":"https://e.example/?a=b"}],` +
				`"expected_latest_revision":0,"owner":"alice","reconsiders":true,"what_changed":"W"}`},
		{"decision propose with the least", []string{"decision", "propose", "s", "--title", "T", "--context", "C", "--choose", "x:X", "--rationale", "R",
			"--expected-latest-revision", "4"},
			`proposeRevision "k1" "s" {"title":"T","context":"C","chosen":{"key":"x","summary":"X","rationale":"R"},"alternatives":null,"references":null,` +
				`"expected_latest_revision":4,"owner":"","reconsiders":false,"what_changed":""}`},
		{"decision show of a record", []string{"decision", "show", "s"}, `showDecision "s" 0`},
		{"decision show of a revision", []string{"decision", "show", "s", "--revision", "2"}, `showDecision "s" 2`},
		{"decision show sends a revision that cannot exist as it is", []string{"decision", "show", "s", "--revision", "-1"}, `showDecision "s" -1`},
		{"decision accept sends the hash in lower case", []string{"decision", "accept", "s", "--revision", "1", "--hash", strings.ToUpper(testHash)},
			`decideRevision "k1" "s" 1 {"outcome":"accept","content_hash":"` + testHash + `","reason":""}`},
		{"decision reject", []string{"decision", "reject", "s", "--revision", "2", "--hash", testHash, "--reason", "no"},
			`decideRevision "k1" "s" 2 {"outcome":"reject","content_hash":"` + testHash + `","reason":"no"}`},
		{"dependency declare", []string{"dependency", "declare", "s", "contract:x"}, `declareDependency "k1" "s" {"dependency_key":"contract:x"}`},
		{"dependency record from a hash with everything", []string{"dependency", "record", "contract:x", "--label", "v1", "--hash", testHash,
			"--observed-at", "2026-01-02T03:04:05+07:00", "--source", "fixture"},
			`recordVersion "k1" "contract:x" {"label":"v1","content_hash":"` + testHash + `","observed_at":"2026-01-02T03:04:05+07:00","source":"fixture"}`},
		{"dependency record from a file with the least", []string{"dependency", "record", "contract:x", "--label", "v1", "--content-file", contract},
			`recordVersion "k1" "contract:x" {"label":"v1","content_hash":"09bfcc6a14b83e2192b8673677725c84883ee9cd0c70e45c9ec09daa8f2b2847","observed_at":null,"source":""}`},
		{"validation record", []string{"validation", "record", "s", "--revision", "1", "--hash", testHash, "--result", "supported", "--rationale", "R",
			"--checked", "a=1", "--checked", "b=c=2"},
			`recordValidation "k1" "s" {"revision_no":1,"content_hash":"` + testHash + `","result":"supported","checks":[{"dependency_key":"a","seq":1},` +
				`{"dependency_key":"b=c","seq":2}],"rationale":"R"}`},
		{"validation record without checks", []string{"validation", "record", "s", "--revision", "0", "--hash", testHash, "--result", "uncertain", "--rationale", "R"},
			`recordValidation "k1" "s" {"revision_no":0,"content_hash":"` + testHash + `","result":"uncertain","checks":null,"rationale":"R"}`},
		{"revalidation scan", []string{"revalidation", "scan"}, `scanRevalidation`},
		{"revalidation list of every state", []string{"revalidation", "list"}, `listRevalidationItems ""`},
		{"revalidation list of a state", []string{"revalidation", "list", "--state", "open"}, `listRevalidationItems "open"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, asJSON := range []bool{false, true} {
				f := &fakeBackend{}
				var stdout, stderr bytes.Buffer
				args := append(append([]string{}, tt.args...), "--idempotency-key", "k1")
				if asJSON {
					args = append(args, "--json")
				}
				if code := run(context.Background(), config.Config{}, args, &stdout, &stderr, f); code != ExitOK {
					t.Fatalf("json=%t: exit %d, stderr %q, want 0", asJSON, code, stderr.String())
				}
				if len(f.calls) != 1 || f.calls[0] != tt.want {
					t.Errorf("json=%t: calls = %q, want one: %s", asJSON, f.calls, tt.want)
				}
				if stderr.Len() != 0 {
					t.Errorf("json=%t: stderr = %q, want nothing: the key was given", asJSON, stderr.String())
				}
			}
		})
	}
}

// TestCommandsCheckTheirFlagsBeforeCallingTheBackend: what the CLI can refuse by
// itself it refuses first, with its own field names, whatever the backend is
// (09 §9.6, Differences between the modes).
func TestCommandsCheckTheirFlagsBeforeCallingTheBackend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string // the start of the error line
	}{
		{"a lifetime that is no duration", []string{"token", "issue", "bot", "--label", "l", "--expires-in", "soon"}, "cohivela: invalid: cli.token (field=expires_in rule=days_or_duration)"},
		{"a task ID that is no UUID", []string{"task", "show", "x"}, "cohivela: invalid: cli.task (field=task_id rule=uuid)"},
		{"a revision that is no number", []string{"decision", "accept", "s", "--revision", "x", "--hash", testHash}, "cohivela: invalid: cli.decision (field=revision rule=integer)"},
		{"a hash that is no hex", []string{"decision", "accept", "s", "--revision", "1", "--hash", "abcd"}, "cohivela: invalid: cli.decision (field=hash rule=hex_sha256)"},
		{"a time that is no RFC 3339", []string{"dependency", "record", "d", "--label", "l", "--hash", testHash, "--observed-at", "soon"}, "cohivela: invalid: cli.dependency (field=observed_at rule=rfc3339)"},
		{"a check without a sequence", []string{"validation", "record", "s", "--revision", "1", "--hash", testHash, "--result", "supported", "--rationale", "r", "--checked", "a=x"}, "cohivela: invalid: cli.validation (field=checked rule=integer)"},
		{"a choice without a colon", []string{"decision", "propose", "s", "--title", "t", "--context", "c", "--choose", "x", "--rationale", "r", "--expected-latest-revision", "0"}, "cohivela: invalid: cli.decision (field=choose rule=key_colon_summary)"},
		{"a flag that is missing", []string{"principal", "add", "bot"}, "cohivela: usage: principal add needs --kind"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeBackend{}
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), config.Config{}, tt.args, &stdout, &stderr, f)
			if code != ExitUsage || !strings.HasPrefix(stderr.String(), tt.want) || stdout.Len() != 0 || len(f.calls) != 0 {
				t.Errorf("exit %d, stdout %q, stderr %q, calls %q; want exit %d, nothing on stdout, %q and no call", code, stdout.String(), stderr.String(), f.calls, ExitUsage, tt.want)
			}
		})
	}
}

// TestTheKeyIsAskedForOnlyWhereTheBackendNeedsIt: a command passes the key as a
// function, so that a key is generated and reported on stderr only when the backend
// gets as far as needing it, once however many times it asks (GO-CLI-01).
func TestTheKeyIsAskedForOnlyWhereTheBackendNeedsIt(t *testing.T) {
	t.Parallel()
	args := []string{"principal", "add", "bot", "--kind", "agent"}

	var stdout, stderr bytes.Buffer
	f := &fakeBackend{}
	if code := run(context.Background(), config.Config{}, args, &stdout, &stderr, f); code != ExitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	var call struct{ key string }
	_, rest, _ := strings.Cut(f.calls[0], " ")
	key, _, _ := strings.Cut(rest, " ")
	if err := json.Unmarshal([]byte(key), &call.key); err != nil || call.key == "" || stderr.String() != "idempotency key: "+call.key+"\n" {
		t.Errorf("call %q, stderr %q, want the generated key in the call and once on stderr", f.calls[0], stderr.String())
	}

	// A backend that fails before it needs a key leaves none on stderr.
	stdout.Reset()
	stderr.Reset()
	failing := &fakeBackend{err: errs.E(errs.NotFound, "test.fail", nil, nil)}
	if code := run(context.Background(), config.Config{}, args, &stdout, &stderr, failing); code != ExitNotFound ||
		stderr.String() != "cohivela: not_found: test.fail\n" {
		t.Errorf("exit %d, stderr %q, want %d and only the error line", code, stderr.String(), ExitNotFound)
	}
}

// TestJSONIsTheServersBytesWhenThereAreSomeAndTheEncodedDocumentOtherwise.
func TestJSONIsTheServersBytesWhenThereAreSomeAndTheEncodedDocumentOtherwise(t *testing.T) {
	t.Parallel()
	answer := wire.Done{Schema: "cohivela.done.v1", IdempotencyKey: "<k&>"}
	text := func(w io.Writer, d wire.Done) { _, _ = io.WriteString(w, "text "+d.IdempotencyKey+"\n") }
	tests := []struct {
		name   string
		doc    document[wire.Done]
		asJSON bool
		want   string
	}{
		{"raw bytes win with --json", document[wire.Done]{Doc: answer, Raw: []byte(`{"schema":"cohivela.done.v1","a_new_field":1}` + "\n")}, true,
			`{"schema":"cohivela.done.v1","a_new_field":1}` + "\n"},
		{"the document is encoded without HTML escaping when there are no bytes", document[wire.Done]{Doc: answer}, true,
			`{"schema":"cohivela.done.v1","idempotency_key":"<k&>"}` + "\n"},
		{"text ignores the bytes", document[wire.Done]{Doc: answer, Raw: []byte("{}")}, false, "text <k&>\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			if err := emit(&cmd{stdout: &out, g: globals{json: tt.asJSON}}, tt.doc, text); err != nil || out.String() != tt.want {
				t.Errorf("emit = %q (%v), want %q", out.String(), err, tt.want)
			}
		})
	}
}

// TestTheLocalBackendRefusesARequestThatLacksWhatTheTypeLeavesOptional: the
// commands always set the fields that a pointer makes optional, and the backend
// answers a caller that does not with an error, before it resolves anything and
// so before it opens the database.
func TestTheLocalBackendRefusesARequestThatLacksWhatTheTypeLeavesOptional(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := &localBackend{} // no database URL, no workspace: it must not get that far
	key := func() string { t.Error("a key was asked for"); return "" }
	one := 1
	tests := []struct {
		name string
		call func() error
		want string
	}{
		{"a proposal without its expected revision", func() error {
			_, err := b.proposeRevision(ctx, "s", key, wire.ProposeRevisionRequest{Chosen: &wire.Option{}})
			return err
		}, "field=expected_latest_revision rule=required"},
		{"a proposal without its chosen option", func() error {
			_, err := b.proposeRevision(ctx, "s", key, wire.ProposeRevisionRequest{ExpectedLatestRevision: &one})
			return err
		}, "field=chosen rule=required"},
		{"a move without its expected revision", func() error {
			_, err := b.transitionTask(ctx, uuid.Nil, wire.TransitionTaskRequest{State: "ready"})
			return err
		}, "field=expected_revision rule=required"},
		{"a validation without its revision", func() error {
			_, err := b.recordValidation(ctx, "s", key, wire.ValidateRequest{ContentHash: testHash})
			return err
		}, "field=revision_no rule=required"},
		{"a check without its sequence", func() error {
			_, err := b.recordValidation(ctx, "s", key, wire.ValidateRequest{RevisionNo: &one, ContentHash: testHash, Checks: []wire.CheckRequest{{DependencyKey: "d"}}})
			return err
		}, "field=checks.seq rule=required"},
		{"a decision with a hash that is no hex", func() error {
			_, err := b.decideRevision(ctx, "s", 1, key, wire.DecideRevisionRequest{Outcome: "accept", ContentHash: "abcd"})
			return err
		}, "field=content_hash rule=hex_sha256"},
		{"a version with a time that is no RFC 3339", func() error {
			bad := "soon"
			_, err := b.recordVersion(ctx, "d", key, wire.RecordVersionRequest{Label: "l", ContentHash: testHash, ObservedAt: &bad})
			return err
		}, "field=observed_at rule=rfc3339"},
		{"a token with a lifetime that is no duration", func() error {
			bad := "soon"
			_, err := b.issueToken(ctx, key, wire.IssueTokenRequest{Holder: "bot", Label: "l", ExpiresIn: &bad})
			return err
		}, "field=expires_in rule=days_or_duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.call()
			var e *errs.Error
			if !errors.As(err, &e) || e.Kind != errs.Invalid || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want invalid with %s", err, tt.want)
			}
		})
	}
}
