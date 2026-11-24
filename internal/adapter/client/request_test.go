package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
)

// badText is not valid UTF-8: 0xff never occurs in it.
const badText = "a\xffb"

func TestPathArgumentsAreOnePercentEncodedSegment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, value, want string
	}{
		{"a key with a slash and a colon", "docs/api:v1", "docs%2Fapi:v1"},
		{"a single dot is %2E", ".", "%2E"},
		{"two dots are %2E%2E", "..", "%2E%2E"},
		{"three dots are an ordinary name", "...", "..."},
		{"a leading dot is an ordinary name", ".x", ".x"},
		{"a dot with a slash cannot step out of its segment", "../x", "..%2Fx"},
		{"two slashes", "//", "%2F%2F"},
		{"a space", "a b", "a%20b"},
		{"a question mark and a hash", "a?b#c", "a%3Fb%23c"},
		{"a percent sign", "100%", "100%25"},
		{"an encoded dot is not decoded", "%2e", "%252e"},
		{"a non-ASCII character", "é", "%C3%A9"},
		{"a semicolon and a comma", "a;b,c", "a%3Bb%2Cc"},
		{"a backslash", `a\b`, "a%5Cb"},
		{"characters a path segment may hold", "a+b=c&d@e$", "a+b=c&d@e$"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			targets := make(chan string, 4)
			p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				targets <- r.RequestURI
				reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.decision.v1"}`)
			})
			c := newClient(t, p.url())
			ctx := testContext(t)
			if _, err := c.ShowDecision(ctx, tt.value, 0); err != nil {
				t.Fatalf("ShowDecision: %v", err)
			}
			if want := base + "/decisions/" + tt.want; <-targets != want {
				t.Errorf("subject target differs from %q", want)
			}
			if _, err := c.RecordVersion(ctx, tt.value, "k", wire.RecordVersionRequest{}); err == nil {
				// the answer is a decision document, which a version route refuses: only the path matters here
				t.Errorf("RecordVersion accepted a decision document")
			}
			if want := base + "/dependencies/" + tt.want + "/versions"; <-targets != want {
				t.Errorf("dependency target differs from %q", want)
			}
			if _, err := c.DisablePrincipal(ctx, tt.value, "k", wire.DisablePrincipalRequest{}); err == nil {
				t.Errorf("DisablePrincipal accepted a decision document")
			}
			if want := base + "/principals/" + tt.want + "/disable"; <-targets != want {
				t.Errorf("handle target differs from %q", want)
			}
		})
	}
}

func TestTheWorkspaceSlugIsSentPercentEncodedWhateverItHolds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, slug, want string
	}{
		{"an ordinary slug", "acme", "/v1/workspaces/acme/me"},
		{"a dot", ".", "/v1/workspaces/%2E/me"},
		{"two dots", "..", "/v1/workspaces/%2E%2E/me"},
		{"a slash", "a/b", "/v1/workspaces/a%2Fb/me"},
		{"bytes that are not UTF-8 are sent, not refused", "a\xffb", "/v1/workspaces/a%FFb/me"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			targets := make(chan string, 1)
			p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				targets <- r.RequestURI
				reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.me.v1"}`)
			})
			c := newClient(t, p.url(), func(cfg *client.Config) { cfg.Workspace = tt.slug })
			if _, err := c.Me(testContext(t)); err != nil {
				t.Fatalf("Me: %v", err)
			}
			if got := <-targets; got != tt.want {
				t.Errorf("request target = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDotSegmentsReachTheRouterAsTheirValue sends "." and ".." through the
// standard library's own router, which answers the unescaped forms with a
// redirect: the client's %2E is matched, with the value the caller gave.
func TestDotSegmentsReachTheRouterAsTheirValue(t *testing.T) {
	t.Parallel()
	for _, value := range []string{".", ".."} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			values := make(chan string, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/workspaces/{ws}/decisions/{subject}", func(w http.ResponseWriter, r *http.Request) {
				values <- r.PathValue("subject")
				reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.decision.v1"}`)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			c := newClient(t, srv.URL)
			if _, err := c.ShowDecision(testContext(t), value, 0); err != nil {
				t.Fatalf("ShowDecision: %v", err)
			}
			if got := <-values; got != value {
				t.Errorf("subject the router saw = %q, want %q", got, value)
			}
		})
	}
}

func TestAnEmptyPathArgumentIsRefusedBeforeSending(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		field string
		call  func(ctx context.Context, c *client.Client) error
	}{
		{"principal disable handle", "handle", func(ctx context.Context, c *client.Client) error {
			_, err := c.DisablePrincipal(ctx, "", "k", wire.DisablePrincipalRequest{Reason: "r"})
			return err
		}},
		{"identity link handle", "handle", func(ctx context.Context, c *client.Client) error {
			_, err := c.LinkIdentity(ctx, "", "k", wire.LinkIdentityRequest{Issuer: "i", Subject: "s"})
			return err
		}},
		{"decision propose subject", "subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "", "k", wire.ProposeRevisionRequest{})
			return err
		}},
		{"decision show subject", "subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.ShowDecision(ctx, "", 0)
			return err
		}},
		{"decision decide subject", "subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, "", 1, "k", wire.DecideRevisionRequest{})
			return err
		}},
		{"dependency declare subject", "subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.DeclareDependency(ctx, "", "k", wire.DeclareDependencyRequest{DependencyKey: "d"})
			return err
		}},
		{"validation subject", "subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "", "k", wire.ValidateRequest{})
			return err
		}},
		{"dependency record key", "dependency_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "", "k", wire.RecordVersionRequest{})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, ok("cohivela.done.v1"))
			err := tt.call(testContext(t), newClient(t, p.url()))
			requireError(t, err, "invalid", invalid(tt.field, "required"))
			if p.hits.Load() != 0 {
				t.Errorf("requests = %d, want none", p.hits.Load())
			}
		})
	}
}

func TestInvalidUTF8IsRefusedBeforeSendingWithTheFieldOfTheRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		field string
		call  func(ctx context.Context, c *client.Client) error
	}{
		// Path arguments, named by the response field of the path parameter.
		{"handle", func(ctx context.Context, c *client.Client) error {
			_, err := c.DisablePrincipal(ctx, badText, "k", wire.DisablePrincipalRequest{})
			return err
		}},
		{"handle", func(ctx context.Context, c *client.Client) error {
			_, err := c.LinkIdentity(ctx, badText, "k", wire.LinkIdentityRequest{})
			return err
		}},
		{"subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.ShowDecision(ctx, badText, 0)
			return err
		}},
		{"subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, badText, 1, "k", wire.DecideRevisionRequest{})
			return err
		}},
		{"dependency_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, badText, "k", wire.RecordVersionRequest{})
			return err
		}},
		// The query.
		{"state", func(ctx context.Context, c *client.Client) error {
			_, err := c.ListRevalidationItems(ctx, badText)
			return err
		}},
		// Every text of a request document, named as the services name it.
		{"handle", func(ctx context.Context, c *client.Client) error {
			_, err := c.AddPrincipal(ctx, "k", wire.AddPrincipalRequest{Handle: badText})
			return err
		}},
		{"kind", func(ctx context.Context, c *client.Client) error {
			_, err := c.AddPrincipal(ctx, "k", wire.AddPrincipalRequest{Handle: "a", Kind: badText})
			return err
		}},
		{"display_name", func(ctx context.Context, c *client.Client) error {
			_, err := c.AddPrincipal(ctx, "k", wire.AddPrincipalRequest{Handle: "a", Kind: "human", DisplayName: badText})
			return err
		}},
		{"reason", func(ctx context.Context, c *client.Client) error {
			_, err := c.DisablePrincipal(ctx, "a", "k", wire.DisablePrincipalRequest{Reason: badText})
			return err
		}},
		{"issuer", func(ctx context.Context, c *client.Client) error {
			_, err := c.LinkIdentity(ctx, "a", "k", wire.LinkIdentityRequest{Issuer: badText})
			return err
		}},
		{"subject", func(ctx context.Context, c *client.Client) error {
			_, err := c.LinkIdentity(ctx, "a", "k", wire.LinkIdentityRequest{Issuer: "i", Subject: badText})
			return err
		}},
		{"holder", func(ctx context.Context, c *client.Client) error {
			_, err := c.IssueToken(ctx, "k", wire.IssueTokenRequest{Holder: badText})
			return err
		}},
		{"label", func(ctx context.Context, c *client.Client) error {
			_, err := c.IssueToken(ctx, "k", wire.IssueTokenRequest{Holder: "a", Label: badText})
			return err
		}},
		{"expires_in", func(ctx context.Context, c *client.Client) error {
			_, err := c.IssueToken(ctx, "k", wire.IssueTokenRequest{Holder: "a", Label: "l", ExpiresIn: ptr(badText)})
			return err
		}},
		{"title", func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, "k", wire.CreateTaskRequest{Title: badText})
			return err
		}},
		{"objective", func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, "k", wire.CreateTaskRequest{Title: "t", Objective: badText})
			return err
		}},
		{"owner", func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, "k", wire.CreateTaskRequest{Title: "t", Objective: "o", Owner: badText})
			return err
		}},
		{"kind", func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, "k", wire.CreateTaskRequest{Title: "t", Objective: "o", Owner: "a", Kind: ptr(badText)})
			return err
		}},
		{"assignee", func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, "k", wire.CreateTaskRequest{Title: "t", Objective: "o", Owner: "a", Assignee: badText})
			return err
		}},
		{"state", func(ctx context.Context, c *client.Client) error {
			_, err := c.TransitionTask(ctx, taskID, wire.TransitionTaskRequest{State: badText})
			return err
		}},
		{"reason", func(ctx context.Context, c *client.Client) error {
			_, err := c.TransitionTask(ctx, taskID, wire.TransitionTaskRequest{State: "done", Reason: badText})
			return err
		}},
		{"subject_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.AddTaskSubject(ctx, taskID, "k", wire.AddTaskSubjectRequest{SubjectKey: badText})
			return err
		}},
		{"title", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Title: badText})
			return err
		}},
		{"context", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Context: badText})
			return err
		}},
		{"chosen.key", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Chosen: &wire.Option{Key: badText}})
			return err
		}},
		{"chosen.summary", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Chosen: &wire.Option{Summary: badText}})
			return err
		}},
		{"chosen.rationale", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Chosen: &wire.Option{Rationale: badText}})
			return err
		}},
		{"alternatives.key", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{
				Alternatives: []wire.Alternative{{Key: "ok"}, {Key: badText}}})
			return err
		}},
		{"alternatives.summary", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Alternatives: []wire.Alternative{{Summary: badText}}})
			return err
		}},
		{"alternatives.rejection_reason", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Alternatives: []wire.Alternative{{RejectionReason: badText}}})
			return err
		}},
		{"references.label", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{References: []wire.Reference{{Label: badText}}})
			return err
		}},
		{"references.url", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{References: []wire.Reference{{URL: badText}}})
			return err
		}},
		{"owner", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{Owner: badText})
			return err
		}},
		{"what_changed", func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", "k", wire.ProposeRevisionRequest{WhatChanged: badText})
			return err
		}},
		{"outcome", func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, "s", 1, "k", wire.DecideRevisionRequest{Outcome: badText})
			return err
		}},
		{"content_hash", func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, "s", 1, "k", wire.DecideRevisionRequest{ContentHash: badText})
			return err
		}},
		{"reason", func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, "s", 1, "k", wire.DecideRevisionRequest{Reason: badText})
			return err
		}},
		{"dependency_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.DeclareDependency(ctx, "s", "k", wire.DeclareDependencyRequest{DependencyKey: badText})
			return err
		}},
		{"label", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "d", "k", wire.RecordVersionRequest{Label: badText})
			return err
		}},
		{"content_hash", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "d", "k", wire.RecordVersionRequest{ContentHash: badText})
			return err
		}},
		{"observed_at", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "d", "k", wire.RecordVersionRequest{ObservedAt: ptr(badText)})
			return err
		}},
		{"source", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "d", "k", wire.RecordVersionRequest{Source: badText})
			return err
		}},
		{"content_hash", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "s", "k", wire.ValidateRequest{ContentHash: badText})
			return err
		}},
		{"result", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "s", "k", wire.ValidateRequest{Result: badText})
			return err
		}},
		{"checks.dependency_key", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "s", "k", wire.ValidateRequest{Checks: []wire.CheckRequest{{DependencyKey: badText}}})
			return err
		}},
		{"rationale", func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "s", "k", wire.ValidateRequest{Rationale: badText})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.field, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, ok("cohivela.done.v1"))
			err := tt.call(testContext(t), newClient(t, p.url()))
			requireError(t, err, "invalid", invalid(tt.field, "utf8_without_nul"))
			if p.hits.Load() != 0 {
				t.Errorf("requests = %d, want none", p.hits.Load())
			}
		})
	}
}

func TestIdempotencyKeyIsCheckedBeforeSending(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, key string
		wantRule  string // "" when the key is sent
	}{
		{"a key of one character", "a", ""},
		{"a key of 128 characters", strings.Repeat("k", 128), ""},
		{"a space inside", "a b", ""},
		{"the whole printable range", " !\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"[1:], ""},
		{"empty", "", "printable_ascii_1_128"},
		{"129 characters", strings.Repeat("k", 129), "printable_ascii_1_128"},
		{"a tab", "a\tb", "printable_ascii_1_128"},
		{"a newline", "a\nb", "printable_ascii_1_128"},
		{"a carriage return", "a\rb", "printable_ascii_1_128"},
		{"NUL", "a\x00b", "printable_ascii_1_128"},
		{"DEL", "a\x7fb", "printable_ascii_1_128"},
		{"a non-ASCII character", "café", "printable_ascii_1_128"},
		{"invalid UTF-8", "a\xffb", "printable_ascii_1_128"},
		{"a space at the start", " a", "leading_or_trailing_space"},
		{"a space at the end", "a ", "leading_or_trailing_space"},
		{"only a space", " ", "leading_or_trailing_space"},
		{"spaces at both ends", " a b ", "leading_or_trailing_space"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotKeys := make(chan []string, 1)
			p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				gotKeys <- r.Header.Values("Idempotency-Key")
				reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.done.v1"}`)
			})
			_, err := newClient(t, p.url()).AddTaskSubject(testContext(t), taskID, tt.key, wire.AddTaskSubjectRequest{SubjectKey: "s"})
			if tt.wantRule == "" {
				if err != nil {
					t.Fatalf("AddTaskSubject: %v", err)
				}
				if got := <-gotKeys; len(got) != 1 || got[0] != tt.key {
					t.Errorf("Idempotency-Key = %q, want exactly %q", got, tt.key)
				}
				return
			}
			requireError(t, err, "invalid", invalid("idempotency_key", tt.wantRule))
			if p.hits.Load() != 0 {
				t.Errorf("requests = %d, want none", p.hits.Load())
			}
		})
	}
}

func TestEveryRouteWithAKeyChecksIt(t *testing.T) {
	t.Parallel()
	calls := map[string]func(ctx context.Context, c *client.Client) error{
		"POST /principals": func(ctx context.Context, c *client.Client) error {
			_, err := c.AddPrincipal(ctx, " ", wire.AddPrincipalRequest{})
			return err
		},
		"POST /principals/{handle}/disable": func(ctx context.Context, c *client.Client) error {
			_, err := c.DisablePrincipal(ctx, "h", " ", wire.DisablePrincipalRequest{})
			return err
		},
		"POST /principals/{handle}/identities": func(ctx context.Context, c *client.Client) error {
			_, err := c.LinkIdentity(ctx, "h", " ", wire.LinkIdentityRequest{})
			return err
		},
		"POST /tokens": func(ctx context.Context, c *client.Client) error {
			_, err := c.IssueToken(ctx, " ", wire.IssueTokenRequest{})
			return err
		},
		"POST /tasks": func(ctx context.Context, c *client.Client) error {
			_, err := c.CreateTask(ctx, " ", wire.CreateTaskRequest{})
			return err
		},
		"POST /tasks/{id}/subjects": func(ctx context.Context, c *client.Client) error {
			_, err := c.AddTaskSubject(ctx, taskID, " ", wire.AddTaskSubjectRequest{})
			return err
		},
		"POST /decisions/{subject}/revisions": func(ctx context.Context, c *client.Client) error {
			_, err := c.ProposeRevision(ctx, "s", " ", wire.ProposeRevisionRequest{})
			return err
		},
		"POST /decisions/{subject}/revisions/{n}/decision": func(ctx context.Context, c *client.Client) error {
			_, err := c.DecideRevision(ctx, "s", 1, " ", wire.DecideRevisionRequest{})
			return err
		},
		"POST /decisions/{subject}/dependencies": func(ctx context.Context, c *client.Client) error {
			_, err := c.DeclareDependency(ctx, "s", " ", wire.DeclareDependencyRequest{})
			return err
		},
		"POST /dependencies/{key}/versions": func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordVersion(ctx, "d", " ", wire.RecordVersionRequest{})
			return err
		},
		"POST /decisions/{subject}/validations": func(ctx context.Context, c *client.Client) error {
			_, err := c.RecordValidation(ctx, "s", " ", wire.ValidateRequest{})
			return err
		},
	}
	if len(calls) != 11 { // the 11 routes of the table of 09 §9.4 whose Key column says yes
		t.Fatalf("routes with a key = %d, want 11", len(calls))
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, ok("cohivela.done.v1"))
			requireError(t, call(testContext(t), newClient(t, p.url())), "invalid", invalid("idempotency_key", "leading_or_trailing_space"))
			if p.hits.Load() != 0 {
				t.Errorf("requests = %d, want none", p.hits.Load())
			}
		})
	}
}

func TestFaultsAreReportedInTheOrderOfTheServer(t *testing.T) {
	t.Parallel()
	p := newProbe(t, ok("cohivela.done.v1"))
	c := newClient(t, p.url())
	ctx := testContext(t)
	bad := wire.AddTaskSubjectRequest{SubjectKey: badText}
	// A path argument first, then the key, then the document.
	_, err := c.ProposeRevision(ctx, "", " ", wire.ProposeRevisionRequest{Title: badText})
	requireError(t, err, "invalid", invalid("subject_key", "required"))
	_, err = c.ProposeRevision(ctx, "s", " ", wire.ProposeRevisionRequest{Title: badText})
	requireError(t, err, "invalid", invalid("idempotency_key", "leading_or_trailing_space"))
	_, err = c.AddTaskSubject(ctx, taskID, "k", bad)
	requireError(t, err, "invalid", invalid("subject_key", "utf8_without_nul"))
	if p.hits.Load() != 0 {
		t.Errorf("requests = %d, want none", p.hits.Load())
	}
}

func TestARequestBodyOfOneMiBIsSentAndOneByteMoreIsRefused(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	// The padding goes in one text field, so the document's size is its base plus the padding.
	baseSize, err := json.Marshal(wire.ProposeRevisionRequest{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, tt := range []struct {
		name string
		size int
		sent bool
	}{
		{"exactly 1 MiB is sent", limit, true},
		{"1 MiB and one byte is refused", limit + 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lengths := make(chan int, 1)
			p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				lengths <- len(b)
				reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.decision.proposed.v1"}`)
			})
			doc := wire.ProposeRevisionRequest{Context: strings.Repeat("a", tt.size-len(baseSize))}
			_, err := newClient(t, p.url()).ProposeRevision(testContext(t), "s", "k", doc)
			if tt.sent {
				if err != nil {
					t.Fatalf("ProposeRevision: %v", err)
				}
				if n := <-lengths; n != limit {
					t.Errorf("body = %d bytes, want %d", n, limit)
				}
				return
			}
			requireError(t, err, "invalid", invalid("body", "too_large"))
			if p.hits.Load() != 0 {
				t.Errorf("requests = %d, want none", p.hits.Load())
			}
		})
	}
}

func TestTheDocumentIsWrittenAsUTF8WithoutEscapingMarkupOrNonASCII(t *testing.T) {
	t.Parallel()
	bodies := make(chan string, 1)
	p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- string(b)
		reply(w, http.StatusOK, "application/json", `{"schema":"cohivela.done.v1"}`)
	})
	// <, > and & stay as they are, a non-ASCII letter is written in UTF-8, and U+2028
	// is the one character encoding/json still escapes. The document has no final newline.
	in := wire.AddTaskSubjectRequest{SubjectKey: "a<b>&c é\u2028"}
	if _, err := newClient(t, p.url()).AddTaskSubject(testContext(t), taskID, "k", in); err != nil {
		t.Fatalf("AddTaskSubject: %v", err)
	}
	const want = `{"subject_key":"a<b>&c é\u2028"}`
	if got := <-bodies; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}
