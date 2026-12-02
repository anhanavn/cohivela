package login

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// roundTripFunc is a transport written as a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// countingBase is a transport that answers every request with resp and counts
// the requests it receives and the idle-connection closes.
type countingBase struct {
	calls  atomic.Int32
	closes atomic.Int32
	resp   func() *http.Response
}

func (b *countingBase) RoundTrip(*http.Request) (*http.Response, error) {
	b.calls.Add(1)
	return b.resp(), nil
}

func (b *countingBase) CloseIdleConnections() { b.closes.Add(1) }

func answer(status int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body), ContentLength: -1}
}

func okBase(body string) *countingBase {
	return &countingBase{resp: func() *http.Response { return answer(200, strings.NewReader(body)) }}
}

func TestEgressAllowsOnlyGetAndPostOverHTTPSToTheHostsItWasGiven(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		url    string
		want   error // nil: the request is sent
	}{
		{"a GET of the issuer", "GET", "https://issuer.example/x", nil},
		{"a POST to the issuer", "POST", "https://issuer.example/token", nil},
		{"the host in upper case", "GET", "https://ISSUER.Example/x", nil},
		{"the default port written out", "GET", "https://issuer.example:443/x", nil},
		{"another port", "GET", "https://issuer.example:8443/x", errEgressHost},
		{"http", "GET", "http://issuer.example/x", errEgressScheme},
		{"another host", "GET", "https://other.example/x", errEgressHost},
		{"a subdomain", "GET", "https://a.issuer.example/x", errEgressHost},
		{"user information", "GET", "https://user@issuer.example/x", errEgressHost},
		{"a PUT", "PUT", "https://issuer.example/x", errEgressMethod},
		{"a DELETE", "DELETE", "https://issuer.example/x", errEgressMethod},
		{"a HEAD", "HEAD", "https://issuer.example/x", errEgressMethod},
		{"the token host before it is allowed", "POST", "https://tokens.example/token", errEgressHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := okBase("{}")
			e := newEgress(base, "https://issuer.example")
			req, err := http.NewRequestWithContext(t.Context(), tt.method, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := e.RoundTrip(req)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("RoundTrip = %v, want %v", err, tt.want)
			}
			if tt.want != nil {
				if base.calls.Load() != 0 {
					t.Error("a refused request reached the network")
				}
				return
			}
			_ = resp.Body.Close()
			if base.calls.Load() != 1 {
				t.Errorf("the transport was called %d times, want 1", base.calls.Load())
			}
		})
	}
}

func TestEgressAllowsTheHostsOfAnHTTPSEndpointOnly(t *testing.T) {
	t.Parallel()
	base := okBase("{}")
	e := newEgress(base, "https://issuer.example")
	for _, ignored := range []string{"http://plain.example/token", "not a url", "https:///x", "https://user@userinfo.example/", "", "/token", "ftp://ftp.example/"} {
		e.allow(ignored)
	}
	for _, host := range []string{"plain.example", "userinfo.example", "ftp.example"} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", "https://"+host+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RoundTrip(req); !errors.Is(err, errEgressHost) {
			t.Errorf("RoundTrip to %s = %v, want errEgressHost: only the host of an https endpoint is allowed", host, err)
		}
	}
	e.allow("https://Tokens.example:9443/token")
	req, err := http.NewRequestWithContext(t.Context(), "POST", "https://tokens.example:9443/other", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip to an allowed host = %v, want an answer", err)
	}
	_ = resp.Body.Close()
}

func TestEgressReadsAtMostOneMebibyteOfAnAnswer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		resp func() *http.Response
		want error
	}{
		{"an empty body", func() *http.Response { return answer(200, strings.NewReader("")) }, nil},
		{"exactly 1 MiB", func() *http.Response { return answer(200, strings.NewReader(strings.Repeat("a", maxAnswerBytes))) }, nil},
		{"1 MiB and a byte", func() *http.Response { return answer(200, strings.NewReader(strings.Repeat("a", maxAnswerBytes+1))) }, errAnswerTooLarge},
		{"a length that says more", func() *http.Response {
			r := answer(200, errReader{})
			r.ContentLength = maxAnswerBytes + 1
			return r
		}, errAnswerTooLarge},
		{"an error status with a long body", func() *http.Response { return answer(500, strings.NewReader(strings.Repeat("a", 2*maxAnswerBytes))) }, errAnswerTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEgress(&countingBase{resp: tt.resp}, "https://issuer.example")
			resp, err := newClient(e, time.Second).Get("https://issuer.example/x")
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("Get = %v, want %v", err, tt.want)
			}
			if err != nil {
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || len(body) != len(strings.Repeat("a", len(body))) {
				t.Errorf("reading the answer = %v", err)
			}
			if resp.ContentLength != int64(len(body)) {
				t.Errorf("ContentLength = %d, want %d", resp.ContentLength, len(body))
			}
		})
	}
}

// errReader fails if it is read: a length that is already too large must not be read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("the body was read") }

func TestEgressHandsOnTheStatusAndTheBodyOfAnAnswer(t *testing.T) {
	t.Parallel()
	base := &countingBase{resp: func() *http.Response { return answer(503, strings.NewReader(`{"error":"x"}`)) }}
	resp, err := newClient(newEgress(base, "https://issuer.example"), time.Second).Get("https://issuer.example/x")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 || string(body) != `{"error":"x"}` {
		t.Errorf("answer = %d %q, want 503 and the body", resp.StatusCode, body)
	}
}

func TestEgressEndsAnAnswerThatTakesLongerThanTheTimeout(t *testing.T) {
	t.Parallel()
	slow := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return answer(200, ctxReader{ctx: req.Context()}), nil
	})
	_, err := newClient(newEgress(slow, "https://issuer.example"), 50*time.Millisecond).Get("https://issuer.example/x")
	if err == nil {
		t.Fatal("Get = nil, want the timeout to end a body that never arrives")
	}
}

// ctxReader is a body that never arrives: it returns when the request ends.
type ctxReader struct{ ctx context.Context }

func (r ctxReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func TestNewClientFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	base := &countingBase{resp: func() *http.Response {
		r := answer(302, strings.NewReader(""))
		r.Header.Set("Location", "https://issuer.example/elsewhere")
		return r
	}}
	_, err := newClient(newEgress(base, "https://issuer.example"), time.Second).Get("https://issuer.example/x")
	if !errors.Is(err, errEgressRedirect) {
		t.Errorf("Get = %v, want errEgressRedirect", err)
	}
	if base.calls.Load() != 1 {
		t.Errorf("the transport was called %d times, want 1: the redirect is not followed", base.calls.Load())
	}
}

func TestTokenAnswersAcceptOnlyAJSONObjectWithStatus200(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"an object", 200, `{"access_token":"a"}`, true},
		{"an empty object", 200, `{}`, true},
		{"an object with white space around it", 200, " \n{\"a\":1} \n", true},
		{"an array", 200, `[]`, false},
		{"null", 200, `null`, false},
		{"a string", 200, `"x"`, false},
		{"a number", 200, `42`, false},
		{"an object followed by text", 200, `{} x`, false},
		{"an empty body", 200, ``, false},
		{"a form", 200, `access_token=a&id_token=b`, false},
		{"an object with status 201", 201, `{"a":1}`, false},
		{"an object with status 204", 204, `{}`, false},
		{"an error status keeps its body whatever it is", 400, `not json`, true},
		{"a 500 keeps its body", 500, `<html>`, true},
		{"a redirect is left to the client", 302, ``, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := &countingBase{resp: func() *http.Response { return answer(tt.status, strings.NewReader(tt.body)) }}
			ta := tokenAnswers{rt: newEgress(base, "https://issuer.example")}
			req, err := http.NewRequestWithContext(t.Context(), "POST", "https://issuer.example/token", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := ta.RoundTrip(req)
			if !tt.ok {
				if !errors.Is(err, errAnswerUnusable) {
					t.Fatalf("RoundTrip = %v, want errAnswerUnusable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RoundTrip = %v, want the answer", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tt.status || string(body) != tt.body {
				t.Errorf("answer = %d %q, want %d %q unchanged", resp.StatusCode, body, tt.status, tt.body)
			}
		})
	}
}

func TestEgressAndTokenAnswersCloseTheIdleConnectionsBelow(t *testing.T) {
	t.Parallel()
	base := okBase("{}")
	e := newEgress(base, "https://issuer.example")
	e.CloseIdleConnections()
	tokenAnswers{rt: e}.CloseIdleConnections()
	newClient(tokenAnswers{rt: e}, time.Second).CloseIdleConnections()
	if base.closes.Load() != 3 {
		t.Errorf("idle connections were closed %d times, want 3: every layer passes the call on", base.closes.Load())
	}
	e = newEgress(roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil }), "https://issuer.example")
	e.CloseIdleConnections() // a transport that has none to close is not an error
}

func TestDefaultTransportRequiresTLS12AndKeepsTheProxyEnvironment(t *testing.T) {
	t.Parallel()
	tr := defaultTransport()
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Error("the transport does not require TLS 1.2 or later")
	}
	if tr.TLSClientConfig != nil && (tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.RootCAs != nil) {
		t.Error("the transport skips verification or replaces the system's roots")
	}
	if tr.Proxy == nil {
		t.Error("the transport ignores the proxy environment")
	}
	if d, ok := http.DefaultTransport.(*http.Transport); ok && d.TLSClientConfig != nil && d.TLSClientConfig.MinVersion == tls.VersionTLS12 && d == tr {
		t.Error("the default transport was changed")
	}
}
