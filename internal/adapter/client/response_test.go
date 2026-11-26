package client_test

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestASuccessIsDecodedAndItsBytesAreKept(t *testing.T) {
	t.Parallel()
	const answer = `{"schema":"cohivela.me.v1","workspace_id":"0198a1c2-0000-7000-8000-0000000000aa","workspace":"acme",` +
		`"principal":{"id":"0198a1c2-0000-7000-8000-0000000000bb","kind":"agent","handle":"bot","display_name":"Bot",` +
		`"disabled_at":null,"created_at":"2026-11-24T10:00:00.123456Z"},"added_later":{"x":[1]}}`
	p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, "application/json; charset=utf-8", answer)
	})
	d, err := newClient(t, p.url()).Me(testContext(t))
	if err != nil {
		t.Fatalf("Me: %v", err)
	}
	if string(d.Raw) != answer {
		t.Errorf("raw = %q, want the server's bytes", d.Raw)
	}
	if d.Doc.Schema != "cohivela.me.v1" || d.Doc.Workspace != "acme" || d.Doc.Principal.Handle != "bot" || d.Doc.Principal.Kind != "agent" {
		t.Errorf("document = %+v", d.Doc)
	}
	if d.Doc.WorkspaceID != uuid.MustParse("0198a1c2-0000-7000-8000-0000000000aa") || d.Doc.Principal.DisabledAt != nil {
		t.Errorf("workspace ID or disabled_at wrong in %+v", d.Doc)
	}
	if got := d.Doc.Principal.CreatedAt.UnixMicro(); got != 1795514400123456 {
		t.Errorf("created_at = %d microseconds, want 1795514400123456", got)
	}
}

func TestASuccessIsOneDocumentOfTheRouteAndNothingElse(t *testing.T) {
	t.Parallel()
	const me = "cohivela.me.v1"
	tests := []struct {
		name        string
		status      int
		contentType []string // the Content-Type headers, none for an empty list
		body        string
		want        map[string]string // nil: accepted
	}{
		{"JSON with a charset of utf-8", 200, []string{"application/json; charset=utf-8"}, `{"schema":"` + me + `"}`, nil},
		{"JSON without a charset", 200, []string{"application/json"}, `{"schema":"` + me + `"}`, nil},
		{"the media type in capitals with a quoted charset", 200, []string{`APPLICATION/JSON; charset="UTF-8"`}, `{"schema":"` + me + `"}`, nil},
		{"white space around the document", 200, []string{"application/json"}, " \n\t{\"schema\":\"" + me + "\"}\r\n ", nil},
		{"unknown fields are ignored", 200, []string{"application/json"}, `{"schema":"` + me + `","x":{"y":[1,2,null]}}`, nil},
		{"text instead of JSON", 200, []string{"text/html"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"JSON in another charset", 200, []string{"application/json; charset=iso-8859-1"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"another JSON media type", 200, []string{"application/problem+json"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"a longer media type", 200, []string{"application/jsonx"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"no media type", 200, nil, `{"schema":"` + me + `"}`, unexpected(200)},
		{"a media type that does not parse", 200, []string{"json"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"two Content-Type headers", 200, []string{"application/json", "application/json"}, `{"schema":"` + me + `"}`, unexpected(200)},
		{"201 is not 200", 201, []string{"application/json"}, `{"schema":"` + me + `"}`, unexpected(201)},
		{"202 is not 200", 202, []string{"application/json"}, `{"schema":"` + me + `"}`, unexpected(202)},
		{"204 is not 200", 204, nil, ``, unexpected(204)},
		{"206 is not 200", 206, []string{"application/json"}, `{"schema":"` + me + `"}`, unexpected(206)},
		{"another schema", 200, []string{"application/json"}, `{"schema":"cohivela.task.v1"}`, unexpected(200)},
		{"no schema", 200, []string{"application/json"}, `{}`, unexpected(200)},
		{"a schema that is not a string", 200, []string{"application/json"}, `{"schema":1}`, unexpected(200)},
		{"a null schema", 200, []string{"application/json"}, `{"schema":null}`, unexpected(200)},
		{"the schema under another letter case", 200, []string{"application/json"}, `{"Schema":"` + me + `"}`, unexpected(200)},
		{"the schema in capitals", 200, []string{"application/json"}, `{"SCHEMA":"` + me + `"}`, unexpected(200)},
		{"a list", 200, []string{"application/json"}, `[{"schema":"` + me + `"}]`, unexpected(200)},
		{"null", 200, []string{"application/json"}, `null`, unexpected(200)},
		{"a string", 200, []string{"application/json"}, `"` + me + `"`, unexpected(200)},
		{"an empty body", 200, []string{"application/json"}, ``, unexpected(200)},
		{"a document that is cut short", 200, []string{"application/json"}, `{"schema":"` + me + `"`, unexpected(200)},
		{"two documents", 200, []string{"application/json"}, `{"schema":"` + me + `"}{"schema":"` + me + `"}`, unexpected(200)},
		{"text after the document", 200, []string{"application/json"}, `{"schema":"` + me + `"} x`, unexpected(200)},
		{"a byte order mark", 200, []string{"application/json"}, "\xef\xbb\xbf" + `{"schema":"` + me + `"}`, unexpected(200)},
		{"bytes that are not UTF-8 in a string", 200, []string{"application/json"}, `{"schema":"` + me + `","x":"a` + "\xff" + `b"}`, unexpected(200)},
		{"a known field of another type", 200, []string{"application/json"}, `{"schema":"` + me + `","workspace_id":5}`, unexpected(200)},
		{"a known field that is not a UUID", 200, []string{"application/json"}, `{"schema":"` + me + `","workspace_id":"x"}`, unexpected(200)},
		{"a known object that is a string", 200, []string{"application/json"}, `{"schema":"` + me + `","principal":"x"}`, unexpected(200)},
		{"a time that is not RFC 3339", 200, []string{"application/json"}, `{"schema":"` + me + `","principal":{"created_at":"yesterday"}}`, unexpected(200)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"] = tt.contentType
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			d, err := newClient(t, p.url()).Me(testContext(t))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("Me: %v", err)
				}
				if string(d.Raw) != tt.body {
					t.Errorf("raw = %q, want %q", d.Raw, tt.body)
				}
				return
			}
			requireUnavailable(t, err, tt.want)
		})
	}
}

// serverDoc is a cohivela.error.v1 document as the server writes it.
func serverDoc(code, message, details string) string {
	return `{"schema":"cohivela.error.v1","error":{"code":"` + code + `","message":"` + message + `","details":` + details + `}}`
}

func TestTheServersErrorDocumentKeepsItsKindMessageAndDetails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		status      int
		code        string
		message     string
		details     string
		contentType string
		wantKind    errs.Kind
		wantDetail  map[string]string
	}{
		{"400 invalid", 400, "invalid", "httpapi.decodeJSON (field=body rule=malformed)", `{"field":"body","rule":"malformed"}`, "application/json; charset=utf-8", errs.Invalid, invalid("body", "malformed")},
		{"401 unauthenticated", 401, "unauthenticated", "authentication failed", `{}`, "application/json; charset=utf-8", errs.Unauthenticated, map[string]string{}},
		{"401 recent login required", 401, "unauthenticated", "recent login required", `{"rule":"recent_login_required"}`, "application/json", errs.Unauthenticated, rule("recent_login_required")},
		{"403 forbidden", 403, "forbidden", "decision.Decide (actor_kind=agent)", `{"actor_kind":"agent"}`, "application/json; charset=utf-8", errs.Forbidden, map[string]string{"actor_kind": "agent"}},
		{"404 not found", 404, "not_found", "task.Get", `{}`, "application/json; charset=utf-8", errs.NotFound, map[string]string{}},
		{"409 revision conflict", 409, "revision_conflict", "task.Transition (revision=4)", `{"revision":"4"}`, "application/json; charset=utf-8", errs.RevisionConflict, map[string]string{"revision": "4"}},
		{"409 idempotency conflict", 409, "idempotency_conflict", "idempotency.Do", `{}`, "application/json; charset=utf-8", errs.IdempotencyConflict, map[string]string{}},
		{"409 conflict", 409, "conflict", "tenancy.AddPrincipal (rule=handle_taken)", `{"rule":"handle_taken"}`, "application/json; charset=utf-8", errs.Conflict, rule("handle_taken")},
		{"429 rate limited", 429, "unavailable", "httpapi.limit (rule=rate_limited)", `{"rule":"rate_limited"}`, "application/json; charset=utf-8", errs.Unavailable, rule("rate_limited")},
		{"503 overloaded", 503, "unavailable", "httpapi.limit (rule=overloaded)", `{"rule":"overloaded"}`, "application/json; charset=utf-8", errs.Unavailable, rule("overloaded")},
		{"503 issuer unavailable", 503, "unavailable", "httpapi.authenticate (rule=issuer_unavailable)", `{"rule":"issuer_unavailable"}`, "application/json; charset=utf-8", errs.Unavailable, rule("issuer_unavailable")},
		{"503 without a rule", 503, "unavailable", "service unavailable", `{}`, "application/json; charset=utf-8", errs.Unavailable, map[string]string{}},
		{"details that are null", 400, "invalid", "x", `null`, "application/json", errs.Invalid, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
				reply(w, tt.status, tt.contentType, serverDoc(tt.code, tt.message, tt.details))
			})
			_, err := newClient(t, p.url()).Me(testContext(t))
			e := requireError(t, err, tt.wantKind, tt.wantDetail)
			if e.Op != "client.Me" {
				t.Errorf("op = %q, want client.Me", e.Op)
			}
			se, ok := errors.AsType[*client.ServerError](err)
			if !ok {
				t.Fatalf("no *client.ServerError in the chain of %v", err)
			}
			if se.Status != tt.status || se.Body.Code != tt.code || se.Body.Message != tt.message {
				t.Errorf("server error = %d %q %q, want %d %q %q", se.Status, se.Body.Code, se.Body.Message, tt.status, tt.code, tt.message)
			}
			if len(se.Body.Details) != len(tt.wantDetail) {
				t.Errorf("server details = %v, want %v", se.Body.Details, tt.wantDetail)
			}
			if p.hits.Load() != 1 {
				t.Errorf("requests = %d, want 1", p.hits.Load())
			}
		})
	}
}

func TestAServerErrorOf500IsInternalAndHasNoKind(t *testing.T) {
	t.Parallel()
	p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 500, "application/json; charset=utf-8", serverDoc("internal", "unexpected error", `{}`))
	})
	_, err := newClient(t, p.url()).Me(testContext(t))
	se, ok := errors.AsType[*client.ServerError](err)
	if !ok {
		t.Fatalf("error %v is not a *client.ServerError", err)
	}
	if se.Status != 500 || se.Body.Code != "internal" || se.Body.Message != "unexpected error" || se.Body.Details == nil || len(se.Body.Details) != 0 {
		t.Errorf("server error = %+v", se)
	}
	if kind := errs.KindOf(err); kind != "" {
		t.Errorf("kind = %q, want none: a 500 has no kind", kind)
	}
	if _, isKinded := errors.AsType[*errs.Error](err); isKinded {
		t.Errorf("a 500 is returned wrapped in an *errs.Error")
	}
}

func TestAnAnswerThatIsNotTheServersIsUnavailableWhateverItSays(t *testing.T) {
	t.Parallel()
	const html = "<html><body><h1>Authentication Required</h1></body></html>"
	const json = "application/json; charset=utf-8"
	good := serverDoc("invalid", "m", `{}`)
	tests := []struct {
		name        string
		status      int
		contentType []string
		body        string
	}{
		// A page of something in between: its status says nothing about the server.
		{"a proxy's 401 page", 401, []string{"text/html"}, html},
		{"a proxy's 403 page", 403, []string{"text/html"}, html},
		{"a proxy's 407 page", 407, []string{"text/html; charset=utf-8"}, html},
		{"a proxy's 502 page", 502, []string{"text/html"}, html},
		{"a proxy's 504 page", 504, []string{"text/html"}, html},
		{"a 500 page", 500, []string{"text/html"}, html},
		{"a 503 page", 503, []string{"text/plain"}, "upstream connect error"},
		{"a 400 page", 400, []string{"text/html"}, html},
		{"HTML under a JSON media type", 401, []string{json}, html},
		{"an empty 401", 401, nil, ``},
		{"an empty 502", 502, nil, ``},
		// An error document under a status the server does not use.
		{"a valid document under 502", 502, []string{json}, good},
		{"a valid document under 504", 504, []string{json}, good},
		{"a valid document under 407", 407, []string{json}, good},
		{"a valid document under 405", 405, []string{json}, good},
		{"a valid document under 413", 413, []string{json}, good},
		{"a valid document under 422", 422, []string{json}, good},
		{"a valid document under 418", 418, []string{json}, good},
		{"a valid document under 201", 201, []string{json}, good},
		// Redirects.
		{"301", 301, []string{"text/html"}, html},
		{"302", 302, []string{json}, good},
		{"303", 303, nil, ``},
		{"307", 307, []string{json}, good},
		{"308", 308, nil, ``},
		// A code the status does not use. Neither forbidden nor unauthenticated can be made by a page.
		{"401 that says forbidden", 401, []string{json}, serverDoc("forbidden", "m", `{}`)},
		{"401 that says invalid", 401, []string{json}, serverDoc("invalid", "m", `{}`)},
		{"401 that says internal", 401, []string{json}, serverDoc("internal", "m", `{}`)},
		{"403 that says unauthenticated", 403, []string{json}, serverDoc("unauthenticated", "m", `{}`)},
		{"403 that says not_found", 403, []string{json}, serverDoc("not_found", "m", `{}`)},
		{"404 that says forbidden", 404, []string{json}, serverDoc("forbidden", "m", `{}`)},
		{"400 that says not_found", 400, []string{json}, serverDoc("not_found", "m", `{}`)},
		{"400 that says internal", 400, []string{json}, serverDoc("internal", "m", `{}`)},
		{"409 that says invalid", 409, []string{json}, serverDoc("invalid", "m", `{}`)},
		{"409 that says unavailable", 409, []string{json}, serverDoc("unavailable", "m", `{}`)},
		{"429 that says invalid", 429, []string{json}, serverDoc("invalid", "m", `{}`)},
		{"429 that says internal", 429, []string{json}, serverDoc("internal", "m", `{}`)},
		{"503 that says internal", 503, []string{json}, serverDoc("internal", "m", `{}`)},
		{"503 that says forbidden", 503, []string{json}, serverDoc("forbidden", "m", `{}`)},
		{"500 that says invalid", 500, []string{json}, serverDoc("invalid", "m", `{}`)},
		{"500 that says unavailable", 500, []string{json}, serverDoc("unavailable", "m", `{}`)},
		{"500 that says forbidden", 500, []string{json}, serverDoc("forbidden", "m", `{}`)},
		// A code nobody knows.
		{"an unknown code", 400, []string{json}, serverDoc("teapot", "m", `{}`)},
		{"a code in capitals", 400, []string{json}, serverDoc("INVALID", "m", `{}`)},
		{"an empty code", 400, []string{json}, serverDoc("", "m", `{}`)},
		// A body that is not one cohivela.error.v1 document.
		{"another schema", 400, []string{json}, strings.Replace(good, "cohivela.error.v1", "cohivela.task.v1", 1)},
		{"no schema", 400, []string{json}, `{"error":{"code":"invalid","message":"m","details":{}}}`},
		{"no error member", 400, []string{json}, `{"schema":"cohivela.error.v1"}`},
		{"an error that is a string", 400, []string{json}, `{"schema":"cohivela.error.v1","error":"invalid"}`},
		{"a code that is a number", 400, []string{json}, `{"schema":"cohivela.error.v1","error":{"code":400,"message":"m","details":{}}}`},
		{"a message that is a number", 400, []string{json}, `{"schema":"cohivela.error.v1","error":{"code":"invalid","message":4,"details":{}}}`},
		{"details with a value that is not text", 400, []string{json}, serverDoc("invalid", "m", `{"rule":5}`)},
		{"details that are a list", 400, []string{json}, serverDoc("invalid", "m", `["x"]`)},
		{"a list", 400, []string{json}, `[` + good + `]`},
		{"two documents", 400, []string{json}, good + good},
		{"text after the document", 400, []string{json}, good + "x"},
		{"bytes that are not UTF-8", 400, []string{json}, serverDoc("invalid", "a\xffb", `{}`)},
		// The media type of the answer.
		{"a valid document as text", 400, []string{"text/plain"}, good},
		{"a valid document in another charset", 400, []string{"application/json; charset=latin1"}, good},
		{"a valid document without a media type", 400, nil, good},
		{"a valid document with two media types", 400, []string{json, json}, good},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Type"] = tt.contentType
				if tt.status >= 300 && tt.status < 400 {
					w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireUnavailable(t, err, unexpected(tt.status))
			if _, isServer := errors.AsType[*client.ServerError](err); isServer {
				t.Errorf("an answer that is not the server's carries a *client.ServerError")
			}
			if p.hits.Load() != 1 {
				t.Errorf("requests = %d, want 1", p.hits.Load())
			}
		})
	}
}

func TestARedirectIsNotFollowedAndTheCredentialGoesNowhereElse(t *testing.T) {
	t.Parallel()
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			secondAuthorization := make(chan string, 4)
			second := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				secondAuthorization <- r.Header.Get("Authorization")
				reply(w, 200, "application/json", `{"schema":"cohivela.task.v1"}`)
			})
			first := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", second.url()+"/v1/workspaces/acme/tasks/x?token=secret-in-location")
				w.WriteHeader(status)
			})
			c := newClient(t, first.url())
			ctx := testContext(t)

			// A read and a write: neither goes on to the other server, with its credential or without.
			_, err := c.GetTask(ctx, taskID)
			requireUnavailable(t, err, unexpected(status))
			requireNoText(t, err, "secret-in-location")
			requireNoText(t, err, second.url())
			_, err = c.CreateTask(ctx, "k", wireTask())
			requireUnavailable(t, err, unexpected(status))

			if n := second.hits.Load(); n != 0 {
				t.Errorf("the second server got %d requests, want none (it would have seen %q)", n, <-secondAuthorization)
			}
			if n := first.hits.Load(); n != 2 {
				t.Errorf("the first server got %d requests, want 2", n)
			}
		})
	}
}

func TestNoCookieIsKeptOrSent(t *testing.T) {
	t.Parallel()
	cookies := make(chan string, 4)
	p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
		cookies <- r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc", Path: "/"})
		reply(w, 200, "application/json", `{"schema":"cohivela.me.v1"}`)
	})
	c := newClient(t, p.url())
	for range 2 {
		if _, err := c.Me(testContext(t)); err != nil {
			t.Fatalf("Me: %v", err)
		}
	}
	for i := range 2 {
		if got := <-cookies; got != "" {
			t.Errorf("request %d carried Cookie %q, want none", i+1, got)
		}
	}
}

func TestNoRequestIsRepeatedAndRetryAfterIsNotRead(t *testing.T) {
	t.Parallel()
	t.Run("a request is not sent again after the server closed the connection", func(t *testing.T) {
		t.Parallel()
		// net/http repeats a request with an Idempotency-Key that it sent on a reused
		// connection which the server then closed. Here the second request is answered
		// by a closed connection: it is the last the server sees.
		var calls atomic.Int64
		p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 2 {
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			reply(w, 200, "application/json", `{"schema":"cohivela.done.v1"}`)
		})
		c := newClient(t, p.url())
		ctx := testContext(t)
		if _, err := c.AddTaskSubject(ctx, taskID, "k", subjectDoc()); err != nil {
			t.Fatalf("first AddTaskSubject: %v", err)
		}
		_, err := c.AddTaskSubject(ctx, taskID, "k", subjectDoc())
		requireUnavailable(t, err, rule("unreachable"))
		if n := p.hits.Load(); n != 2 {
			t.Errorf("the server saw %d requests, want 2: the second was repeated", n)
		}
	})
	t.Run("Retry-After is not waited for", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "3600")
			reply(w, 429, "application/json; charset=utf-8", serverDoc("unavailable", "httpapi.limit (rule=rate_limited)", `{"rule":"rate_limited"}`))
		})
		_, err := newClient(t, p.url()).Me(testContext(t))
		requireError(t, err, errs.Unavailable, rule("rate_limited"))
		if n := p.hits.Load(); n != 1 {
			t.Errorf("requests = %d, want 1", n)
		}
	})
}
