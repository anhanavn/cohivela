package client_test

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
)

var (
	taskID  = uuid.MustParse("0198a1c2-0000-7000-8000-000000000001")
	tokenID = uuid.MustParse("0198a1c2-0000-7000-8000-000000000002")
)

func ptr[T any](v T) *T { return &v }

// seen is what the server saw of one request.
type seen struct {
	method, uri string
	header      http.Header
	body        string
}

type routeCase struct {
	name   string
	method string
	uri    string         // the exact request target, written out from the table of 09 §9.4
	key    string         // the Idempotency-Key, or "" for a route that takes none
	body   map[string]any // the request document as the server decodes it, or nil for a route that takes none
	schema string
	call   func(ctx context.Context, c *client.Client) (schema string, raw []byte, err error)
}

const base = "/v1/workspaces/acme"

// routeCases lists the 21 routes of the table of 09 §9.4 (GET /me and the 20 below
// it), each with its method, its path, its query, its headers and its document
// written out here and not taken from the client.
func routeCases() []routeCase {
	return []routeCase{
		{
			name: "GET /me", method: "GET", uri: base + "/me", schema: "cohivela.me.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.Me(ctx)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /principals", method: "GET", uri: base + "/principals", schema: "cohivela.principals.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ListPrincipals(ctx)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /principals", method: "POST", uri: base + "/principals", key: "key-add", schema: "cohivela.principal.v1",
			body: map[string]any{"handle": "ada", "kind": "human", "display_name": "Ada"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.AddPrincipal(ctx, "key-add", wire.AddPrincipalRequest{Handle: "ada", Kind: "human", DisplayName: "Ada"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /principals/{handle}/disable", method: "POST", uri: base + "/principals/ada/disable", key: "key-disable",
			schema: "cohivela.principal.v1", body: map[string]any{"reason": "left the team"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.DisablePrincipal(ctx, "ada", "key-disable", wire.DisablePrincipalRequest{Reason: "left the team"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /principals/{handle}/identities", method: "POST", uri: base + "/principals/ada/identities", key: "key-link",
			schema: "cohivela.identity.v1", body: map[string]any{"issuer": "https://issuer.example", "subject": "sub-1"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.LinkIdentity(ctx, "ada", "key-link", wire.LinkIdentityRequest{Issuer: "https://issuer.example", Subject: "sub-1"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /tokens", method: "GET", uri: base + "/tokens", schema: "cohivela.tokens.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ListTokens(ctx)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /tokens", method: "POST", uri: base + "/tokens", key: "key-issue", schema: "cohivela.token.v1",
			body: map[string]any{"holder": "bot", "label": "ci", "expires_in": "30d"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.IssueToken(ctx, "key-issue", wire.IssueTokenRequest{Holder: "bot", Label: "ci", ExpiresIn: ptr("30d")})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /tokens/{id}/revoke", method: "POST", uri: base + "/tokens/0198a1c2-0000-7000-8000-000000000002/revoke",
			schema: "cohivela.token.revocation.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.RevokeToken(ctx, tokenID)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /tasks", method: "POST", uri: base + "/tasks", key: "key-task", schema: "cohivela.task.v1",
			body: map[string]any{"title": "Ship", "objective": "Ship it", "owner": "ada", "kind": nil, "assignee": ""},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.CreateTask(ctx, "key-task", wire.CreateTaskRequest{Title: "Ship", Objective: "Ship it", Owner: "ada"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /tasks/{id}", method: "GET", uri: base + "/tasks/0198a1c2-0000-7000-8000-000000000001", schema: "cohivela.task.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.GetTask(ctx, taskID)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /tasks/{id}/transitions", method: "POST", uri: base + "/tasks/0198a1c2-0000-7000-8000-000000000001/transitions",
			schema: "cohivela.task.v1", body: map[string]any{"state": "in_progress", "expected_revision": float64(3), "reason": ""},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.TransitionTask(ctx, taskID, wire.TransitionTaskRequest{State: "in_progress", ExpectedRevision: ptr(int64(3))})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /tasks/{id}/subjects", method: "POST", uri: base + "/tasks/0198a1c2-0000-7000-8000-000000000001/subjects",
			key: "key-subject", schema: "cohivela.done.v1", body: map[string]any{"subject_key": "docs/api:v1"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.AddTaskSubject(ctx, taskID, "key-subject", wire.AddTaskSubjectRequest{SubjectKey: "docs/api:v1"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /tasks/{id}/brief", method: "GET", uri: base + "/tasks/0198a1c2-0000-7000-8000-000000000001/brief", schema: "cohivela.brief.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.GetBrief(ctx, taskID)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /decisions/{subject}/revisions", method: "POST", uri: base + "/decisions/docs%2Fapi:v1/revisions", key: "key-propose",
			schema: "cohivela.decision.proposed.v1",
			body: map[string]any{
				"title": "Use REST", "context": "We need an API",
				"chosen": map[string]any{"key": "rest", "summary": "REST over HTTP", "rationale": "Simple"},
				"alternatives": []any{
					map[string]any{"key": "grpc", "summary": "gRPC: binary", "rejection_reason": "Tooling"},
				},
				"references":               []any{map[string]any{"label": "RFC 9110", "url": "https://www.rfc-editor.org/rfc/rfc9110"}},
				"expected_latest_revision": float64(0), "owner": "ada", "reconsiders": false, "what_changed": "",
			},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ProposeRevision(ctx, "docs/api:v1", "key-propose", wire.ProposeRevisionRequest{
					Title: "Use REST", Context: "We need an API",
					Chosen:                 &wire.Option{Key: "rest", Summary: "REST over HTTP", Rationale: "Simple"},
					Alternatives:           []wire.Alternative{{Key: "grpc", Summary: "gRPC: binary", RejectionReason: "Tooling"}},
					References:             []wire.Reference{{Label: "RFC 9110", URL: "https://www.rfc-editor.org/rfc/rfc9110"}},
					ExpectedLatestRevision: ptr(0), Owner: "ada",
				})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /decisions/{subject}", method: "GET", uri: base + "/decisions/docs%2Fapi:v1", schema: "cohivela.decision.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ShowDecision(ctx, "docs/api:v1", 0)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /decisions/{subject}?revision_no=2", method: "GET", uri: base + "/decisions/docs%2Fapi:v1?revision_no=2",
			schema: "cohivela.decision.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ShowDecision(ctx, "docs/api:v1", 2)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /decisions/{subject}/revisions/{n}/decision", method: "POST", uri: base + "/decisions/docs%2Fapi:v1/revisions/2/decision",
			key: "key-decide", schema: "cohivela.decision.decided.v1",
			body: map[string]any{"outcome": "accept", "content_hash": "ab12", "reason": ""},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.DecideRevision(ctx, "docs/api:v1", 2, "key-decide", wire.DecideRevisionRequest{Outcome: "accept", ContentHash: "ab12"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /decisions/{subject}/dependencies", method: "POST", uri: base + "/decisions/docs%2Fapi:v1/dependencies",
			key: "key-declare", schema: "cohivela.dependency.declared.v1", body: map[string]any{"dependency_key": "lib:x"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.DeclareDependency(ctx, "docs/api:v1", "key-declare", wire.DeclareDependencyRequest{DependencyKey: "lib:x"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /dependencies/{key}/versions", method: "POST", uri: base + "/dependencies/lib:x/versions", key: "key-version",
			schema: "cohivela.dependency.version.v1",
			body:   map[string]any{"label": "v2", "content_hash": "cd34", "observed_at": "2026-11-24T10:00:00Z", "source": "manual"},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.RecordVersion(ctx, "lib:x", "key-version", wire.RecordVersionRequest{
					Label: "v2", ContentHash: "cd34", ObservedAt: ptr("2026-11-24T10:00:00Z"), Source: "manual"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /decisions/{subject}/validations", method: "POST", uri: base + "/decisions/docs%2Fapi:v1/validations",
			key: "key-validate", schema: "cohivela.validation.v1",
			body: map[string]any{
				"revision_no": float64(2), "content_hash": "ab12", "result": "supported",
				"checks":    []any{map[string]any{"dependency_key": "lib:x", "seq": float64(0)}},
				"rationale": "checked",
			},
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.RecordValidation(ctx, "docs/api:v1", "key-validate", wire.ValidateRequest{
					RevisionNo: ptr(2), ContentHash: "ab12", Result: "supported",
					Checks: []wire.CheckRequest{{DependencyKey: "lib:x", Seq: ptr(0)}}, Rationale: "checked"})
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "POST /revalidation/scan", method: "POST", uri: base + "/revalidation/scan", schema: "cohivela.revalidation.scan.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ScanRevalidation(ctx)
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /revalidation/items", method: "GET", uri: base + "/revalidation/items", schema: "cohivela.revalidation.items.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ListRevalidationItems(ctx, "")
				return d.Doc.Schema, d.Raw, err
			},
		},
		{
			name: "GET /revalidation/items?state=open", method: "GET", uri: base + "/revalidation/items?state=open",
			schema: "cohivela.revalidation.items.v1",
			call: func(ctx context.Context, c *client.Client) (string, []byte, error) {
				d, err := c.ListRevalidationItems(ctx, "open")
				return d.Doc.Schema, d.Raw, err
			},
		},
	}
}

func TestEveryRouteSendsTheRequestOfTheTable(t *testing.T) {
	t.Parallel()
	for _, tt := range routeCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			requests := make(chan seen, 1)
			answer := `{"schema":"` + tt.schema + `","a_field_added_later":[1,2]}`
			p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				requests <- seen{method: r.Method, uri: r.RequestURI, header: r.Header.Clone(), body: string(b)}
				reply(w, http.StatusOK, "application/json; charset=utf-8", answer)
			})
			c := newClient(t, p.url())

			schema, raw, err := tt.call(testContext(t), c)
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if p.hits.Load() != 1 {
				t.Fatalf("requests = %d, want 1", p.hits.Load())
			}
			got := <-requests
			if got.method != tt.method {
				t.Errorf("method = %q, want %q", got.method, tt.method)
			}
			if got.uri != tt.uri {
				t.Errorf("request target = %q, want %q", got.uri, tt.uri)
			}
			wantHeader := map[string][]string{"Authorization": {"Bearer " + canary}, "Accept": {"application/json"}}
			if tt.key != "" {
				wantHeader["Idempotency-Key"] = []string{tt.key}
			}
			if tt.body != nil {
				wantHeader["Content-Type"] = []string{"application/json"}
			}
			for _, name := range []string{"Authorization", "Accept", "Idempotency-Key", "Content-Type", "Cookie"} {
				if !reflect.DeepEqual(got.header.Values(name), wantHeader[name]) {
					t.Errorf("header %s = %q, want %q", name, got.header.Values(name), wantHeader[name])
				}
			}
			if tt.body == nil {
				if got.body != "" {
					t.Errorf("body = %q, want none", got.body)
				}
			} else {
				var doc map[string]any
				if err := jsonUnmarshal(got.body, &doc); err != nil {
					t.Fatalf("the body is not JSON: %v", err)
				}
				if !reflect.DeepEqual(doc, tt.body) {
					t.Errorf("body = %v, want %v", doc, tt.body)
				}
			}
			if schema != tt.schema {
				t.Errorf("decoded schema = %q, want %q", schema, tt.schema)
			}
			if string(raw) != answer {
				t.Errorf("raw = %q, want the server's bytes %q", raw, answer)
			}
		})
	}
}

func TestTheTableHasTwentyOneRoutesAndNoneIsListedTwice(t *testing.T) {
	t.Parallel()
	seenRoute := map[string]bool{}
	routes := 0
	for _, tt := range routeCases() {
		// A query changes the case, not the route.
		route, _, _ := cutQuery(tt.method + " " + tt.uri)
		if !seenRoute[route] {
			routes++
		}
		seenRoute[route] = true
	}
	// 21 rows in the table of 09 §9.4: GET /me and the 20 routes below it. The show
	// route appears once with a query, and the list route likewise.
	if routes != 21 {
		t.Errorf("distinct routes = %d, want 21", routes)
	}
}
