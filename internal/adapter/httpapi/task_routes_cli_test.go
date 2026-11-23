package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/ids"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// This test is an external test package because it runs the CLI in process, as
// the CLI's own tests do, and the CLI imports httpapi for `serve`: an in-package
// test would import itself.

// TestIntegrationTheBriefOverHTTPIsTheCLIsJSONBrief reads the brief of one task
// through the whole handler and through `cohivela --json brief`, and compares
// the decoded documents (09 §9.4: a brief over HTTP is the same cohivela.brief.v1).
// The brief carries an accepted revision with its rejected options, a pending
// one and a subject with no record, so that every part of the document is compared.
func TestIntegrationTheBriefOverHTTPIsTheCLIsJSONBrief(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	cfg := config.Config{DatabaseURL: postgrestest.URL(t)}
	svc, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	slug := "ws-" + uuid.NewString()
	created, err := svc.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: slug, Name: "Brief parity", FirstHumanHandle: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	human := tenancy.Actor{WorkspaceID: created.Workspace.ID, PrincipalID: created.FirstHuman.ID, Kind: tenancy.KindHuman}
	botPrincipal, err := svc.Tenancy.AddPrincipal(ctx, human, tenancy.AddPrincipalInput{Handle: "bot", Kind: tenancy.KindAgent, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	token, err := svc.Tenancy.IssueToken(ctx, human, tenancy.IssueTokenInput{PrincipalID: botPrincipal.ID, Label: "ci", IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	bot := tenancy.Actor{WorkspaceID: human.WorkspaceID, PrincipalID: botPrincipal.ID, Kind: tenancy.KindAgent}

	tk, err := svc.Tasks.Create(ctx, bot, task.CreateInput{Title: "Pick a cache", Objective: "Choose one", Kind: task.KindEngineering,
		OwnerID: human.PrincipalID, IdempotencyKey: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"cache/engine", "no/record"} {
		if err := svc.Tasks.AddSubject(ctx, bot, task.AddSubjectInput{TaskID: tk.ID, SubjectKey: subject, IdempotencyKey: uuid.NewString()}); err != nil {
			t.Fatal(err)
		}
	}
	propose := func(expected int, chosen, rejected string) decision.ProposeResult {
		t.Helper()
		in := decision.ProposeInput{SubjectKey: "cache/engine", ExpectedLatestRevision: expected, Title: "Cache engine", Context: "Which cache",
			Chosen:         decision.Option{Key: decision.OptionKey(chosen), Summary: "Use " + chosen, Rationale: "Because " + chosen},
			Alternatives:   []decision.Alternative{{Key: decision.OptionKey(rejected), Summary: "Use " + rejected, RejectionReason: "Not " + rejected}},
			IdempotencyKey: uuid.NewString()}
		if expected == 0 {
			owner := human.PrincipalID
			in.OwnerID = &owner
		}
		res, err := svc.Decisions.Propose(ctx, bot, in)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := propose(0, "redis", "memcached")
	if _, err := svc.Decisions.Decide(ctx, human, decision.DecideInput{SubjectKey: "cache/engine", RevisionNo: first.RevisionNo,
		ContentHash: first.ContentHash, Outcome: decision.OutcomeAccept, IdempotencyKey: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	propose(first.RevisionNo, "valkey", "etcd")

	srv := httptest.NewServer(httpapi.NewHandler(ctx, httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), Clock: clock.System{}, IDs: ids.UUIDv7{},
	}))
	t.Cleanup(srv.Close)

	start := time.Now()
	viaHTTP := decodeDocument(t, "the HTTP brief", getBrief(t, srv, slug, tk.ID, token.Secret))
	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, cfg, []string{"--json", "--workspace", slug, "--as", "bot", "brief", tk.ID.String()}, &stdout, &stderr)
	end := time.Now()
	if code != cli.ExitOK || stderr.Len() != 0 {
		t.Fatalf("cohivela brief: exit %d, stderr %q", code, stderr.String())
	}
	viaCLI := decodeDocument(t, "the CLI brief", stdout.String())

	// Both documents are stamped by the system clock when they are built, so they
	// differ in generated_at and nothing else: each is checked to lie within the
	// two calls, with a second of slack, and then left out of the comparison.
	for name, doc := range map[string]map[string]any{"the HTTP brief": viaHTTP, "the CLI brief": viaCLI} {
		s, _ := doc["generated_at"].(string)
		at, err := time.Parse(time.RFC3339Nano, s)
		if err != nil || at.Before(start.Add(-time.Second)) || at.After(end.Add(time.Second)) {
			t.Errorf("%s: generated_at = %v (%v), want a time between %v and %v", name, doc["generated_at"], err, start, end)
		}
		delete(doc, "generated_at")
	}
	if viaHTTP["schema"] != "cohivela.brief.v1" {
		t.Errorf("schema = %v, want cohivela.brief.v1", viaHTTP["schema"])
	}
	if subjects, _ := viaHTTP["subjects"].([]any); len(subjects) != 1 {
		t.Errorf("the brief has %d subjects, want the one with a record: %v", len(subjects), viaHTTP)
	}
	if !reflect.DeepEqual(viaHTTP, viaCLI) {
		t.Errorf("the brief over HTTP differs from the CLI's --json brief:\n http %v\n  cli %v", viaHTTP, viaCLI)
	}
}

// getBrief reads the brief of task id through srv as the holder of token and
// returns the body of the one 200 answer.
func getBrief(t *testing.T, srv *httptest.Server, slug string, id uuid.UUID, token string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/workspaces/"+slug+"/tasks/"+id.String()+"/brief", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET brief = %d %s, want 200", resp.StatusCode, body)
	}
	return string(body)
}

// decodeDocument decodes one JSON document into a generic map, so documents are
// compared by their decoded content and never as text (TEST-E2E-04).
func decodeDocument(t *testing.T, name, body string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%s: %q is not one JSON document: %v", name, body, err)
	}
	return doc
}
