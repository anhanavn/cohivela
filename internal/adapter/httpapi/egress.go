package httpapi

import (
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/clock"
)

// The limits of the server's requests to the issuer (§9.3, "Requests to the
// issuer").
const (
	egressTimeout   = 10 * time.Second
	egressMaxBody   = 1 << 20 // 1 MiB
	jwksMinInterval = 60 * time.Second
)

// Reasons an outbound request is refused. They carry no URL: the text of an
// error from here may reach a log line one day, and a URL can hold a secret in
// its query. The http.Client that sends the request still wraps an error in a
// *url.Error whose text names the URL, so a caller never prints that text.
var (
	errEgressMethod   = errors.New("outbound request refused: only GET is allowed")
	errEgressScheme   = errors.New("outbound request refused: only https is allowed")
	errEgressHost     = errors.New("outbound request refused: host is not the issuer's or the JWKS host")
	errEgressJWKSRate = errors.New("outbound request refused: the JWKS was requested less than 60 seconds ago")
	errEgressTooLarge = errors.New("outbound response refused: body is larger than 1 MiB")
	errEgressRedirect = errors.New("outbound request refused: redirects are not followed")
	errEgressJWKSURL  = errors.New("jwks_uri is not an https URL with a host")
)

// egress is the http.RoundTripper behind every request the server makes to the
// identity provider (§9.3, §9.7; GO-SEC-04). It allows only GET over https to
// the issuer's host and, once allowJWKS has been called, the host of jwks_uri;
// it caps every response body at 1 MiB and lets the JWKS be requested once per
// 60 seconds. A refused request makes no network call. It never logs.
//
// Use it through newEgressClient, which adds the timeout and refuses
// redirects. Its methods are safe for concurrent use.
type egress struct {
	base       http.RoundTripper
	clock      clock.Clock
	issuerHost string // host:port of the issuer; "" refuses everything

	mu        sync.Mutex
	jwksHost  string // host:port of jwks_uri, "" until allowJWKS
	jwksPath  string
	jwksTried bool      // an attempt has been made
	jwksAt    time.Time // when the last attempt was allowed to start
}

// newEgress returns an egress to the host of issuer (an https URL). A nil base
// is a clone of http.DefaultTransport that requires TLS 1.2 or later. An
// issuer that is not an https URL with a host allows no request at all.
func newEgress(base http.RoundTripper, clk clock.Clock, issuer string) *egress {
	if base == nil {
		base = defaultEgressTransport()
	}
	e := &egress{base: base, clock: clk}
	if u, err := url.Parse(issuer); err == nil && u.Scheme == "https" {
		if host, ok := canonicalHost(u); ok {
			e.issuerHost = host
		}
	}
	return e
}

// newEgressClient is the client the OIDC verifier uses: it sends through rt (an
// egress, possibly inside a loggedEgress), times out after 10 seconds and
// follows no redirect.
func newEgressClient(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: rt,
		Timeout:   egressTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errEgressRedirect
		},
	}
}

// allowJWKS allows requests to the host of jwksURL, which must be an https URL
// with a host and no user information, and makes requests to its path (with
// any query) count against the JWKS rate limit. Calling it again replaces the
// URL but keeps the rate-limit state, so the bound stays one per process.
func (e *egress) allowJWKS(jwksURL string) error {
	u, err := url.Parse(jwksURL)
	if err != nil || u.Scheme != "https" {
		// err is dropped: a *url.Error repeats the URL, which is the provider's
		// to choose and may carry a query.
		return errEgressJWKSURL
	}
	host, ok := canonicalHost(u)
	if !ok {
		return errEgressJWKSURL
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jwksHost, e.jwksPath = host, requestPath(u)
	return nil
}

// RoundTrip implements http.RoundTripper.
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
	// The body is capped after any decompression the transport does, so a
	// small compressed body cannot expand past the cap.
	resp.Body = &cappedBody{rc: resp.Body}
	return resp, nil
}

// admit decides whether req may be sent. A request that is admitted to the
// JWKS URL takes this process's one JWKS slot of the minute, whatever the
// outcome; a refused request takes none.
func (e *egress) admit(req *http.Request) error {
	if m := req.Method; m != "" && m != http.MethodGet { // "" is GET for a client request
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
	isJWKSHost := e.jwksHost != "" && host == e.jwksHost
	if host != e.issuerHost && !isJWKSHost {
		return errEgressHost
	}
	if isJWKSHost && requestPath(u) == e.jwksPath {
		now := e.clock.Now()
		if e.jwksTried && now.Sub(e.jwksAt) < jwksMinInterval {
			return errEgressJWKSRate
		}
		e.jwksTried, e.jwksAt = true, now
	}
	return nil
}

// The words of the outbound log line (§9.7): what a request asked for and how
// the attempt ended.
const (
	targetDiscovery = "discovery" // the discovery document
	targetJWKS      = "jwks"      // the key set at jwks_uri
	outcomeOK       = "ok"        // the issuer answered 200
	outcomeStatus   = "status"    // the issuer answered with another status
	outcomeRefused  = "refused"   // the egress refused the request; nothing was sent
	outcomeError    = "error"     // the request was sent and no answer came
)

// loggedEgress logs one line per outbound attempt made through e: the target
// and the outcome, both fixed words. It never logs a URL, the text of an error
// (which for a request error repeats the URL), a header or a body, so a token
// or a query cannot reach the log through it (GO-LOG-02).
//
// The one exception to one line per attempt is a refused request for the key
// set: go-oidc asks again after every signature failure, so a flood of tokens
// with unknown key IDs would write a line each. At most one such line is
// written per jwksMinInterval, on the egress's clock; a request the limit
// refused was never sent, so the line is not lost information.
type loggedEgress struct {
	e   *egress
	log *slog.Logger

	mu            sync.Mutex // guards the two fields below
	refusedLogged bool       // a refused JWKS line has been written
	refusedAt     time.Time  // when the last one was written
}

// RoundTrip implements http.RoundTripper.
func (l *loggedEgress) RoundTrip(req *http.Request) (*http.Response, error) {
	target := l.e.target(req)
	resp, err := l.e.RoundTrip(req)
	outcome, level := outcomeOK, slog.LevelInfo
	switch {
	case isRefusal(err):
		outcome, level = outcomeRefused, slog.LevelWarn
		if target == targetJWKS && !l.refusedLineDue() {
			return resp, err
		}
	case err != nil:
		outcome, level = outcomeError, slog.LevelWarn
	case resp.StatusCode != http.StatusOK:
		outcome, level = outcomeStatus, slog.LevelWarn
	}
	l.log.LogAttrs(req.Context(), level, "issuer request", slog.String("target", target), slog.String("outcome", outcome))
	return resp, err
}

// refusedLineDue reports whether a refused JWKS line may be written now, and if
// so starts the window in which no other may.
func (l *loggedEgress) refusedLineDue() bool {
	now := l.e.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refusedLogged && now.Sub(l.refusedAt) < jwksMinInterval {
		return false
	}
	l.refusedLogged, l.refusedAt = true, now
	return true
}

// isRefusal reports whether err is one of the egress's own refusals, as opposed
// to a failure of the network.
func isRefusal(err error) bool {
	return errors.Is(err, errEgressMethod) || errors.Is(err, errEgressScheme) ||
		errors.Is(err, errEgressHost) || errors.Is(err, errEgressJWKSRate)
}

// target names what req asks for: the key set when it is the request for
// jwks_uri, the discovery document otherwise. Only these two are ever sent.
func (e *egress) target(req *http.Request) string {
	u := req.URL
	if u == nil {
		return targetDiscovery
	}
	host, ok := canonicalHost(u)
	if !ok {
		return targetDiscovery
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.jwksHost != "" && host == e.jwksHost && requestPath(u) == e.jwksPath {
		return targetJWKS
	}
	return targetDiscovery
}

// canonicalHost returns the lower-case host:port of u, with port 443 when it
// names none, so https://Issuer.example and https://issuer.example:443 are one
// host. It refuses an empty host and user information.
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

// requestPath is the path a client sends for u: an empty path is "/".
func requestPath(u *url.URL) string {
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

// defaultEgressTransport clones http.DefaultTransport (proxy from the
// environment, connection pooling, HTTP/2) and requires TLS 1.2 or later. The
// default transport itself is left alone.
func defaultEgressTransport() *http.Transport {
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

// cappedBody fails a read that would go past egressMaxBody bytes. It never
// returns more than the cap.
type cappedBody struct {
	rc io.ReadCloser
	n  int64 // bytes read from rc so far
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.n > egressMaxBody {
		return 0, errEgressTooLarge
	}
	// Read at most one byte past the cap: seeing it proves the body is larger.
	if room := egressMaxBody + 1 - b.n; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.rc.Read(p)
	b.n += int64(n)
	if b.n > egressMaxBody {
		return n - 1, errEgressTooLarge
	}
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }
