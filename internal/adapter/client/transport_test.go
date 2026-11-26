package client_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// paddedDoc is a JSON object of exactly size bytes: the schema and one text of padding.
func paddedDoc(t testing.TB, head, tail string, size int) string {
	t.Helper()
	pad := size - len(head) - len(tail)
	if pad < 0 {
		t.Fatalf("a document of %d bytes cannot hold %q and %q", size, head, tail)
	}
	return head + strings.Repeat("a", pad) + tail
}

// serveBody writes body in one piece with a Content-Length, or in chunks that end
// with the handler and have none.
func serveBody(w http.ResponseWriter, status int, contentType, body string, chunked bool) {
	w.Header().Set("Content-Type", contentType)
	if !chunked {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(status)
	const chunk = 1 << 20
	for len(body) > 0 {
		n := min(chunk, len(body))
		_, _ = w.Write([]byte(body[:n]))
		body = body[n:]
		if chunked {
			w.(http.Flusher).Flush()
		}
	}
}

// TestBodiesAreLimitedAtTheBoundary runs one by one: its bodies are 32 MiB.
func TestBodiesAreLimitedAtTheBoundary(t *testing.T) {
	const (
		successLimit = 32 << 20
		errorLimit   = 64 << 10
		successHead  = `{"schema":"cohivela.done.v1","pad":"`
		errorHead    = `{"schema":"cohivela.error.v1","error":{"code":"invalid","details":{},"message":"`
	)
	const successTail = `"}`
	const errorTail = `"}}`
	json := "application/json; charset=utf-8"
	for _, chunked := range []bool{false, true} {
		mode := map[bool]string{false: "with a Content-Length", true: "chunked"}[chunked]
		t.Run("a success of exactly 32 MiB is read "+mode, func(t *testing.T) {
			body := paddedDoc(t, successHead, successTail, successLimit)
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) { serveBody(w, 200, json, body, chunked) })
			c := newClient(t, p.url(), func(cfg *client.Config) { cfg.Timeout = 30 * time.Second })
			d, err := c.AddTaskSubject(testContextFor(t, 30*time.Second), taskID, "k", subjectDoc())
			if err != nil {
				t.Fatalf("AddTaskSubject: %v", err)
			}
			if len(d.Raw) != successLimit || d.Doc.Schema != "cohivela.done.v1" {
				t.Errorf("raw = %d bytes, schema %q; want %d bytes and cohivela.done.v1", len(d.Raw), d.Doc.Schema, successLimit)
			}
		})
		t.Run("a success of 32 MiB and a byte is too large "+mode, func(t *testing.T) {
			body := paddedDoc(t, successHead, successTail, successLimit+1)
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) { serveBody(w, 200, json, body, chunked) })
			c := newClient(t, p.url(), func(cfg *client.Config) { cfg.Timeout = 30 * time.Second })
			_, err := c.AddTaskSubject(testContextFor(t, 30*time.Second), taskID, "k", subjectDoc())
			requireUnavailable(t, err, map[string]string{"rule": "response_too_large", "status": "200"})
		})
		t.Run("an error of exactly 64 KiB is the servers "+mode, func(t *testing.T) {
			body := paddedDoc(t, errorHead, errorTail, errorLimit)
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) { serveBody(w, 400, json, body, chunked) })
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireError(t, err, errs.Invalid, map[string]string{})
			if se, ok := errors.AsType[*client.ServerError](err); !ok || len(se.Body.Message) != errorLimit-len(errorHead)-len(errorTail) {
				t.Errorf("the server's message was not kept whole: %v", ok)
			}
		})
		t.Run("an error of 64 KiB and a byte is too large "+mode, func(t *testing.T) {
			body := paddedDoc(t, errorHead, errorTail, errorLimit+1)
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) { serveBody(w, 400, json, body, chunked) })
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireUnavailable(t, err, map[string]string{"rule": "response_too_large", "status": "400"})
		})
		t.Run("a 500 over 64 KiB is too large "+mode, func(t *testing.T) {
			body := paddedDoc(t, errorHead, errorTail, errorLimit+1)
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) { serveBody(w, 500, json, body, chunked) })
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireUnavailable(t, err, map[string]string{"rule": "response_too_large", "status": "500"})
		})
	}
}

func TestAPageThatIsNotJSONIsNotReadWhateverItsSize(t *testing.T) {
	t.Parallel()
	page := strings.Repeat("x", 1<<20)
	for _, status := range []int{200, 502} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
				serveBody(w, status, "text/html", page, true)
			})
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireUnavailable(t, err, unexpected(status))
		})
	}
}

func TestASlowServerEndsWithTheTimeout(t *testing.T) {
	t.Parallel()
	const short = 150 * time.Millisecond
	withTimeout := func(cfg *client.Config) { cfg.Timeout = short }

	t.Run("a server that never answers", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, "http://"+postgrestest.SilentAddr(t), withTimeout)
		start := time.Now() // only to check that the call was bounded by the timeout and not by the test's deadline
		_, err := c.Me(testContext(t))
		requireUnavailable(t, err, rule("timeout"))
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("the call took %s, want about %s", d, short)
		}
	})
	t.Run("a server that stops in the middle of its body", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"schema":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done() // until the client gives up and closes the connection
		})
		_, err := newClient(t, p.url(), withTimeout).Me(testContext(t))
		requireUnavailable(t, err, rule("timeout"))
	})
	t.Run("a server that stops in the middle of an error body", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"schema":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		_, err := newClient(t, p.url(), withTimeout).Me(testContext(t))
		requireUnavailable(t, err, rule("timeout"))
	})
	t.Run("a deadline of the callers context is a timeout too", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, "http://"+postgrestest.SilentAddr(t)) // the 5 seconds of newClient are longer
		ctx, cancel := context.WithTimeout(testContext(t), short)
		defer cancel()
		_, err := c.Me(ctx)
		requireUnavailable(t, err, rule("timeout"))
	})
}

func TestACancelEndsTheRequestAsCanceled(t *testing.T) {
	t.Parallel()
	t.Run("before the request", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, ok("cohivela.me.v1"))
		ctx, cancel := context.WithCancel(testContext(t))
		cancel()
		_, err := newClient(t, p.url()).Me(ctx)
		requireUnavailable(t, err, rule("canceled"))
		if p.hits.Load() != 0 {
			t.Errorf("requests = %d, want none", p.hits.Load())
		}
	})
	t.Run("while the server holds the answer", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testContext(t))
		defer cancel()
		p := newProbe(t, func(_ http.ResponseWriter, r *http.Request) {
			cancel() // the person pressed Ctrl-C while the request was on the server
			<-r.Context().Done()
		})
		_, err := newClient(t, p.url()).Me(ctx)
		requireUnavailable(t, err, rule("canceled"))
	})
	t.Run("while the body is read", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testContext(t))
		defer cancel()
		p := newProbe(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"schema":`))
			w.(http.Flusher).Flush()
			cancel()
			<-r.Context().Done()
		})
		_, err := newClient(t, p.url()).Me(ctx)
		requireUnavailable(t, err, rule("canceled"))
	})
}

func TestATLSFailureIsTLS(t *testing.T) {
	t.Parallel()
	t.Run("a certificate that no root vouches for", func(t *testing.T) {
		t.Parallel()
		srv := startTLS(t, ok("cohivela.me.v1"))
		// The production transport trusts the system's roots, not the test server's certificate.
		_, err := newClient(t, srv.URL).Me(testContext(t))
		requireUnavailable(t, err, rule("tls"))
	})
	t.Run("a server that speaks TLS 1.1 at most", func(t *testing.T) {
		t.Parallel()
		srv := startTLS(t, ok("cohivela.me.v1"), &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11})
		_, err := newClient(t, srv.URL).Me(testContext(t))
		requireUnavailable(t, err, rule("tls"))
	})
	t.Run("plain HTTP on a port addressed over https", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, ok("cohivela.me.v1"))
		_, err := newClient(t, "https://"+strings.TrimPrefix(p.url(), "http://")).Me(testContext(t))
		requireUnavailable(t, err, rule("tls"))
		if p.hits.Load() != 0 {
			t.Errorf("the server saw %d requests, want none", p.hits.Load())
		}
	})
	t.Run("a handshake that never ends is a timeout, not a TLS failure", func(t *testing.T) {
		t.Parallel()
		c := newClient(t, "https://"+postgrestest.SilentAddr(t), func(cfg *client.Config) { cfg.Timeout = 150 * time.Millisecond })
		_, err := c.Me(testContext(t))
		requireUnavailable(t, err, rule("timeout"))
	})
	t.Run("a certificate the transport trusts works", func(t *testing.T) {
		t.Parallel()
		srv := startTLS(t, ok("cohivela.me.v1"))
		c := newClient(t, srv.URL, func(cfg *client.Config) { cfg.Transport = srv.Client().Transport })
		if _, err := c.Me(testContext(t)); err != nil {
			t.Fatalf("Me over TLS: %v", err)
		}
	})
}

func TestNoConnectionIsUnreachable(t *testing.T) {
	t.Parallel()
	t.Run("a port nothing listens on over http", func(t *testing.T) {
		t.Parallel()
		_, err := newClient(t, "http://"+postgrestest.ClosedAddr(t)).Me(testContext(t))
		requireUnavailable(t, err, rule("unreachable"))
	})
	t.Run("a port nothing listens on over https", func(t *testing.T) {
		t.Parallel()
		_, err := newClient(t, "https://"+postgrestest.ClosedAddr(t)).Me(testContext(t))
		requireUnavailable(t, err, rule("unreachable"))
	})
	t.Run("a name that does not resolve", func(t *testing.T) {
		t.Parallel()
		// .invalid never resolves (RFC 2606), so no network is needed to fail.
		_, err := newClient(t, "https://cohivela.invalid").Me(testContext(t))
		requireUnavailable(t, err, rule("unreachable"))
	})
	t.Run("a connection closed without an answer", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		})
		_, err := newClient(t, p.url()).Me(testContext(t))
		requireUnavailable(t, err, rule("unreachable"))
		if p.hits.Load() != 1 {
			t.Errorf("requests = %d, want 1", p.hits.Load())
		}
	})
	t.Run("a connection closed in the middle of the body", func(t *testing.T) {
		t.Parallel()
		p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"schema":`))
			w.(http.Flusher).Flush()
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		})
		_, err := newClient(t, p.url()).Me(testContext(t))
		requireUnavailable(t, err, rule("unreachable"))
	})
}

// TestNoErrorOrVerbShowsTheCredential sends the canary credential through every
// failure path, against a server that echoes everything it gets, and looks for it in
// every text an error and the client can show (TEST-NEG-07).
func TestNoErrorOrVerbShowsTheCredential(t *testing.T) {
	t.Parallel()
	echo := func(status int, contentType string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get("Authorization")
			w.Header().Set("X-Echo", token)
			w.Header().Set("Location", "http://127.0.0.1:1/?t="+token)
			reply(w, status, contentType, `<html>`+token+` `+r.RequestURI+`</html>`)
		}
	}
	tests := []struct {
		name string
		call func(t *testing.T) error
	}{
		{"a page that echoes the credential", func(t *testing.T) error {
			_, err := newClient(t, newProbe(t, echo(502, "text/html")).url()).Me(testContext(t))
			return err
		}},
		{"a 401 page that echoes the credential", func(t *testing.T) error {
			_, err := newClient(t, newProbe(t, echo(401, "application/json")).url()).Me(testContext(t))
			return err
		}},
		{"a success that echoes the credential", func(t *testing.T) error {
			_, err := newClient(t, newProbe(t, echo(200, "application/json")).url()).Me(testContext(t))
			return err
		}},
		{"a redirect that echoes the credential in its Location", func(t *testing.T) error {
			_, err := newClient(t, newProbe(t, echo(307, "text/html")).url()).Me(testContext(t))
			return err
		}},
		{"a certificate no root vouches for", func(t *testing.T) error {
			srv := startTLS(t, echo(200, "application/json"))
			_, err := newClient(t, srv.URL).Me(testContext(t))
			return err
		}},
		{"no connection", func(t *testing.T) error {
			_, err := newClient(t, "http://"+postgrestest.ClosedAddr(t)).Me(testContext(t))
			return err
		}},
		{"a timeout", func(t *testing.T) error {
			c := newClient(t, "http://"+postgrestest.SilentAddr(t), func(cfg *client.Config) { cfg.Timeout = 100 * time.Millisecond })
			_, err := c.Me(testContext(t))
			return err
		}},
		{"a cancel", func(t *testing.T) error {
			ctx, cancel := context.WithCancel(testContext(t))
			cancel()
			_, err := newClient(t, "http://"+postgrestest.ClosedAddr(t)).Me(ctx)
			return err
		}},
		{"an input refused before sending", func(t *testing.T) error {
			_, err := newClient(t, "http://"+postgrestest.ClosedAddr(t)).AddTaskSubject(testContext(t), taskID, " ", subjectDoc())
			return err
		}},
		{"a server URL that holds the credential", func(t *testing.T) error {
			_, err := client.New(client.Config{ServerURL: "https://user:" + canary + "@host.example/" + canary, Workspace: slug, Credential: canary})
			return err
		}},
		{"a server URL that holds the credential as its host", func(t *testing.T) error {
			_, err := client.New(client.Config{ServerURL: "http://" + canary + ".example", Workspace: slug, Credential: canary})
			return err
		}},
		{"a credential that cannot be a header value", func(t *testing.T) error {
			_, err := client.New(client.Config{ServerURL: "https://host.example", Workspace: slug, Credential: canary + "\r\nX: y"})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.call(t)
			if err == nil && strings.Contains(tt.name, "success") {
				return // the success of a document that is not the route's is checked below
			}
			if err == nil {
				t.Fatalf("no error")
			}
			requireNoText(t, err, canary)
			requireNoText(t, err, "Bearer")
		})
	}
	t.Run("the verbs of fmt on the client and its settings", func(t *testing.T) {
		t.Parallel()
		cfg := client.Config{ServerURL: "https://host.example", Workspace: slug, Credential: canary}
		c, err := client.New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, v := range []any{c, cfg, &cfg} {
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
				if text := sprintf(verb, v); strings.Contains(text, canary) {
					t.Errorf("%s of %T shows the credential: %q", verb, v, text)
				}
			}
		}
	})
}

func TestAnErrorOfTheClientNamesItsOperation(t *testing.T) {
	t.Parallel()
	_, err := newClient(t, "http://"+postgrestest.ClosedAddr(t)).ListTokens(testContext(t))
	if e := requireError(t, err, errs.Unavailable, rule("unreachable")); e.Op != "client.ListTokens" {
		t.Errorf("op = %q, want client.ListTokens", e.Op)
	}
}
