// Package client is the HTTP client of the Cohivela API (architecture/09-server-mode.md
// §9.4 and §9.6): one method per route, taking the request documents of
// adapter/wire and returning the response document with the server's bytes.
//
// It takes a credential as a value and knows no login: where the credential came
// from (an agent token or a person's ID token) is the caller's business, so MCP
// can use it without ever reading a stored login. It maps no flags: the CLI turns
// flags into request documents, and this package only encodes them (ADR-0019).
// It imports no domain module and not adapter/httpapi (GO-LAYOUT-13).
//
// Every failure is an *errs.Error. A body the server wrote as its own error
// document keeps the server's kind and details and carries a *ServerError; every
// other failure is "unavailable" with a rule of 09 §9.6 (unexpected_response,
// response_too_large, tls, unreachable, timeout, canceled), so a page written by
// something in between never becomes forbidden or unauthenticated. The text of a
// library error, a URL, a header or a body is never in an error: the credential
// cannot leak through one.
package client

import (
	"crypto/tls"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

const (
	// defaultTimeout is the time one request has in all, connecting and reading
	// the body included: longer than the server's own 30 seconds (09 §9.6).
	defaultTimeout = 45 * time.Second

	maxSuccessBody = 32 << 20 // 09 §9.6, Answers and errors
	maxErrorBody   = 64 << 10
	maxRequestBody = 1 << 20 // the server's limit (09 §9.4): refused here before it is sent
)

// Config says where the API is and who calls it.
type Config struct {
	// ServerURL is the server: https, or http on a loopback IP literal, with a
	// host and no user information, path, query or fragment (NormalizeServerURL).
	ServerURL string
	// Workspace is the slug of the workspace every route names. It is sent
	// percent-encoded, whatever bytes it holds.
	Workspace string
	// Credential is the bearer value: an agent token or an ID token. It is sent in
	// the Authorization header and nowhere else, and is in no error.
	Credential string
	// Transport replaces the production transport (TLS 1.2 or later against the
	// system's roots, the proxy of the environment) and is for tests only. The
	// client's other rules (no redirect, no cookie, the timeout, the limits) hold
	// whatever the transport.
	Transport http.RoundTripper
	// Timeout is the time one request has in all. Zero or less is 45 seconds.
	Timeout time.Duration
}

// String hides the credential from a verb of fmt.
func (Config) String() string { return "client.Config{credential redacted}" }

// GoString hides the credential from %#v.
func (Config) GoString() string { return "client.Config{credential redacted}" }

// Client calls the API of one workspace with one credential. It is safe for
// concurrent use and repeats no request.
type Client struct {
	base       string // https://host[:port], or http on a loopback IP literal, with no final slash
	workspace  string
	credential string
	http       *http.Client
	timeout    time.Duration
}

// String hides the credential from a verb of fmt.
func (*Client) String() string { return "client.Client{credential redacted}" }

// GoString hides the credential from %#v.
func (*Client) GoString() string { return "client.Client{credential redacted}" }

// Document is a response: the decoded document and the bytes the server sent. The
// CLI's --json writes Raw unchanged, so a field this client does not know passes
// through (09 §9.6).
type Document[T any] struct {
	Doc T
	Raw []byte
}

// New builds a client. It refuses, as errs.Invalid naming server_url, workspace or
// credential and a rule and never the value, a server URL that is not allowed, an
// empty workspace and a credential that is empty or cannot be a header value.
func New(cfg Config) (*Client, error) {
	const op = "client.New"
	base, err := NormalizeServerURL(cfg.ServerURL)
	if err != nil {
		return nil, err
	}
	if cfg.Workspace == "" {
		return nil, errs.InvalidField(op, "workspace", "required")
	}
	if cfg.Credential == "" {
		return nil, errs.InvalidField(op, "credential", "required")
	}
	for i := range len(cfg.Credential) {
		if c := cfg.Credential[i]; c < '!' || c > '~' { // visible ASCII: what a bearer token is, and safe in a header
			return nil, errs.InvalidField(op, "credential", "malformed")
		}
	}
	rt := cfg.Transport
	if rt == nil {
		rt = newTransport()
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		base:       base,
		workspace:  cfg.Workspace,
		credential: cfg.Credential,
		http: &http.Client{
			Transport: rt,
			// A 3xx is an answer the client does not understand, and its Location is
			// never requested: the credential goes to the configured server only.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			// No Jar: no cookie is kept or sent. No Timeout either: the context of
			// each request carries it, so a timeout is told from a cancel.
		},
		timeout: timeout,
	}, nil
}

// newTransport is the transport of a client in production (09 §9.6, Requests).
func newTransport() *http.Transport {
	return &http.Transport{
		// The standard proxy environment; a loopback address goes through no proxy,
		// as ProxyFromEnvironment documents.
		Proxy: http.ProxyFromEnvironment,
		// System roots (a nil RootCAs) and no way to skip the check. Setting a
		// TLSClientConfig also leaves HTTP/2 off, which this client does not need.
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		// One connection per request: net/http repeats a request that was sent on a
		// connection it reused when the server closed it, and one with an
		// Idempotency-Key counts as safe to repeat. No request is repeated here.
		DisableKeepAlives: true,
		// A body is read as the server wrote it and counted against its limit, with
		// no decompression in between.
		DisableCompression: true,
	}
}

// NormalizeServerURL returns the server URL as the client uses it: scheme and
// host without a final slash. The URL must be https, or http on a loopback IP
// literal (127.0.0.0/8 or ::1, not a name such as localhost), with a host, and
// without user information, path, query or fragment; one final "/" is dropped.
// Anything else is errs.Invalid naming server_url with rule malformed; the value
// is never echoed, and no library error is kept (url.Parse quotes its input).
func NormalizeServerURL(raw string) (string, error) {
	malformed := errs.InvalidField("client.NormalizeServerURL", "server_url", "malformed")
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || // url.Parse leaves no trace of an empty fragment
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.Host[len(u.Host)-1] == ':' {
		return "", malformed
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackLiteral(u.Hostname()) {
			return "", malformed
		}
	default:
		return "", malformed
	}
	return u.Scheme + "://" + u.Host, nil
}

// isLoopbackLiteral reports whether host is an IP literal in 127.0.0.0/8 or ::1.
// A name is not one, since it is resolved and may change; neither is an
// IPv4-mapped address or one with a zone.
func isLoopbackLiteral(host string) bool {
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback() && !a.Is4In6() && a.Zone() == ""
}
