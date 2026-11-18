package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

const (
	egressTestIssuer = "https://issuer.example.com"
	egressCallBound  = 5 * time.Second
	// egressCanary is put in the query of every refused URL, to prove that an
	// error never repeats a query string.
	egressCanary = "canary-8f3a1c"
)

// fakeBase records the requests that reach it and answers each with "ok".
type fakeBase struct {
	mu    sync.Mutex
	calls []string
}

func (b *fakeBase) RoundTrip(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	b.calls = append(b.calls, req.URL.String())
	b.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    req,
	}, nil
}

func (b *fakeBase) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

// hostRouter sends each request to the transport registered for its host.
type hostRouter map[string]http.RoundTripper

func (r hostRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	rt, ok := r[req.URL.Host]
	if !ok {
		return nil, errors.New("test router: no route to host")
	}
	return rt.RoundTrip(req)
}

func newRequest(t testing.TB, method, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, target, nil)
	if err != nil {
		t.Fatalf("new request %s: %v", target, err)
	}
	return req
}

// egressGet sends a GET with a deadline. status is 0 when the request itself
// failed; err can also be a failure to read the whole body.
func egressGet(c *http.Client, target string) (status int, body []byte, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), egressCallBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func mustGet(t testing.TB, c *http.Client, target string) []byte {
	t.Helper()
	status, body, err := egressGet(c, target)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s = %d, %v, want 200", target, status, err)
	}
	return body
}

// issuerEgress is an egress to a fake issuer, on a clock the test moves, with
// the issuer's JWKS URL allowed.
type issuerEgress struct {
	iss    *httpapitest.Issuer
	clk    *manualClock
	egress *egress
	client *http.Client
}

func newIssuerEgress(t testing.TB) issuerEgress {
	t.Helper()
	iss := httpapitest.NewIssuer(t)
	clk := newManualClock()
	e := newEgress(iss.Transport(), clk, iss.URL())
	if err := e.allowJWKS(iss.URL() + httpapitest.JWKSPath); err != nil {
		t.Fatalf("allowJWKS: %v", err)
	}
	return issuerEgress{iss: iss, clk: clk, egress: e, client: newEgressClient(e)}
}

func (f issuerEgress) discoveryURL() string { return f.iss.URL() + httpapitest.DiscoveryPath }
func (f issuerEgress) jwksURL() string      { return f.iss.URL() + httpapitest.JWKSPath }

func TestEgressFetchesTheDiscoveryDocument(t *testing.T) {
	t.Parallel()
	f := newIssuerEgress(t)
	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(mustGet(t, f.client, f.discoveryURL()), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Issuer != f.iss.URL() || doc.JWKSURI != f.jwksURL() {
		t.Errorf("document = %+v, want the issuer %q and its JWKS URL", doc, f.iss.URL())
	}
}

func TestEgressRefusesWithoutANetworkCall(t *testing.T) {
	t.Parallel()
	query := "?token=" + egressCanary
	tests := []struct {
		name   string
		method string
		target string
		want   error
	}{
		{"plain http to the issuer's host", http.MethodGet, "http://issuer.example.com/.well-known/openid-configuration" + query, errEgressScheme},
		{"plain http to another host", http.MethodGet, "http://other.example.com/" + query, errEgressScheme},
		{"scheme other than http and https", http.MethodGet, "ftp://issuer.example.com/x" + query, errEgressScheme},
		{"POST to the issuer", http.MethodPost, egressTestIssuer + "/x" + query, errEgressMethod},
		{"PUT to the issuer", http.MethodPut, egressTestIssuer + "/x" + query, errEgressMethod},
		{"DELETE to the issuer", http.MethodDelete, egressTestIssuer + "/x" + query, errEgressMethod},
		{"HEAD to the issuer", http.MethodHead, egressTestIssuer + "/x" + query, errEgressMethod},
		{"another host", http.MethodGet, "https://other.example.com/x" + query, errEgressHost},
		{"the issuer's host on another port", http.MethodGet, "https://issuer.example.com:8443/x" + query, errEgressHost},
		{"a host that starts with the issuer's", http.MethodGet, "https://issuer.example.com.evil.test/x" + query, errEgressHost},
		{"a host that ends with the issuer's", http.MethodGet, "https://not-issuer.example.com/x" + query, errEgressHost},
		{"user information on the issuer's host", http.MethodGet, "https://user:pass@issuer.example.com/x" + query, errEgressHost},
		{"no host", http.MethodGet, "https:///x" + query, errEgressHost},
		{"the JWKS host before allowJWKS", http.MethodGet, "https://keys.example.net/jwks" + query, errEgressHost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := &fakeBase{}
			e := newEgress(base, newManualClock(), egressTestIssuer)
			resp, err := e.RoundTrip(newRequest(t, tt.method, tt.target))
			if resp != nil {
				resp.Body.Close()
				t.Error("a refused request got a response")
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if base.count() != 0 {
				t.Errorf("%d requests reached the network, want 0", base.count())
			}
			if text := err.Error(); strings.Contains(text, egressCanary) || strings.Contains(text, "pass") {
				t.Errorf("error text %q repeats part of the URL", text)
			}
		})
	}
}

func TestEgressAllowsOnlyTheIssuerHostAndTheJWKSHost(t *testing.T) {
	t.Parallel()
	base := &fakeBase{}
	e := newEgress(base, newManualClock(), "https://Issuer.Example.com")
	allowed := func(req *http.Request) bool {
		t.Helper()
		resp, err := e.RoundTrip(req)
		if err != nil {
			if !errors.Is(err, errEgressHost) && !errors.Is(err, errEgressJWKSRate) {
				t.Errorf("%s %s: unexpected error %v", req.Method, req.URL.Redacted(), err)
			}
			return false
		}
		resp.Body.Close()
		return true
	}
	get := func(target string) bool { return allowed(newRequest(t, http.MethodGet, target)) }

	for _, target := range []string{
		"https://issuer.example.com/.well-known/openid-configuration",
		"https://ISSUER.EXAMPLE.COM/x",
		"https://issuer.example.com:443/x",
		"https://issuer.example.com",
	} {
		if !get(target) {
			t.Errorf("GET %s refused, want allowed: it is the issuer's host", target)
		}
	}
	// An empty method means GET for a client request.
	noMethod := newRequest(t, http.MethodGet, "https://issuer.example.com/x")
	noMethod.Method = ""
	if !allowed(noMethod) {
		t.Error("a request with no method refused, want it treated as GET")
	}

	if err := e.allowJWKS("https://Keys.Example.net:8443/certs?v=1"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"https://keys.example.net:8443/certs",
		"https://keys.example.net:8443/other", // the host is allowed, only the JWKS path is limited
		"https://issuer.example.com/x",
	} {
		if !get(target) {
			t.Errorf("GET %s refused, want allowed", target)
		}
	}
	for _, target := range []string{
		"https://keys.example.net/certs",       // port 443, not 8443
		"https://keys.example.net:9443/certs",  // another port
		"https://evil.keys.example.net:8443/x", // a subdomain is another host
		"https://example.net:8443/x",
	} {
		if get(target) {
			t.Errorf("GET %s allowed, want refused: not the issuer's or the JWKS host exactly", target)
		}
	}
}

func TestEgressTreatsTheIssuerAndJWKSOnOneHostAlike(t *testing.T) {
	t.Parallel()
	base := &fakeBase{}
	clk := newManualClock()
	e := newEgress(base, clk, egressTestIssuer)
	if err := e.allowJWKS(egressTestIssuer + "/keys"); err != nil {
		t.Fatal(err)
	}
	send := func(path string) error {
		resp, err := e.RoundTrip(newRequest(t, http.MethodGet, egressTestIssuer+path))
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	for range 3 {
		if err := send("/.well-known/openid-configuration"); err != nil {
			t.Fatalf("discovery on the JWKS host: %v", err)
		}
	}
	if err := send("/keys"); err != nil {
		t.Fatalf("first JWKS request: %v", err)
	}
	if err := send("/keys"); !errors.Is(err, errEgressJWKSRate) {
		t.Errorf("second JWKS request = %v, want %v", err, errEgressJWKSRate)
	}
	if err := send("/keys?cache=bust"); !errors.Is(err, errEgressJWKSRate) {
		t.Errorf("JWKS request with another query = %v, want %v: a query must not get around the limit", err, errEgressJWKSRate)
	}
	if got := base.count(); got != 4 {
		t.Errorf("%d requests reached the network, want 4 (3 discovery, 1 JWKS)", got)
	}
}

func TestEgressTreatsAnEmptyPathAsSlashForTheJWKSLimit(t *testing.T) {
	t.Parallel()
	base := &fakeBase{}
	e := newEgress(base, newManualClock(), egressTestIssuer)
	if err := e.allowJWKS("https://keys.example.net"); err != nil {
		t.Fatal(err)
	}
	// An http.Client sends "/" for an empty path, so both spellings are the JWKS.
	resp, err := e.RoundTrip(newRequest(t, http.MethodGet, "https://keys.example.net/"))
	if err != nil {
		t.Fatalf("first JWKS request: %v", err)
	}
	resp.Body.Close()
	if _, err := e.RoundTrip(newRequest(t, http.MethodGet, "https://keys.example.net")); !errors.Is(err, errEgressJWKSRate) {
		t.Errorf("second JWKS request, spelled with an empty path = %v, want %v", err, errEgressJWKSRate)
	}
}

func TestEgressClientRefusesWithoutReachingTheIssuer(t *testing.T) {
	t.Parallel()
	f := newIssuerEgress(t)
	other := httpapitest.NewIssuer(t)
	// The other issuer is the "other host": it listens on another port.
	e := newEgress(hostRouter{
		strings.TrimPrefix(f.iss.URL(), "https://"): f.iss.Transport(),
		strings.TrimPrefix(other.URL(), "https://"): other.Transport(),
	}, f.clk, f.iss.URL())
	client := newEgressClient(e)

	_, err := client.Post(f.discoveryURL(), "text/plain", strings.NewReader("x"))
	if !errors.Is(err, errEgressMethod) {
		t.Errorf("POST error = %v, want %v", err, errEgressMethod)
	}
	_, _, err = egressGet(client, "http://"+strings.TrimPrefix(f.discoveryURL(), "https://"))
	if !errors.Is(err, errEgressScheme) {
		t.Errorf("http error = %v, want %v", err, errEgressScheme)
	}
	_, _, err = egressGet(client, other.URL()+httpapitest.DiscoveryPath)
	if !errors.Is(err, errEgressHost) {
		t.Errorf("other host error = %v, want %v", err, errEgressHost)
	}
	if f.iss.DiscoveryHits() != 0 || other.DiscoveryHits() != 0 {
		t.Errorf("hits = %d and %d, want 0 and 0: nothing may reach an issuer", f.iss.DiscoveryHits(), other.DiscoveryHits())
	}

	// The JWKS host is allowed only once discovery has named it.
	_, _, err = egressGet(client, other.URL()+httpapitest.JWKSPath)
	if !errors.Is(err, errEgressHost) || other.JWKSHits() != 0 {
		t.Fatalf("JWKS host before allowJWKS: error %v, hits %d, want %v and 0", err, other.JWKSHits(), errEgressHost)
	}
	if err := e.allowJWKS(other.URL() + httpapitest.JWKSPath); err != nil {
		t.Fatal(err)
	}
	mustGet(t, client, other.URL()+httpapitest.JWKSPath)
	if other.JWKSHits() != 1 {
		t.Errorf("JWKS hits = %d after allowJWKS, want 1", other.JWKSHits())
	}
}

func TestEgressClientRefusesEveryRedirect(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			f := newIssuerEgress(t)
			// The target is the issuer's own JWKS: allowed and reachable, so a
			// client that followed the redirect would succeed.
			f.iss.Override(httpapitest.DiscoveryPath, http.RedirectHandler(f.jwksURL(), code))
			status, _, err := egressGet(f.client, f.discoveryURL())
			if !errors.Is(err, errEgressRedirect) {
				t.Errorf("GET = %d, %v, want the error %v", status, err, errEgressRedirect)
			}
			if f.iss.DiscoveryHits() != 1 || f.iss.JWKSHits() != 0 {
				t.Errorf("hits = discovery %d, jwks %d, want 1 and 0: the redirect must not be followed", f.iss.DiscoveryHits(), f.iss.JWKSHits())
			}
		})
	}
}

func TestEgressClientHasATenSecondTimeoutAndRefusesRedirects(t *testing.T) {
	t.Parallel()
	e := newEgress(&fakeBase{}, newManualClock(), egressTestIssuer)
	c := newEgressClient(e)
	if c.Timeout != 10*time.Second {
		t.Errorf("client timeout = %v, want 10s", c.Timeout)
	}
	if c.Transport != http.RoundTripper(e) {
		t.Error("client does not send through the egress")
	}
	if c.CheckRedirect == nil {
		t.Fatal("client has no CheckRedirect, so it would follow redirects")
	}
	if err := c.CheckRedirect(nil, nil); !errors.Is(err, errEgressRedirect) {
		t.Errorf("CheckRedirect = %v, want %v", err, errEgressRedirect)
	}
}

func TestEgressCapsTheResponseBodyAtOneMiB(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"a body of 1 MiB minus a byte is read", mib - 1, false},
		{"a body of exactly 1 MiB is read", mib, false},
		{"a body of 1 MiB plus a byte fails", mib + 1, true},
		{"a body of 3 MiB fails", 3 * mib, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newIssuerEgress(t)
			payload := bytes.Repeat([]byte("a"), tt.size)
			f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(payload)
			}))
			status, body, err := egressGet(f.client, f.discoveryURL())
			if status != http.StatusOK {
				t.Fatalf("status = %d (%v), want 200: the failure belongs to reading the body", status, err)
			}
			if tt.wantErr {
				if !errors.Is(err, errEgressTooLarge) {
					t.Errorf("read error = %v, want %v", err, errEgressTooLarge)
				}
				if len(body) > mib {
					t.Errorf("read %d bytes, want at most %d", len(body), mib)
				}
				return
			}
			if err != nil || len(body) != tt.size {
				t.Errorf("read %d bytes, error %v, want %d bytes and no error", len(body), err, tt.size)
			}
		})
	}
}

// closeSpy is a reader that records whether it was closed.
type closeSpy struct {
	io.Reader
	closed bool
}

func (c *closeSpy) Close() error { c.closed = true; return nil }

func TestCappedBodyReadsUpToTheCapWhateverTheReadSizes(t *testing.T) {
	t.Parallel()
	const limit = egressMaxBody
	readers := []struct {
		name string
		wrap func(io.Reader) io.Reader
	}{
		{"plain reader", func(r io.Reader) io.Reader { return r }},
		{"one byte at a time", iotest.OneByteReader},
		{"data and EOF together", iotest.DataErrReader},
	}
	sizes := []struct {
		name string
		size int
	}{
		{"empty", 0},
		{"one byte", 1},
		{"the cap minus one", limit - 1},
		{"the cap", limit},
		{"the cap plus one", limit + 1},
		{"the cap plus two", limit + 2},
	}
	for _, r := range readers {
		for _, sz := range sizes {
			t.Run(r.name+", "+sz.name, func(t *testing.T) {
				t.Parallel()
				src := &closeSpy{Reader: r.wrap(bytes.NewReader(bytes.Repeat([]byte("b"), sz.size)))}
				body := &cappedBody{rc: src}
				got, err := io.ReadAll(body)
				if sz.size > limit {
					if !errors.Is(err, errEgressTooLarge) {
						t.Errorf("error = %v, want %v", err, errEgressTooLarge)
					}
					if len(got) != limit {
						t.Errorf("delivered %d bytes, want exactly the cap %d", len(got), limit)
					}
					if _, err := body.Read(make([]byte, 8)); !errors.Is(err, errEgressTooLarge) {
						t.Errorf("read after the failure = %v, want %v again", err, errEgressTooLarge)
					}
				} else if err != nil || len(got) != sz.size {
					t.Errorf("delivered %d bytes with error %v, want %d bytes and no error", len(got), err, sz.size)
				}
				if err := body.Close(); err != nil || !src.closed {
					t.Errorf("Close = %v, closed = %v, want the source closed", err, src.closed)
				}
			})
		}
	}
}

func TestEgressRequestsTheJWKSOncePerMinute(t *testing.T) {
	t.Parallel()
	f := newIssuerEgress(t)
	tests := []struct {
		name    string
		advance time.Duration // since the previous step
		want    bool          // whether the request reaches the issuer
	}{
		{"the first request goes out", 0, true},
		{"a request at once is refused", 0, false},
		{"a request after 30 seconds is refused", 30 * time.Second, false},
		{"a request just under 60 seconds after the first is refused", 29*time.Second + 999*time.Millisecond, false},
		{"a request at 60 seconds goes out", time.Millisecond, true},
		{"a request 59 seconds after that is refused, the window restarted", 59 * time.Second, false},
		{"a request 61 seconds after it goes out", 2 * time.Second, true},
	}
	hits := 0
	for _, tt := range tests {
		f.clk.advance(tt.advance)
		status, _, err := egressGet(f.client, f.jwksURL())
		if tt.want {
			hits++
			if err != nil || status != http.StatusOK {
				t.Fatalf("%s: GET = %d, %v, want 200", tt.name, status, err)
			}
		} else if !errors.Is(err, errEgressJWKSRate) {
			t.Fatalf("%s: GET = %d, %v, want the error %v", tt.name, status, err, errEgressJWKSRate)
		}
		if got := f.iss.JWKSHits(); got != hits {
			t.Fatalf("%s: the issuer saw %d JWKS requests, want %d", tt.name, got, hits)
		}
	}
}

func TestEgressCountsAFailedJWKSAttempt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"an error status", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}},
		{"a connection the issuer drops", func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newIssuerEgress(t)
			f.iss.Override(httpapitest.JWKSPath, tt.handler)
			if _, _, err := egressGet(f.client, f.jwksURL()); errors.Is(err, errEgressJWKSRate) {
				t.Fatalf("the first attempt was refused: %v", err)
			}
			f.iss.Override(httpapitest.JWKSPath, nil) // the issuer is healthy again
			f.clk.advance(59 * time.Second)
			if _, _, err := egressGet(f.client, f.jwksURL()); !errors.Is(err, errEgressJWKSRate) {
				t.Errorf("retry after 59 seconds = %v, want %v: the failed attempt counts", err, errEgressJWKSRate)
			}
			if f.iss.JWKSHits() != 1 {
				t.Errorf("the issuer saw %d JWKS requests, want 1", f.iss.JWKSHits())
			}
			f.clk.advance(time.Second)
			mustGet(t, f.client, f.jwksURL())
			if f.iss.JWKSHits() != 2 {
				t.Errorf("the issuer saw %d JWKS requests after 60 seconds, want 2", f.iss.JWKSHits())
			}
		})
	}
}

func TestEgressDoesNotLimitDiscoveryOrSpendTheJWKSSlotOnOtherRequests(t *testing.T) {
	t.Parallel()
	f := newIssuerEgress(t)
	for range 5 {
		mustGet(t, f.client, f.discoveryURL())
	}
	if f.iss.DiscoveryHits() != 5 {
		t.Errorf("discovery hits = %d, want 5: discovery is not limited here", f.iss.DiscoveryHits())
	}
	// Refused requests take no slot.
	if _, err := f.client.Post(f.jwksURL(), "text/plain", strings.NewReader("x")); !errors.Is(err, errEgressMethod) {
		t.Errorf("POST to the JWKS = %v, want %v", err, errEgressMethod)
	}
	if _, _, err := egressGet(f.client, "http://"+strings.TrimPrefix(f.jwksURL(), "https://")); !errors.Is(err, errEgressScheme) {
		t.Errorf("http request to the JWKS = %v, want %v", err, errEgressScheme)
	}
	mustGet(t, f.client, f.jwksURL())
	if f.iss.JWKSHits() != 1 {
		t.Errorf("JWKS hits = %d, want 1", f.iss.JWKSHits())
	}
}

func TestEgressLetsOneConcurrentJWKSRequestThrough(t *testing.T) {
	t.Parallel()
	f := newIssuerEgress(t)
	const callers = 16
	var (
		wg       sync.WaitGroup
		start    = make(chan struct{})
		mu       sync.Mutex
		ok, rate int
	)
	for range callers {
		wg.Go(func() {
			<-start
			_, _, err := egressGet(f.client, f.jwksURL())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, errEgressJWKSRate):
				rate++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if ok != 1 || rate != callers-1 || f.iss.JWKSHits() != 1 {
		t.Errorf("%d requests succeeded, %d were limited, the issuer saw %d; want 1, %d and 1", ok, rate, f.iss.JWKSHits(), callers-1)
	}
}

func TestAllowJWKSRejectsAnUnusableURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		target string
	}{
		{"http", "http://keys.example.net/jwks?token=" + egressCanary},
		{"empty", ""},
		{"no scheme", "keys.example.net/jwks?token=" + egressCanary},
		{"relative path", "/jwks?token=" + egressCanary},
		{"no host", "https:///jwks?token=" + egressCanary},
		{"user information", "https://user:pass@keys.example.net/jwks?token=" + egressCanary},
		{"unparsable", "https://[::1/jwks?token=" + egressCanary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base := &fakeBase{}
			e := newEgress(base, newManualClock(), egressTestIssuer)
			err := e.allowJWKS(tt.target)
			if !errors.Is(err, errEgressJWKSURL) {
				t.Fatalf("allowJWKS error = %v, want %v", err, errEgressJWKSURL)
			}
			if text := err.Error(); strings.Contains(text, egressCanary) || strings.Contains(text, "pass") {
				t.Errorf("error text %q repeats part of the URL", text)
			}
			resp, err := e.RoundTrip(newRequest(t, http.MethodGet, "https://keys.example.net/jwks"))
			if err == nil {
				resp.Body.Close()
			}
			if !errors.Is(err, errEgressHost) || base.count() != 0 {
				t.Errorf("after a rejected URL the JWKS host: error %v, %d calls, want %v and 0", err, base.count(), errEgressHost)
			}
		})
	}
}

func TestAllowJWKSKeepsTheRateLimitWhenCalledAgain(t *testing.T) {
	t.Parallel()
	base := &fakeBase{}
	e := newEgress(base, newManualClock(), egressTestIssuer)
	const jwks = "https://keys.example.net/jwks"
	if err := e.allowJWKS(jwks); err != nil {
		t.Fatal(err)
	}
	send := func() error {
		resp, err := e.RoundTrip(newRequest(t, http.MethodGet, jwks))
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := send(); err != nil {
		t.Fatal(err)
	}
	if err := e.allowJWKS(jwks); err != nil {
		t.Fatal(err)
	}
	if err := send(); !errors.Is(err, errEgressJWKSRate) {
		t.Errorf("request after a second allowJWKS = %v, want %v: the process-wide bound must hold", err, errEgressJWKSRate)
	}
}

func TestEgressClosesTheRequestBodyWhenItRefuses(t *testing.T) {
	t.Parallel()
	body := &closeSpy{Reader: strings.NewReader("x")}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, egressTestIssuer+"/x", body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newEgress(&fakeBase{}, newManualClock(), egressTestIssuer).RoundTrip(req); !errors.Is(err, errEgressMethod) {
		t.Fatalf("error = %v, want %v", err, errEgressMethod)
	}
	if !body.closed {
		t.Error("a refused request's body was left open, which a RoundTripper must not do")
	}
}

func TestEgressWithNoIssuerHostRefusesEverything(t *testing.T) {
	t.Parallel()
	for _, issuer := range []string{"", "not a url", "http://issuer.example.com", "https://", "https://user@issuer.example.com"} {
		base := &fakeBase{}
		e := newEgress(base, newManualClock(), issuer)
		resp, err := e.RoundTrip(newRequest(t, http.MethodGet, egressTestIssuer+"/x"))
		if err == nil {
			resp.Body.Close()
		}
		if !errors.Is(err, errEgressHost) || base.count() != 0 {
			t.Errorf("issuer %q: error %v, %d calls, want %v and 0", issuer, err, base.count(), errEgressHost)
		}
	}
}

func TestNewEgressWithNoBaseClonesTheDefaultTransportWithTLS12(t *testing.T) {
	t.Parallel()
	e := newEgress(nil, newManualClock(), egressTestIssuer)
	tr, ok := e.base.(*http.Transport)
	if !ok {
		t.Fatalf("base is %T, want *http.Transport", e.base)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("TLSClientConfig = %+v, want MinVersion TLS 1.2", tr.TLSClientConfig)
	}
	if def, ok := http.DefaultTransport.(*http.Transport); ok && (tr == def || tr.TLSClientConfig == def.TLSClientConfig) {
		t.Error("the base is the default transport or shares its TLS config, want a clone")
	}
}

func TestLoggedEgressLogsOneLinePerAttemptWithItsTargetAndOutcomeOnly(t *testing.T) {
	t.Parallel()
	const (
		discoveryURL = egressTestIssuer + discoveryPath + "?q=" + egressCanary
		jwksURL      = egressTestIssuer + "/keys"
	)
	answer := func(code int) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
		})
	}
	broken := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp " + req.URL.Host + req.URL.Path + ": " + egressCanary)
	})
	tests := []struct {
		name        string
		base        http.RoundTripper
		method, url string
		target      string
		outcome     string
		level       string
		wantSent    int // requests that reach the network
	}{
		{"the discovery document is served", answer(200), http.MethodGet, discoveryURL, "discovery", "ok", "INFO", 1},
		{"the discovery document is answered with another status", answer(503), http.MethodGet, discoveryURL, "discovery", "status", "WARN", 1},
		{"the discovery request cannot be sent", broken, http.MethodGet, discoveryURL, "discovery", "error", "WARN", 1},
		{"the key set is served", answer(200), http.MethodGet, jwksURL, "jwks", "ok", "INFO", 1},
		{"the key set is answered with another status", answer(404), http.MethodGet, jwksURL, "jwks", "status", "WARN", 1},
		{"a host that is not the issuer's is refused", answer(200), http.MethodGet, "https://other.example.com/x?q=" + egressCanary, "discovery", "refused", "WARN", 0},
		{"plain http is refused", answer(200), http.MethodGet, "http://issuer.example.com/x?q=" + egressCanary, "discovery", "refused", "WARN", 0},
		{"a method other than GET is refused", answer(200), http.MethodPost, discoveryURL, "discovery", "refused", "WARN", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var sent atomic.Int32
			base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				sent.Add(1)
				return tt.base.RoundTrip(req)
			})
			e := newEgress(base, newManualClock(), egressTestIssuer)
			if err := e.allowJWKS(jwksURL); err != nil {
				t.Fatal(err)
			}
			logs := &syncBuffer{}
			client := newEgressClient(&loggedEgress{e: e, log: slog.New(slog.NewJSONHandler(logs, nil))})
			ctx, cancel := context.WithTimeout(t.Context(), egressCallBound)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, tt.method, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			lines := logs.lines(t)
			if len(lines) != 1 {
				t.Fatalf("log has %d lines, want one per attempt:\n%s", len(lines), logs)
			}
			line := lines[0]
			if line["target"] != tt.target || line["outcome"] != tt.outcome || line["level"] != tt.level || line["msg"] != "issuer request" ||
				!slices.Equal(slices.Sorted(maps.Keys(line)), []string{"level", "msg", "outcome", "target", "time"}) {
				t.Errorf("log line = %v, want %s/%s at %s and no other field", line, tt.target, tt.outcome, tt.level)
			}
			for _, leaked := range []string{egressCanary, "issuer.example.com", "other.example.com", "/keys", "dial tcp"} {
				if strings.Contains(logs.String(), leaked) {
					t.Errorf("log holds %q:\n%s", leaked, logs)
				}
			}
			if got := int(sent.Load()); got != tt.wantSent {
				t.Errorf("requests that reached the network = %d, want %d", got, tt.wantSent)
			}
		})
	}
}

// outcomeLines is the target and outcome of each log line, as "target/outcome".
func outcomeLines(t *testing.T, logs *syncBuffer) []string {
	t.Helper()
	var out []string
	for _, line := range logs.lines(t) {
		out = append(out, line["target"].(string)+"/"+line["outcome"].(string))
	}
	return out
}

// go-oidc asks for the key set again after every signature failure, and the
// egress refuses all but one request a minute: the log must not get a line for
// each of them.
func TestLoggedEgressWritesOneRefusedKeySetLinePerWindow(t *testing.T) {
	t.Parallel()
	clk := newManualClock()
	const jwksURL = egressTestIssuer + "/keys"
	e := newEgress(&fakeBase{}, clk, egressTestIssuer)
	if err := e.allowJWKS(jwksURL); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	client := newEgressClient(&loggedEgress{e: e, log: slog.New(slog.NewJSONHandler(logs, nil))})
	get := func() error { _, _, err := egressGet(client, jwksURL); return err }
	refused := func(n int) {
		t.Helper()
		for range n {
			if err := get(); !errors.Is(err, errEgressJWKSRate) {
				t.Fatalf("request = %v, want %v", err, errEgressJWKSRate)
			}
		}
	}

	if err := get(); err != nil {
		t.Fatalf("first request: %v", err)
	}
	refused(100)
	if got, want := outcomeLines(t, logs), []string{"jwks/ok", "jwks/refused"}; !slices.Equal(got, want) {
		t.Fatalf("after 100 refused requests in one window, log = %v, want %v", got, want)
	}

	clk.advance(jwksMinInterval - time.Millisecond)
	refused(1)
	if got := len(outcomeLines(t, logs)); got != 2 {
		t.Errorf("a refusal 59.999 s after the first refused line wrote a line: log has %d lines, want 2", got)
	}

	clk.advance(time.Millisecond) // 60 s: the gate reopens, and so does the log's window
	if err := get(); err != nil {
		t.Fatalf("request after the gate reopened: %v", err)
	}
	refused(1)
	refused(100)
	if got, want := outcomeLines(t, logs), []string{"jwks/ok", "jwks/refused", "jwks/ok", "jwks/refused"}; !slices.Equal(got, want) {
		t.Errorf("after the window, log = %v, want %v: the ok line is never held back and a refusal logs again once", got, want)
	}
}

// Only a refused key set request is held back. Every other attempt keeps its line.
func TestLoggedEgressLogsEveryOtherAttempt(t *testing.T) {
	t.Parallel()
	const (
		discoveryURL = egressTestIssuer + discoveryPath
		jwksURL      = egressTestIssuer + "/keys"
		attempts     = 5
	)
	answer := func(code int) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
		})
	}
	broken := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })
	tests := []struct {
		name    string
		base    http.RoundTripper
		url     string
		gap     time.Duration // between attempts; the key set is limited to one a minute
		outcome string
		target  string
	}{
		{"served discovery documents", answer(200), discoveryURL, 0, "ok", "discovery"},
		{"discovery documents answered with another status", answer(503), discoveryURL, 0, "status", "discovery"},
		{"discovery requests that cannot be sent", broken, discoveryURL, 0, "error", "discovery"},
		{"discovery requests to a host that is not allowed", answer(200), "https://other.example.com/x", 0, "refused", "discovery"},
		{"key sets served a minute apart", answer(200), jwksURL, jwksMinInterval, "ok", "jwks"},
		{"key sets answered with another status a minute apart", answer(404), jwksURL, jwksMinInterval, "status", "jwks"},
		{"key set requests that cannot be sent, a minute apart", broken, jwksURL, jwksMinInterval, "error", "jwks"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			clk := newManualClock()
			e := newEgress(tt.base, clk, egressTestIssuer)
			if err := e.allowJWKS(jwksURL); err != nil {
				t.Fatal(err)
			}
			logs := &syncBuffer{}
			client := newEgressClient(&loggedEgress{e: e, log: slog.New(slog.NewJSONHandler(logs, nil))})
			for range attempts {
				clk.advance(tt.gap)
				_, _, _ = egressGet(client, tt.url)
			}
			want := slices.Repeat([]string{tt.target + "/" + tt.outcome}, attempts)
			if got := outcomeLines(t, logs); !slices.Equal(got, want) {
				t.Errorf("log = %v, want one line per attempt: %v", got, want)
			}
		})
	}
}
