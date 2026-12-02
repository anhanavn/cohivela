package login

// The requests the login makes to the issuer (09 §9.3, Requests to the issuer;
// §9.6, Login; ADR-0019): https only, to the hosts the discovery document names,
// no redirect, at most 1 MiB of answer and 10 seconds each.

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// requestTimeout bounds every request to the issuer.
	requestTimeout = 10 * time.Second
	// maxAnswerBytes is the longest answer the login reads from the issuer.
	maxAnswerBytes = 1 << 20
)

// Reasons a request or an answer is refused. They carry no URL, token or body:
// the text of an error from a request is a *url.Error that names the URL, so a
// caller never keeps or prints it (GO-SEC-01, GO-ERR-06).
var (
	errEgressMethod   = errors.New("outbound request refused: only GET and POST are allowed")
	errEgressScheme   = errors.New("outbound request refused: only https is allowed")
	errEgressHost     = errors.New("outbound request refused: host is not one the login may contact")
	errEgressRedirect = errors.New("outbound request refused: redirects are not followed")
	errAnswerTooLarge = errors.New("outbound response refused: body is larger than 1 MiB")
	errAnswerStatus   = errors.New("outbound response refused: status is not 200")
	errAnswerUnusable = errors.New("token endpoint answer refused: status 200 and a JSON object are required")
	errBuildRequest   = errors.New("outbound request cannot be built")
)

// egress is the http.RoundTripper behind every request of a login. It allows
// only GET and POST over https to the hosts given to newEgress and allow, and it
// reads the whole answer, at most 1 MiB, before it returns: the libraries the
// login uses read only the first 1 MiB of a body and never report a longer
// one (09 §9.6, Login, step 5), so the limit has to be enforced here. A refused
// request makes no network call. It never logs.
type egress struct {
	base http.RoundTripper

	mu    sync.Mutex
	hosts map[string]bool // lower-case host:port, with 443 when none is given
}

// newEgress returns an egress that allows the host of issuer (an https URL).
func newEgress(base http.RoundTripper, issuer string) *egress {
	e := &egress{base: base, hosts: make(map[string]bool)}
	e.allow(issuer)
	return e
}

// allow adds the host of rawURL, which must be an https URL with a host; any
// other value allows nothing.
func (e *egress) allow(rawURL string) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" {
		return
	}
	host, ok := canonicalHost(u)
	if !ok {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hosts[host] = true
}

// canonicalHost returns the lower-case host:port of u, with port 443 when it
// names none. It refuses an empty host and user information.
func canonicalHost(u *url.URL) (string, bool) {
	hostname := u.Hostname()
	if hostname == "" || u.User != nil {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(hostname), port), true
}

// admit decides whether req may be sent.
func (e *egress) admit(req *http.Request) error {
	if m := req.Method; m != "" && m != http.MethodGet && m != http.MethodPost { // "" is GET for a client request
		return errEgressMethod
	}
	u := req.URL
	if u == nil || u.Scheme != "https" {
		return errEgressScheme
	}
	host, ok := canonicalHost(u)
	if !ok {
		return errEgressHost
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.hosts[host] {
		return errEgressHost
	}
	return nil
}

// RoundTrip implements http.RoundTripper. Reading the answer inside it, and
// returning an error when it is too large, goes against the letter of the
// contract (an error is for "no response") and is what makes the limit hold for
// a client that reads only part of a body.
func (e *egress) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := e.admit(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper closes the body on every path
		}
		return nil, err
	}
	resp, err := e.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxAnswerBytes {
		return nil, errAnswerTooLarge
	}
	// One byte more than the limit proves that the answer is longer.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxAnswerBytes {
		return nil, errAnswerTooLarge
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

// CloseIdleConnections closes the idle connections of the transport below,
// so that nothing of a finished login keeps a goroutine.
func (e *egress) CloseIdleConnections() { closeIdle(e.base) }

func closeIdle(rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// newClient is the client of a login: it sends through rt, times out after d
// and follows no redirect.
func newClient(rt http.RoundTripper, d time.Duration) *http.Client {
	return &http.Client{
		Transport: rt,
		Timeout:   d,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errEgressRedirect
		},
	}
}

// tokenAnswers is the transport of the token endpoint, above an egress that has
// already read the answer: an answer with a success status is usable only as
// status 200 with a JSON object (09 §9.6, Login, step 5). Without it the
// library would take a form-encoded body and any other 2xx status.
type tokenAnswers struct{ rt http.RoundTripper }

func (t tokenAnswers) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp, nil // an OAuth error or a failure: the caller tells them apart
	}
	body, err := io.ReadAll(resp.Body) // already bounded by the egress below
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var members map[string]json.RawMessage
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &members) != nil || members == nil {
		return nil, errAnswerUnusable
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func (t tokenAnswers) CloseIdleConnections() { closeIdle(t.rt) }

// defaultTransport is the transport of a real login: the standard environment's
// proxy, the system's root certificates and TLS 1.2 as the minimum. The default
// transport itself is left alone.
func defaultTransport() *http.Transport {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	if d, ok := http.DefaultTransport.(*http.Transport); ok {
		t = d.Clone()
	}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	t.TLSClientConfig.MinVersion = tls.VersionTLS12
	return t
}
