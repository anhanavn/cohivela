package client_test

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/adapter/client"
)

// roundTripperFunc is a transport that fails the way a test says, without the
// handshake that the client traces: it reaches the errors a custom transport can
// report, which the production transport's trace does not see.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func failing(err error) client.Config {
	return client.Config{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, err })}
}

func TestATransportErrorIsToldByItsTypeAndItsTextIsDropped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"a certificate that does not verify", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "tls"},
		{"a peer that does not speak TLS", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "tls"},
		{"an alert of the peer", tls.AlertError(42), "tls"},
		{"http to an https client", http.ErrSchemeMismatch, "tls"},
		{"a TLS error inside other errors", errors.Join(errors.New("dial"), &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), "tls"},
		{"any other error", errors.New("connection refused"), "unreachable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := failing(tt.err)
			cfg.ServerURL, cfg.Workspace, cfg.Credential = "https://cohivela.example", slug, canary
			c, err := client.New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.Me(testContext(t))
			requireUnavailable(t, err, rule(tt.want))
			// The error of the transport is not in the chain: it may name the URL, and with
			// a proxy hold the proxy's credentials.
			if errors.Is(err, tt.err) {
				t.Errorf("the transport's error %v is in the chain", tt.err)
			}
		})
	}
}

func TestTheTextOfATransportErrorNeverReachesTheError(t *testing.T) {
	t.Parallel()
	const proxyUser = "proxy-user-canary-5d0b"
	leaky := errors.New(`proxyconnect tcp: dial http://` + proxyUser + `:` + canary + `@proxy.example:3128 Bearer ` + canary)
	cfg := failing(leaky)
	cfg.ServerURL, cfg.Workspace, cfg.Credential = "https://cohivela.example", slug, canary
	c, err := client.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Me(testContext(t))
	requireUnavailable(t, err, rule("unreachable"))
	requireNoText(t, err, canary)
	requireNoText(t, err, proxyUser)
	requireNoText(t, err, "proxy.example")
}

// TestTheRulesHoldWhateverTheTransport sends a redirect through a custom transport:
// the transport changes how the connection is made and nothing else.
func TestTheRulesHoldWhateverTheTransport(t *testing.T) {
	t.Parallel()
	calls := 0
	cfg := client.Config{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: 302, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r,
			Header: http.Header{"Location": {"https://elsewhere.example/"}}, Body: http.NoBody,
		}, nil
	})}
	cfg.ServerURL, cfg.Workspace, cfg.Credential = "https://cohivela.example", slug, canary
	c, err := client.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Me(testContext(t))
	requireUnavailable(t, err, unexpected(302))
	if calls != 1 {
		t.Errorf("the transport was called %d times, want 1: the redirect was followed", calls)
	}
}

// TestAnAnswerWithAStatusTheServerDoesNotUseIsNeverReadAsABody pins a choice the
// design leaves open: a body over 64 KiB under a status that is not one of the
// server's (a proxy's 502, a 3xx) is unexpected_response, because the answer is not
// the server's and so has no body to measure; response_too_large is for the bodies of
// the answers of the table of 09 §9.4.
func TestAnAnswerWithAStatusTheServerDoesNotUseIsNeverReadAsABody(t *testing.T) {
	t.Parallel()
	body := serverDoc("invalid", strings.Repeat("a", 100<<10), `{}`)
	for _, status := range []int{301, 307, 407, 502, 504} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			p := newProbe(t, func(w http.ResponseWriter, _ *http.Request) {
				serveBody(w, status, "application/json", body, true)
			})
			_, err := newClient(t, p.url()).Me(testContext(t))
			requireUnavailable(t, err, unexpected(status))
		})
	}
}
