package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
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
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// This test is an external test package for the reason task_routes_cli_test.go
// gives: it runs the CLI in process, and the CLI imports httpapi.

// TestIntegrationTheDecisionOverHTTPIsTheCLIsJSONDecision reads one record through
// the whole handler and through `cohivela --json decision show`, whole and one
// revision at a time, and compares the decoded documents (09 §9.4: the choice of
// one revision is one function of adapter/wire, which both call). The record has an
// accepted revision with a rejected alternative, a rejected revision and a pending
// one that reconsiders it, so that every part of the document is compared, the
// earlier reasons of the flags included.
func TestIntegrationTheDecisionOverHTTPIsTheCLIsJSONDecision(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	cfg := config.Config{DatabaseURL: postgrestest.URL(t)}
	svc, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	slug := "ws-" + uuid.NewString()
	created, err := svc.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: slug, Name: "Decision parity", FirstHumanHandle: "ada"})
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

	const subject = "cache:engine/main"
	propose := func(expected int, chosen string, rejected string, reconsiders bool) decision.ProposeResult {
		t.Helper()
		in := decision.ProposeInput{SubjectKey: subject, ExpectedLatestRevision: expected, Title: "Cache engine", Context: "Which cache",
			Chosen:         decision.Option{Key: decision.OptionKey(chosen), Summary: "Use " + chosen, Rationale: "Because " + chosen},
			References:     []decision.Reference{{Label: "Benchmark", URL: "https://example.com/bench?q=1&r=2"}},
			IdempotencyKey: uuid.NewString()}
		if rejected != "" {
			in.Alternatives = []decision.Alternative{{Key: decision.OptionKey(rejected), Summary: "Use " + rejected, RejectionReason: "Not " + rejected + " <&>"}}
		}
		if reconsiders {
			in.Reconsiders, in.WhatChanged = true, "A faster build exists"
		}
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
	decide := func(res decision.ProposeResult, outcome decision.Outcome, reason string) {
		t.Helper()
		if _, err := svc.Decisions.Decide(ctx, human, decision.DecideInput{SubjectKey: subject, RevisionNo: res.RevisionNo,
			ContentHash: res.ContentHash, Outcome: outcome, Reason: reason, IdempotencyKey: uuid.NewString()}); err != nil {
			t.Fatal(err)
		}
	}
	first := propose(0, "redis", "memcached", false)
	decide(first, decision.OutcomeAccept, "")
	second := propose(1, "memcached", "", false)
	decide(second, decision.OutcomeReject, "Too slow <&>")
	propose(2, "memcached", "", true)

	srv := httptest.NewServer(httpapi.NewHandler(ctx, httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), Clock: clock.System{}, IDs: ids.UUIDv7{},
	}))
	t.Cleanup(srv.Close)

	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, cfg, append([]string{"--json", "--workspace", slug, "--as", "bot", "decision", "show", subject}, args...), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	for _, only := range []int{0, 1, 2, 3} {
		query, args := "", []string(nil)
		if only != 0 {
			query, args = "revision_no="+strconv.Itoa(only), []string{"--revision", strconv.Itoa(only)}
		}
		name := "revision " + strconv.Itoa(only)
		if only == 0 {
			name = "the whole record"
		}
		status, body := getDecision(t, srv, slug, subject, query, token.Secret)
		if status != http.StatusOK {
			t.Fatalf("%s: GET = %d %s, want 200", name, status, body)
		}
		viaHTTP := decodeDocument(t, name+" over HTTP", body)
		code, stdout, stderr := runCLI(args...)
		if code != cli.ExitOK || stderr != "" {
			t.Fatalf("%s: cohivela decision show: exit %d, stderr %q", name, code, stderr)
		}
		viaCLI := decodeDocument(t, name+" by the CLI", stdout)
		if viaHTTP["schema"] != "cohivela.decision.v1" {
			t.Errorf("%s: schema = %v, want cohivela.decision.v1", name, viaHTTP["schema"])
		}
		wantRevisions := 3
		if only != 0 {
			wantRevisions = 1
		}
		if revs, _ := viaHTTP["revisions"].([]any); len(revs) != wantRevisions {
			t.Errorf("%s: the document has %d revisions, want %d", name, len(revs), wantRevisions)
		}
		if !reflect.DeepEqual(viaHTTP, viaCLI) {
			t.Errorf("%s: the record over HTTP differs from the CLI's --json decision show:\n http %v\n  cli %v", name, viaHTTP, viaCLI)
		}
		// Not only the same document once decoded: the same bytes, including the
		// <, > and & the record holds, which neither side escapes (09 §9.4).
		if body != stdout {
			t.Errorf("%s: the body over HTTP is not the bytes of the CLI's --json decision show:\n http %s\n  cli %s", name, body, stdout)
		}
	}

	// A revision the record lacks is not_found with the same rule in both.
	status, body := getDecision(t, srv, slug, subject, "revision_no=4", token.Secret)
	errDoc := decodeDocument(t, "the HTTP error", body)
	errBody, _ := errDoc["error"].(map[string]any)
	details, _ := errBody["details"].(map[string]any)
	if status != http.StatusNotFound || details["rule"] != "no_such_revision" {
		t.Errorf("GET revision_no=4 = %d %s, want 404 with the rule no_such_revision", status, body)
	}
	if code, _, stderr := runCLI("--revision", "4"); code != cli.ExitNotFound || !strings.Contains(stderr, "no_such_revision") {
		t.Errorf("cohivela decision show --revision 4: exit %d, stderr %q, want not_found with the rule no_such_revision", code, stderr)
	}
}

// getDecision reads the record of subject through srv as the holder of token and
// returns the status and the body.
func getDecision(t *testing.T, srv *httptest.Server, slug, subject, query, token string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	target := srv.URL + "/v1/workspaces/" + slug + "/decisions/" + url.PathEscape(subject)
	if query != "" {
		target += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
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
	return resp.StatusCode, string(body)
}
