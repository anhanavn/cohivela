package client_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// canary stands for the credential of every test: it is unique and synthetic
// (TEST-GEN-13), and TestNoErrorOrVerbShowsTheCredential looks for it.
const canary = "chv_canary7c41e9a2_not-a-real-secret"

const slug = "acme"

// testContext bounds the I/O of a test (TEST-GEN-09).
func testContext(t testing.TB) context.Context {
	t.Helper()
	return testContextFor(t, 10*time.Second)
}

func testContextFor(t testing.TB, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// probe is a plain-HTTP test server on a loopback IP literal that counts the
// requests it gets and gives each to handler.
type probe struct {
	srv  *httptest.Server
	hits atomic.Int64
}

func newProbe(t testing.TB, handler http.HandlerFunc) *probe {
	t.Helper()
	p := &probe{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *probe) url() string { return p.srv.URL }

// newClient builds a client of the workspace slug with the canary credential and
// the production transport, which reaches a loopback address over plain HTTP.
func newClient(t testing.TB, serverURL string, modify ...func(*client.Config)) *client.Client {
	t.Helper()
	cfg := client.Config{ServerURL: serverURL, Workspace: slug, Credential: canary, Timeout: 5 * time.Second}
	for _, m := range modify {
		m(&cfg)
	}
	c, err := client.New(cfg)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

// reply writes an answer with one Content-Type header, or none when contentType
// is empty.
func reply(w http.ResponseWriter, status int, contentType, body string) {
	if contentType == "" {
		w.Header()["Content-Type"] = nil // net/http would sniff one otherwise
	} else {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// ok answers 200 with a document that has only its schema.
func ok(schema string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, "application/json; charset=utf-8", `{"schema":"`+schema+`"}`)
	}
}

// requireError asserts the kind and the details of an error of the client, and
// returns it.
func requireError(t testing.TB, err error, kind errs.Kind, detail map[string]string) *errs.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s %v", kind, detail)
	}
	var e *errs.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %T has no *errs.Error in its chain", err)
	}
	if got := errs.KindOf(err); got != kind {
		t.Errorf("kind = %q, want %q", got, kind)
	}
	if !reflect.DeepEqual(e.Detail, detail) {
		t.Errorf("details = %v, want %v", e.Detail, detail)
	}
	return e
}

// requireUnavailable asserts the unavailable error of a rule.
func requireUnavailable(t testing.TB, err error, detail map[string]string) {
	t.Helper()
	requireError(t, err, errs.Unavailable, detail)
}

func invalid(field, rule string) map[string]string {
	return map[string]string{"field": field, "rule": rule}
}

func unexpected(status int) map[string]string {
	return map[string]string{"rule": "unexpected_response", "status": fmt.Sprint(status)}
}

func rule(r string) map[string]string { return map[string]string{"rule": r} }

// requireNoText asserts that none of the texts an error can show holds needle: its
// Error, every error of its chain, and the verbs of fmt.
func requireNoText(t testing.TB, err error, needle string) {
	t.Helper()
	texts := []string{fmt.Sprintf("%v|%+v|%#v|%s|%q", err, err, err, err, err)}
	for e := err; e != nil; e = errors.Unwrap(e) {
		texts = append(texts, e.Error())
		var se *errs.Error
		if errors.As(e, &se) {
			texts = append(texts, se.Message(), fmt.Sprint(se.Detail), se.Op)
		}
	}
	for _, text := range texts {
		if strings.Contains(text, needle) {
			t.Errorf("an error text shows %q: %q", needle, text)
		}
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

func cutQuery(s string) (before, after string, found bool) { return strings.Cut(s, "?") }

func wireTask() wire.CreateTaskRequest {
	return wire.CreateTaskRequest{Title: "t", Objective: "o", Owner: "a"}
}

func subjectDoc() wire.AddTaskSubjectRequest { return wire.AddTaskSubjectRequest{SubjectKey: "s"} }

func sprintf(format string, v any) string { return fmt.Sprintf(format, v) }

// startTLS starts a TLS test server whose certificate no system root vouches for,
// with the log of the failed handshakes of its clients turned off. A config, when
// given, replaces the server's TLS settings.
func startTLS(t testing.TB, handler http.Handler, config ...*tls.Config) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if len(config) > 0 {
		srv.TLS = config[0]
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}
