//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package login

// The renewal of the stored login (09 §9.6, Renewal) against the fake issuer
// and a real store in a test directory.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// movableClock is a clock a test moves between the login and the renewal. It is
// safe to read while the fake issuer's goroutines read it.
type movableClock struct{ micros atomic.Int64 }

func newMovableClock(t time.Time) *movableClock {
	c := &movableClock{}
	c.Set(t)
	return c
}

func (c *movableClock) Now() time.Time  { return time.UnixMicro(c.micros.Load()).UTC() }
func (c *movableClock) Set(t time.Time) { c.micros.Store(t.UnixMicro()) }

// sessionFixture is a person who has logged in at loginAt: the real store
// holds the login, and the clock is ready to be moved.
type sessionFixture struct {
	*fixture
	clk   *movableClock
	base  string
	store *Store
	key   Key
	login Login     // as the login stored it
	exp   time.Time // the exp of its ID token
}

// newSession runs a whole login at loginAt, after setup has configured the
// issuer, and leaves the clock at loginAt.
func newSession(t testing.TB, loginAt time.Time, setup ...func(f *fixture)) *sessionFixture {
	t.Helper()
	clk := newMovableClock(loginAt)
	f := newFixtureClock(t, clk)
	for _, s := range setup {
		s(f)
	}
	base := t.TempDir()
	store := newStoreIn(t, base)
	f.deps.Store = store
	if o := f.complete(); o.err != nil {
		t.Fatalf("the login of the fixture: %v", o.err)
	}
	key := Key{ServerURL: f.cfg.ServerURL, Issuer: f.cfg.Issuer, ClientID: f.cfg.ClientID}
	l, err := store.Load(boundedContext(t), key)
	if err != nil {
		t.Fatalf("Load after the login: %v", err)
	}
	exp, ok := claimOf(t, l.IDToken, "exp").(float64)
	if !ok {
		t.Fatal("the stored ID token has no exp")
	}
	return &sessionFixture{fixture: f, clk: clk, base: base, store: store, key: key, login: l, exp: time.Unix(int64(exp), 0).UTC()}
}

// at moves the clock so that the stored ID token's exp is ahead of it.
func (sf *sessionFixture) at(ahead time.Duration) { sf.clk.Set(sf.exp.Add(-ahead)) }

// deps returns the dependencies of a renewal and the transport that records its
// requests.
func (sf *sessionFixture) deps() (SessionDeps, *recordingTransport) {
	rec := &recordingTransport{rt: sf.iss.Transport()}
	return SessionDeps{Clock: sf.clk, Transport: rec}, rec
}

// credential asks for the credential with the store of the fixture.
func (sf *sessionFixture) credential(d SessionDeps) (string, error) {
	token, _, err := Credential(boundedContext(sf.t), sf.store, sf.key, d)
	return token, err
}

// host is the issuer's host, as the recording transport shows it.
func (sf *sessionFixture) host() string { return strings.TrimPrefix(sf.iss.URL(), "https://") }

// wantRequests is the requests of a renewal that reached the token endpoint:
// the discovery document and the key set first, then the refresh token.
func (sf *sessionFixture) renewalRequests() []string {
	return []string{
		"GET " + sf.host() + httpapitest.DiscoveryPath,
		"GET " + sf.host() + httpapitest.JWKSPath,
		"POST " + sf.host() + httpapitest.TokenPath,
	}
}

// secrets are what no error of a renewal may show.
func (sf *sessionFixture) secrets(extra ...string) []string {
	all := append([]string{sf.login.IDToken, sf.login.RefreshToken, sf.base, sf.iss.URL(), "127.0.0.1", canaryDescription, "test-subject"}, extra...)
	return slices.DeleteFunc(all, func(s string) bool { return s == "" }) // a login may have no refresh token
}

func refreshRequests(iss *httpapitest.Issuer) []httpapitest.TokenRequest {
	var out []httpapitest.TokenRequest
	for _, r := range iss.TokenRequests() {
		if r.Grant == httpapitest.GrantRefresh {
			out = append(out, r)
		}
	}
	return out
}

// wantFailure checks that err is an error of this package of the kind and
// rule, whose only details are the rule and a variable, and that shows none of
// secrets (TEST-NEG-07).
func wantFailure(t testing.TB, err error, kind errs.Kind, rule string, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s with rule %s", kind, rule)
	}
	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		t.Fatalf("error %v is not an *errs.Error", err)
	}
	if e.Kind != kind || e.Detail["rule"] != rule {
		t.Errorf("error = %s (rule %q), want %s (rule %q)", e.Kind, e.Detail["rule"], kind, rule)
	}
	if !strings.HasPrefix(e.Op, "login.") {
		t.Errorf("operation = %q, want login.<Method>", e.Op)
	}
	for k := range e.Detail {
		if k != "rule" && k != "variable" {
			t.Errorf("the error has the detail %q: only rule and variable are allowed", k)
		}
	}
	requireNoSecret(t, err, nil, secrets...)
}

// fileOf returns the stored login as it is on disk, without the lock.
func (sf *sessionFixture) fileBytes() string {
	b, err := os.ReadFile(filepath.Join(sf.base, "cohivela", fileName))
	if err != nil {
		sf.t.Fatalf("read the login file: %v", err)
	}
	return string(b)
}

func (sf *sessionFixture) requireStored(want Login) {
	sf.t.Helper()
	got, err := sf.store.Load(boundedContext(sf.t), sf.key)
	if err != nil {
		sf.t.Fatalf("Load: %v", err)
	}
	if got != want {
		sf.t.Error("the stored login is not the one expected")
	}
}

// requireRenewed checks the whole of a renewal that worked: the credential is
// the new ID token, it is what the file holds, the old refresh token is spent
// and not revoked, and the stored one is current.
func (sf *sessionFixture) requireRenewed(got string) Login {
	sf.t.Helper()
	if got == "" || got == sf.login.IDToken {
		sf.t.Fatal("the credential is the stored ID token, want a renewed one")
	}
	l, err := sf.store.Load(boundedContext(sf.t), sf.key)
	if err != nil {
		sf.t.Fatalf("Load: %v", err)
	}
	if l.IDToken != got {
		sf.t.Error("the file does not hold the ID token the command sends")
	}
	if l.ServerURL != sf.login.ServerURL || l.Issuer != sf.login.Issuer || l.ClientID != sf.login.ClientID {
		sf.t.Error("a renewal changed the server URL, the issuer or the client ID")
	}
	if sub, want := claimOf(sf.t, got, "sub"), claimOf(sf.t, sf.login.IDToken, "sub"); sub != want {
		sf.t.Errorf("sub of the renewed token = %v, want %v", sub, want)
	}
	return l
}

func TestCredentialRenewsAnIDTokenWhoseExpIsAtMostSixtySecondsAhead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		ahead   time.Duration
		renewed bool
	}{
		{"an hour ahead", time.Hour, false},
		{"61 seconds ahead", 61 * time.Second, false},
		{"one microsecond more than the skew ahead", renewSkew + time.Microsecond, false},
		{"exactly the skew ahead", renewSkew, true},
		{"one microsecond less than the skew ahead", renewSkew - time.Microsecond, true},
		{"one second ahead", time.Second, true},
		{"one microsecond ahead", time.Microsecond, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.at(tt.ahead)
			d, rec := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			if err != nil {
				t.Fatalf("Credential = %v", err)
			}
			if !tt.renewed {
				if got != sf.login.IDToken {
					t.Error("the credential is not the stored ID token")
				}
				if reqs := rec.requests(); len(reqs) != 0 {
					t.Errorf("requests = %v, want none: the token has more than the skew left", reqs)
				}
				requireUnchanged(t, sf.base, before)
				return
			}
			l := sf.requireRenewed(got)
			if reqs := rec.requests(); !slices.Equal(reqs, sf.renewalRequests()) {
				t.Errorf("requests = %v, want %v", reqs, sf.renewalRequests())
			}
			if n := len(refreshRequests(sf.iss)); n != 1 {
				t.Errorf("refresh requests at the provider = %d, want 1", n)
			}
			if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenSpent {
				t.Errorf("the old refresh token is %s, want %s: it is used once and replaced", state, httpapitest.TokenSpent)
			}
			if l.RefreshToken == sf.login.RefreshToken || sf.iss.RefreshTokenState(l.RefreshToken) != httpapitest.TokenCurrent {
				t.Error("the stored refresh token is not the rotated, current one")
			}
			// The renewed token is renewed for the same login for an hour.
			sf.clk.Set(sf.clk.Now().Add(time.Minute))
			again, err := sf.credential(d)
			if err != nil || again != got {
				t.Errorf("Credential a minute later = %v, want the token that was just stored", err)
			}
			if n := len(refreshRequests(sf.iss)); n != 1 {
				t.Errorf("refresh requests after the second call = %d, want still 1", n)
			}
		})
	}
}

func TestCredentialSendsTheRefreshTokenOnceAsAPublicClientToTheIssuersHostsOnly(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.at(10 * time.Second)
	d, rec := sf.deps()
	if _, err := sf.credential(d); err != nil {
		t.Fatalf("Credential = %v", err)
	}
	reqs := refreshRequests(sf.iss)
	if len(reqs) != 1 {
		t.Fatalf("refresh requests = %d, want 1", len(reqs))
	}
	if want := []string{"client_id", "grant_type", "refresh_token"}; !slices.Equal(reqs[0].Params, want) {
		t.Errorf("parameters = %v, want %v: a public client sends no secret, scope or assertion", reqs[0].Params, want)
	}
	if reqs[0].ClientID != sf.iss.ClientID || reqs[0].Outcome != "ok" {
		t.Errorf("the request = %+v", reqs[0])
	}
	if hosts := rec.hosts(); !slices.Equal(hosts, []string{sf.host()}) {
		t.Errorf("hosts contacted = %v, want only the issuer's", hosts)
	}
	if sf.iss.RevokeHits() != 0 {
		t.Error("a renewal contacted the revocation endpoint")
	}
}

func TestCredentialKeepsTheRefreshTokenWhenTheProviderRotatesNone(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.iss.Configure(func(b *httpapitest.Behavior) { b.NoRotation = true })
	sf.at(10 * time.Second)
	d, _ := sf.deps()
	got, err := sf.credential(d)
	if err != nil {
		t.Fatalf("Credential = %v", err)
	}
	l := sf.requireRenewed(got)
	if l.RefreshToken != sf.login.RefreshToken {
		t.Error("the stored refresh token changed, want the old one kept")
	}
	if sf.iss.RefreshTokenState(l.RefreshToken) != httpapitest.TokenCurrent {
		t.Error("the kept refresh token is no longer usable at the provider")
	}
}

func TestCredentialUsesAnIDTokenWithoutARefreshTokenUntilItsExp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		ahead time.Duration
		used  bool
	}{
		{"an hour ahead", time.Hour, true},
		{"inside the skew", 30 * time.Second, true},
		{"exactly the skew ahead", renewSkew, true},
		{"one microsecond before exp", time.Microsecond, true},
		{"exactly at exp", 0, false},
		{"one microsecond after exp", -time.Microsecond, false},
		{"a day after exp", -24 * time.Hour, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch, func(f *fixture) {
				f.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
			})
			if sf.login.RefreshToken != "" {
				t.Fatal("the fixture's login has a refresh token")
			}
			sf.at(tt.ahead)
			d, rec := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			if tt.used {
				if err != nil || got != sf.login.IDToken {
					t.Errorf("Credential = %v, want the stored ID token", err)
				}
			} else {
				wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets()...)
				if got != "" {
					t.Error("a credential was returned with the error")
				}
			}
			if reqs := rec.requests(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none: there is no refresh token to send", reqs)
			}
			requireUnchanged(t, sf.base, before)
		})
	}
}

func TestCredentialEndsLoginRequiredWhenTheRenewedAnswerHasNoUsableIDToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(sf *sessionFixture)
	}{
		{"the provider gives no ID token at a refresh", func(sf *sessionFixture) {
			sf.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshIDToken = true })
		}},
		{"the answer omits the id_token", func(sf *sessionFixture) {
			sf.iss.SetIDTokenFault(httpapitest.GrantRefresh, &httpapitest.IDTokenFault{Omit: true})
		}},
		{"the id_token is a number", func(sf *sessionFixture) {
			sf.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json",
				[]byte(`{"access_token":"a","token_type":"Bearer","id_token":7,"refresh_token":"r"}`)))
		}},
		{"the id_token is null", func(sf *sessionFixture) {
			sf.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json",
				[]byte(`{"access_token":"a","token_type":"Bearer","id_token":null,"refresh_token":"r"}`)))
		}},
		{"the id_token is not a token", func(sf *sessionFixture) {
			sf.iss.SetIDTokenFault(httpapitest.GrantRefresh, &httpapitest.IDTokenFault{Raw: "not-a-token"})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			tt.setup(sf)
			sf.at(10 * time.Second)
			d, _ := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets()...)
			if got != "" {
				t.Error("a credential was returned with the error")
			}
			if hits := sf.iss.TokenHits(); hits != 2 {
				t.Errorf("token hits = %d, want the login's and one refresh request: the refresh token is sent once", hits)
			}
			// Nothing is stored for an answer that cannot be used: the login stays
			// as it was, and the person logs in again when it is over (09 §9.10).
			requireUnchanged(t, sf.base, before)
		})
	}
}

func TestCredentialEndsLoginRequiredWhenTheProviderSaysInvalidGrant(t *testing.T) {
	t.Parallel()
	t.Run("an invalid_grant answer", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		sf.iss.Override(httpapitest.TokenPath, httpapitest.OAuthError(400, "invalid_grant", canaryDescription))
		sf.at(10 * time.Second)
		d, _ := sf.deps()
		before := snapshot(t, sf.base)
		_, err := sf.credential(d)
		wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets("invalid_grant")...)
		requireUnchanged(t, sf.base, before) // the file is kept: logout or a new login replaces it
	})
	t.Run("an invalid_grant error in an answer with status 200", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		sf.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", []byte(`{"error":"invalid_grant","error_description":"`+canaryDescription+`"}`)))
		sf.at(10 * time.Second)
		d, _ := sf.deps()
		_, err := sf.credential(d)
		wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets("invalid_grant")...)
	})
	t.Run("a refresh token that another device has used", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		sf.at(10 * time.Second)
		postRefresh(t, sf, sf.login.RefreshToken) // a second computer renews first: the provider rotates
		d, _ := sf.deps()
		before := snapshot(t, sf.base)
		_, err := sf.credential(d)
		wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets("invalid_grant")...)
		requireUnchanged(t, sf.base, before)
		if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenRevoked {
			t.Errorf("the provider's state of the reused token = %s, want %s: reuse ends the family", state, httpapitest.TokenRevoked)
		}
	})
}

// postRefresh plays a second device that sends refreshToken to the provider.
func postRefresh(t testing.TB, sf *sessionFixture, refreshToken string) {
	t.Helper()
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {sf.iss.ClientID}}
	req, err := http.NewRequestWithContext(boundedContext(t), http.MethodPost, sf.iss.URL()+httpapitest.TokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Transport: sf.iss.Transport()}).Do(req)
	if err != nil {
		t.Fatalf("the second device's refresh: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the second device's refresh answered %d, want 200", resp.StatusCode)
	}
}

func TestCredentialRefusesAnOAuthErrorThatIsNotInvalidGrant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler http.Handler
	}{
		{"invalid_client", httpapitest.OAuthError(401, "invalid_client", canaryDescription)},
		{"invalid_request", httpapitest.OAuthError(400, "invalid_request", canaryDescription)},
		{"unsupported_grant_type", httpapitest.OAuthError(400, "unsupported_grant_type", "")},
		{"invalid_scope", httpapitest.OAuthError(400, "invalid_scope", canaryDescription)},
		{"an OAuth error with status 500", httpapitest.OAuthError(500, "server_error", canaryDescription)},
		{"an OAuth error with status 503", httpapitest.OAuthError(503, "temporarily_unavailable", canaryDescription)},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is token_refused", func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.iss.Override(httpapitest.TokenPath, tt.handler)
			sf.at(10 * time.Second)
			d, _ := sf.deps()
			before := snapshot(t, sf.base)
			_, err := sf.credential(d)
			wantFailure(t, err, errs.Unauthenticated, RuleTokenRefused, sf.secrets("invalid_client", "invalid_request", "server_error")...)
			requireUnchanged(t, sf.base, before)
		})
	}
}

// failTransport fails the requests match selects before they leave: a network
// that does not answer. The error carries a canary and an address, as a
// *url.Error does.
type failTransport struct {
	rt    http.RoundTripper
	match func(*http.Request) bool
}

func (f failTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.match(req) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("dial tcp " + req.URL.Host + ": connection refused " + canaryDescription)
	}
	return f.rt.RoundTrip(req)
}

func (f failTransport) CloseIdleConnections() { closeIdle(f.rt) }

// lostAnswerTransport sends the requests match selects and then loses their
// answer: the provider has acted and the command never hears of it.
type lostAnswerTransport struct {
	rt    http.RoundTripper
	match func(*http.Request) bool
}

func (l lostAnswerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := l.rt.RoundTrip(req)
	if err != nil || !l.match(req) {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, errors.New("read tcp " + req.URL.Host + ": connection reset by peer " + canaryDescription)
}

func (l lostAnswerTransport) CloseIdleConnections() { closeIdle(l.rt) }

func isTokenPost(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, httpapitest.TokenPath)
}

func isRevokePost(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, httpapitest.RevokePath)
}

// hookTransport runs before for every request and sends it on.
type hookTransport struct {
	rt     http.RoundTripper
	before func(*http.Request)
}

func (h hookTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h.before(req)
	return h.rt.RoundTrip(req)
}

func (h hookTransport) CloseIdleConnections() { closeIdle(h.rt) }

func TestCredentialKeepsTheLoginWhenTheIssuerCannotBeReached(t *testing.T) {
	t.Parallel()
	html := func(status int) http.Handler {
		return bytesAnswer(status, "text/html", []byte("<html>"+canaryDescription+"</html>"))
	}
	noContent := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	tests := []struct {
		name string
		path string
		// handler is the answer of path; nil leaves the issuer as it is.
		handler func(sf *sessionFixture) http.Handler
		// transport, when it is not nil, wraps the transport of the call.
		transport func(rt http.RoundTripper) http.RoundTripper
		// tokenSent is true when the refresh request reaches the token endpoint.
		tokenSent bool
		// stalls marks an issuer that never answers a request, which only the
		// request timeout ends. The timeout is short, so on a busy machine it can
		// end an earlier request of the renewal before the stage the row names:
		// the outcome is the same and the hits at the token endpoint are not
		// asserted. The rows that close the connection assert them.
		stalls bool
	}{
		{name: "a discovery document answered 500", path: httpapitest.DiscoveryPath, handler: func(*sessionFixture) http.Handler {
			return httpapitest.OAuthError(500, "server_error", canaryDescription)
		}},
		{name: "a discovery document answered 404", path: httpapitest.DiscoveryPath, handler: func(*sessionFixture) http.Handler { return http.NotFoundHandler() }},
		{name: "a discovery document answered 204", path: httpapitest.DiscoveryPath, handler: func(*sessionFixture) http.Handler { return noContent }},
		{name: "a discovery document that redirects", path: httpapitest.DiscoveryPath, handler: func(sf *sessionFixture) http.Handler {
			return http.RedirectHandler(sf.iss.URL()+httpapitest.RevokePath, http.StatusFound)
		}},
		{name: "a discovery document that never answers", path: httpapitest.DiscoveryPath, handler: func(sf *sessionFixture) http.Handler { return sf.iss.Stall() }, stalls: true},
		{name: "a key set answered 500", path: httpapitest.JWKSPath, handler: func(*sessionFixture) http.Handler { return html(500) }},
		{name: "a key set that is not JSON", path: httpapitest.JWKSPath, handler: func(*sessionFixture) http.Handler {
			return bytesAnswer(200, "application/json", []byte("{"+canaryDescription))
		}},
		{name: "a key set without keys", path: httpapitest.JWKSPath, handler: func(*sessionFixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{}`)) }},
		{name: "a key set that never answers", path: httpapitest.JWKSPath, handler: func(sf *sessionFixture) http.Handler { return sf.iss.Stall() }, stalls: true},
		{name: "a token endpoint answered 500 with a page", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return html(500) }, tokenSent: true},
		{name: "a token endpoint answered 502 with a page", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return html(502) }, tokenSent: true},
		{name: "a token endpoint answered 503 with nothing", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
		}, tokenSent: true},
		{name: "a token endpoint answered 429 with JSON that is no OAuth error", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler {
			return bytesAnswer(429, "application/json", []byte(`{"message":"`+canaryDescription+`"}`))
		}, tokenSent: true},
		{name: "a token endpoint answered 204", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return noContent }, tokenSent: true},
		{name: "a token endpoint answered 200 with text", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler {
			return bytesAnswer(200, "application/json", []byte("not json "+canaryDescription))
		}, tokenSent: true},
		{name: "a token endpoint answered 200 with an array", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`[]`)) }, tokenSent: true},
		{name: "a token endpoint answered 200 without an access token", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{}`)) }, tokenSent: true},
		{name: "a token endpoint that redirects", path: httpapitest.TokenPath, handler: func(sf *sessionFixture) http.Handler {
			return http.RedirectHandler(sf.iss.URL()+httpapitest.RevokePath, http.StatusFound)
		}, tokenSent: true},
		{name: "a token endpoint that never answers", path: httpapitest.TokenPath, handler: func(sf *sessionFixture) http.Handler { return sf.iss.Stall() }, stalls: true},
		{name: "a discovery document whose connection is closed without an answer", path: httpapitest.DiscoveryPath, handler: func(*sessionFixture) http.Handler { return dropConnection() }},
		{name: "a key set whose connection is closed without an answer", path: httpapitest.JWKSPath, handler: func(*sessionFixture) http.Handler { return dropConnection() }},
		{name: "a token endpoint whose connection is closed without an answer", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return dropConnection() }, tokenSent: true},
		{name: "a token answer over a mebibyte", path: httpapitest.TokenPath, handler: func(*sessionFixture) http.Handler { return httpapitest.OversizeBody(maxAnswerBytes + 1) }, tokenSent: true},
		{name: "a network that answers nothing at all", transport: func(rt http.RoundTripper) http.RoundTripper {
			return failTransport{rt: rt, match: func(*http.Request) bool { return true }}
		}},
		{name: "a network that fails at the token endpoint only", transport: func(rt http.RoundTripper) http.RoundTripper {
			return failTransport{rt: rt, match: isTokenPost}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is issuer_unreachable", func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			if tt.handler != nil {
				sf.iss.Override(tt.path, tt.handler(sf))
			}
			sf.at(10 * time.Second)
			d, _ := sf.deps()
			if tt.stalls {
				d.RequestTimeout = 150 * time.Millisecond
			}
			if tt.transport != nil {
				d.Transport = tt.transport(d.Transport)
			}
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			wantFailure(t, err, errs.Unavailable, RuleIssuerUnreachable, sf.secrets()...)
			if got != "" {
				t.Error("a credential was returned with the error")
			}
			requireUnchanged(t, sf.base, before)
			// The refresh token is sent only once the document and the key set are in hand.
			wantHits := 1 // the login's code exchange
			if tt.tokenSent {
				wantHits++
			}
			if hits := sf.iss.TokenHits(); hits != wantHits && !tt.stalls {
				t.Errorf("token hits = %d, want %d", hits, wantHits)
			}
			// The provider has accepted nothing: the refresh token is still the current one.
			if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenCurrent {
				t.Errorf("the refresh token is %s at the provider, want %s", state, httpapitest.TokenCurrent)
			}
		})
	}
}

func TestCredentialKeepsTheLoginWhenTheIssuerIsAClosedAddress(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	// The stored login names an issuer where nothing listens: a real refused connection.
	closed := Login{ServerURL: sf.login.ServerURL, Issuer: "https://" + postgrestest.ClosedAddr(t), ClientID: sf.login.ClientID, IDToken: sf.login.IDToken, RefreshToken: sf.login.RefreshToken}
	must(t, sf.store.Save(boundedContext(t), closed))
	sf.at(10 * time.Second)
	d, rec := sf.deps()
	before := snapshot(t, sf.base)
	_, _, err := Credential(boundedContext(t), sf.store, closed.Key(), d)
	wantFailure(t, err, errs.Unavailable, RuleIssuerUnreachable, closed.Issuer, closed.RefreshToken, closed.IDToken)
	requireUnchanged(t, sf.base, before)
	if len(rec.requests()) != 1 {
		t.Errorf("requests = %v, want the one request for the discovery document", rec.requests())
	}
}

func TestCredentialReportsADiscoveryDocumentItCannotUseAndSendsNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		edit func(doc map[string]any)
		rule string
	}{
		{"another issuer", func(d map[string]any) { d["issuer"] = "https://another.example" }, RuleIssuerMismatch},
		{"no allowed algorithm", func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []string{"HS256"} }, RuleNoAllowedAlgorithm},
		{"an http token endpoint", httpapitest.HTTPEndpoint("token_endpoint"), RuleEndpointInvalid},
		{"a member of the wrong type", func(d map[string]any) { d["jwks_uri"] = 7 }, RuleMalformedDocument},
		{"no S256", httpapitest.PlainChallengeOnly, RuleS256Unsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is "+tt.rule, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.iss.SetDiscovery(tt.edit)
			sf.at(10 * time.Second)
			d, _ := sf.deps()
			before := snapshot(t, sf.base)
			_, err := sf.credential(d)
			wantFailure(t, err, errs.Invalid, tt.rule, sf.secrets("another.example")...)
			if v := err.(*errs.Error).Detail["variable"]; v != "COHIVELA_OIDC_ISSUER" {
				t.Errorf("variable = %q, want COHIVELA_OIDC_ISSUER", v)
			}
			requireUnchanged(t, sf.base, before)
			if n := len(refreshRequests(sf.iss)); n != 0 {
				t.Errorf("refresh requests = %d, want 0", n)
			}
		})
	}
}

func TestCredentialEndsAfterItsOwnLimitAsAnIssuerThatDidNotAnswer(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.iss.Override(httpapitest.TokenPath, sf.iss.Stall())
	sf.at(10 * time.Second)
	d, _ := sf.deps()
	// An hour of request timeout ends nothing here: only the limit of the renewal can.
	// Without it the wait would last until the test context ends, with RuleCanceled.
	d.RequestTimeout = time.Hour
	d.RenewLimit = 150 * time.Millisecond
	before := snapshot(t, sf.base)
	_, err := sf.credential(d)
	// The limit of the renewal is not the command's own ctx ending: not canceled.
	wantFailure(t, err, errs.Unavailable, RuleIssuerUnreachable, sf.secrets()...)
	requireUnchanged(t, sf.base, before)
}

// gateTransport holds the request to the token endpoint until the test lets it
// go, which keeps the lock of a renewal held at a point the test chooses.
type gateTransport struct {
	rt      http.RoundTripper
	match   func(*http.Request) bool // the requests that wait; the token endpoint's by default
	arrived chan struct{}            // closed when the first such request reaches the gate
	release chan struct{}
	once    sync.Once
}

func newGate(rt http.RoundTripper) *gateTransport {
	return &gateTransport{rt: rt, match: isTokenPost, arrived: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.match(req) {
		g.once.Do(func() { close(g.arrived) })
		select {
		case <-g.release:
		case <-req.Context().Done():
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, req.Context().Err()
		}
	}
	return g.rt.RoundTrip(req)
}

func (g *gateTransport) CloseIdleConnections() { closeIdle(g.rt) }

func waitFor(t testing.TB, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testBound):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestTwoCommandsThatFindTheSameLoginAboutToExpireSendTheRefreshTokenOnce(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.at(10 * time.Second)
	other := newStoreIn(t, sf.base) // a second process: its own store, its own descriptor of the lock
	third := newStoreIn(t, sf.base)
	contended := make(chan struct{})
	var once sync.Once
	other.hooks.contended = func() { once.Do(func() { close(contended) }) }

	dA, recA := sf.deps()
	gate := newGate(recA)
	dA.Transport = gate
	dB, recB := sf.deps()
	var tokens [2]string
	var errsOut [2]error
	var wg sync.WaitGroup
	wg.Go(func() { tokens[0], _, errsOut[0] = Credential(boundedContext(t), sf.store, sf.key, dA) })
	waitFor(t, gate.arrived, "the first command to send the refresh token")
	wg.Go(func() { tokens[1], _, errsOut[1] = Credential(boundedContext(t), other, sf.key, dB) })
	waitFor(t, contended, "the second command to find the lock held")

	// The lock is held from the read of the file to its write, across the call
	// to the provider: a third command cannot take it.
	ctx, cancel := context.WithTimeout(boundedContext(t), 150*time.Millisecond)
	defer cancel()
	if _, err := third.Delete(ctx); errs.KindOf(err) != errs.Unavailable {
		t.Errorf("Delete while a renewal is at the provider = %v, want it to wait for the lock", err)
	}
	if sf.fileBytes() == "" {
		t.Error("the login file is gone")
	}
	close(gate.release)
	wg.Wait()

	for i := range tokens {
		if errsOut[i] != nil {
			t.Fatalf("Credential %d = %v", i, errsOut[i])
		}
	}
	if tokens[0] != tokens[1] || tokens[0] == sf.login.IDToken {
		t.Error("the two commands did not end with the one renewed ID token")
	}
	if n := len(refreshRequests(sf.iss)); n != 1 {
		t.Errorf("refresh requests at the provider = %d, want 1", n)
	}
	if reqs := recB.requests(); len(reqs) != 0 {
		t.Errorf("the second command sent %v, want nothing: it reads the renewed file after the lock", reqs)
	}
	l := sf.requireRenewed(tokens[0])
	if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenSpent {
		t.Errorf("the old refresh token is %s, want %s: no reuse, so no family was revoked", state, httpapitest.TokenSpent)
	}
	if sf.iss.RefreshTokenState(l.RefreshToken) != httpapitest.TokenCurrent {
		t.Error("the stored refresh token is not current at the provider")
	}
}

func TestManyCommandsThatFindTheSameLoginAboutToExpireSendTheRefreshTokenOnce(t *testing.T) {
	t.Parallel()
	for _, n := range []int{2, 8} {
		t.Run(strconv.Itoa(n)+" commands", func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.at(10 * time.Second)
			type result struct {
				token string
				err   error
				rec   *recordingTransport
			}
			results := make([]result, n)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				store := newStoreIn(t, sf.base) // one store, one process, per command
				d, rec := sf.deps()
				results[i].rec = rec
				wg.Go(func() {
					<-start
					results[i].token, _, results[i].err = Credential(boundedContext(t), store, sf.key, d)
				})
			}
			close(start)
			wg.Wait()

			sent := 0
			for i, r := range results {
				if r.err != nil {
					t.Fatalf("command %d: %v", i, r.err)
				}
				if r.token != results[0].token {
					t.Errorf("command %d ended with another ID token than command 0", i)
				}
				for _, req := range r.rec.requests() {
					if strings.HasPrefix(req, "POST ") {
						sent++
					}
				}
			}
			if sent != 1 || len(refreshRequests(sf.iss)) != 1 {
				t.Errorf("refresh requests = %d seen by the commands, %d at the provider; want 1 and 1", sent, len(refreshRequests(sf.iss)))
			}
			l := sf.requireRenewed(results[0].token)
			if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenSpent {
				t.Errorf("the old refresh token is %s, want %s: a reuse would have revoked the family", state, httpapitest.TokenSpent)
			}
			if sf.iss.RefreshTokenState(l.RefreshToken) != httpapitest.TokenCurrent {
				t.Error("the stored refresh token is not current at the provider")
			}
			if o := refreshRequests(sf.iss)[0].Outcome; o != "ok" {
				t.Errorf("the one refresh request ended %q, want ok", o)
			}
		})
	}
}

func TestCredentialAppliesTheRenewalRulesToTheRenewedIDToken(t *testing.T) {
	t.Parallel()
	const other, third, anotherSubject = "other-audience", "third-audience", "another-subject"
	cid := httpapitest.DefaultClientID
	two := map[string]any{"aud": []string{cid, other}, "azp": cid}
	withAZP := map[string]any{"azp": cid}
	tests := []struct {
		name       string
		login      map[string]any // claims of the ID token the login stored, over the issuer's defaults
		refresh    map[string]any // claims of the renewed ID token, over the issuer's defaults
		keepsNonce bool           // the provider puts the nonce of the login in the renewed token
		accepted   bool
	}{
		{name: "every claim the same", accepted: true},
		{name: "the nonce of the original authentication", keepsNonce: true, accepted: true},
		{name: "a list of the one audience against the stored string", refresh: map[string]any{"aud": []string{cid}}, accepted: true},
		{name: "an auth_time earlier than the stored one", refresh: map[string]any{"auth_time": epoch.Add(-time.Hour).Unix()}, accepted: true},
		{name: "no auth_time", refresh: map[string]any{"auth_time": nil}, accepted: true},
		{name: "no auth_time on either side", login: map[string]any{"auth_time": nil}, refresh: map[string]any{"auth_time": nil}, accepted: true},
		{name: "the same audiences in another order", login: two, refresh: map[string]any{"aud": []string{other, cid}, "azp": cid}, accepted: true},
		{name: "an audience repeated", login: two, refresh: map[string]any{"aud": []string{cid, other, other}, "azp": cid}, accepted: true},
		{name: "the same azp", login: withAZP, refresh: withAZP, accepted: true},

		{name: "another sub", refresh: map[string]any{"sub": anotherSubject}},
		{name: "a sub that differs by case", refresh: map[string]any{"sub": "Test-Subject"}},
		{name: "an azp the stored token lacks", refresh: withAZP},
		{name: "no azp where the stored token has one", login: withAZP},
		{name: "another nonce", refresh: map[string]any{"nonce": "another-nonce"}},
		{name: "a nonce that is not a string", refresh: map[string]any{"nonce": 7}},
		{name: "an auth_time one second later", refresh: map[string]any{"auth_time": epoch.Add(time.Second).Unix()}},
		{name: "an auth_time an hour later", refresh: map[string]any{"auth_time": epoch.Add(time.Hour).Unix()}},
		{name: "an auth_time the stored token lacks", login: map[string]any{"auth_time": nil}},
		{name: "an audience added to a stored list", login: two, refresh: map[string]any{"aud": []string{cid, other, third}, "azp": cid}},
		{name: "an audience removed from a stored list", login: two, refresh: map[string]any{"aud": []string{cid}, "azp": cid}},
		{name: "another audience in place of one", login: two, refresh: map[string]any{"aud": []string{cid, third}, "azp": cid}},
		{name: "an audience added to a stored single value", login: withAZP, refresh: map[string]any{"aud": []string{cid, other}, "azp": cid}},
	}
	for _, tt := range tests {
		verdict := "is refused"
		if tt.accepted {
			verdict = "is accepted"
		}
		t.Run(tt.name+" "+verdict, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch, func(f *fixture) {
				if tt.login != nil {
					f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: tt.login})
				}
			})
			if tt.refresh != nil {
				sf.iss.SetIDTokenFault(httpapitest.GrantRefresh, &httpapitest.IDTokenFault{Claims: tt.refresh})
			}
			sf.iss.Configure(func(b *httpapitest.Behavior) { b.RefreshKeepsNonce = tt.keepsNonce })
			sf.at(10 * time.Second)
			d, _ := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			if tt.accepted {
				if err != nil {
					t.Fatalf("Credential = %v, want the renewed token accepted", err)
				}
				sf.requireRenewed(got)
				return
			}
			wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets(anotherSubject, other, third)...)
			if got != "" {
				t.Error("a credential was returned with the error")
			}
			requireUnchanged(t, sf.base, before)
			if hits := sf.iss.TokenHits(); hits != 2 {
				t.Errorf("token hits = %d, want the login's and one refresh request", hits)
			}
		})
	}
}

// TestCredentialRefusesEveryIDTokenTheTableRefuses runs the refused tokens of the
// shared table (TEST-E2E-11) as the answer to a refresh: every word ends the
// login as login_required, and nothing is stored. Its accepted tokens are not
// run: they carry the auth_time of the table's instant, which a renewal refuses
// as a later one.
func TestCredentialRefusesEveryIDTokenTheTableRefuses(t *testing.T) {
	t.Parallel()
	loginAt := epoch.Add(-time.Hour + 30*time.Second) // exp 30 seconds after epoch, the table's instant
	for _, tc := range httpapitest.IDTokenCases(epoch, nil) {
		if tc.Want == "" {
			continue
		}
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, loginAt)
			raw := tc.Token(t, sf.iss)
			fault := &httpapitest.IDTokenFault{Raw: raw}
			if raw == "" {
				fault = &httpapitest.IDTokenFault{Omit: true}
			}
			sf.iss.SetIDTokenFault(httpapitest.GrantRefresh, fault)
			sf.clk.Set(epoch)
			d, _ := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets(raw)...)
			if got != "" {
				t.Error("a credential was returned with the error")
			}
			requireUnchanged(t, sf.base, before)
		})
	}
}

// credentialAfter runs Credential for the login of the fixture with the lock
// held by another command, which edits the file by hand after Credential has
// read the login and found the lock held, and then lets go.
func (sf *sessionFixture) credentialAfter(modify func()) (string, *recordingTransport, error) {
	t := sf.t
	t.Helper()
	d, rec := sf.deps()
	waiter := newStoreIn(t, sf.base)
	contended, holding := make(chan struct{}), make(chan struct{})
	var once sync.Once
	waiter.hooks.contended = func() { once.Do(func() { close(contended) }) }
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := sf.store.Update(boundedContext(t), sf.key, func(ctx context.Context, _ Login) (*Tokens, error) {
			close(holding)
			select {
			case <-contended:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			modify()
			return nil, nil
		})
		if err != nil {
			t.Errorf("the command that holds the lock: %v", err)
		}
	})
	waitFor(t, holding, "the lock to be held")
	var token string
	var err error
	wg.Go(func() { token, _, err = Credential(boundedContext(t), waiter, sf.key, d) })
	wg.Wait()
	return token, rec, err
}

// replace writes l as the login file, as another command would.
func (sf *sessionFixture) replace(l Login) string {
	sf.t.Helper()
	data, err := encode("test", l)
	if err != nil {
		sf.t.Fatalf("encode: %v", err)
	}
	writeFile(sf.t, filepath.Join(sf.base, "cohivela", fileName), string(data), 0o600)
	return string(data)
}

func TestCredentialReadsTheFileAgainAfterTheLockAndSendsNothingForAnotherLogin(t *testing.T) {
	t.Parallel()
	const otherSubject = "another-subject"
	mint := func(sf *sessionFixture, sub string, ahead time.Duration) string {
		return sf.iss.Mint(sf.iss.Claims(sf.clk.Now(), map[string]any{"sub": sub, "exp": sf.clk.Now().Add(ahead).Unix()}))
	}
	tests := []struct {
		name string
		edit func(sf *sessionFixture) // runs with the lock held by another command
		// err is the rule of the error and kind its kind; "" means the command ends with token.
		kind errs.Kind
		rule string
		// token is what Credential returns when there is no error.
		token func(sf *sessionFixture) string
	}{
		{name: "the login was removed", edit: func(sf *sessionFixture) {
			must(t, os.Remove(filepath.Join(sf.base, "cohivela", fileName)))
		}, kind: errs.Unauthenticated, rule: RuleNotLoggedIn},
		{name: "the login is for another server", edit: func(sf *sessionFixture) {
			l := sf.login
			l.ServerURL = "https://another-server.example"
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleNotLoggedIn},
		{name: "the login is for another issuer", edit: func(sf *sessionFixture) {
			l := sf.login
			l.Issuer = "https://another-issuer.example"
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleNotLoggedIn},
		{name: "the login is for another client ID", edit: func(sf *sessionFixture) {
			l := sf.login
			l.ClientID = "another-client"
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleNotLoggedIn},
		{name: "the login is another account's", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken, l.RefreshToken = mint(sf, otherSubject, 30*time.Second), "another-refresh-token"
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleAnotherAccount},
		{name: "the login is another account's and fresh", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken = mint(sf, otherSubject, time.Hour)
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleAnotherAccount},
		{name: "the file is no longer the document", edit: func(sf *sessionFixture) {
			writeFile(t, filepath.Join(sf.base, "cohivela", fileName), "{", 0o600)
		}, kind: errs.Invalid, rule: RuleLoginFileMalformed},
		{name: "the file is no longer private", edit: func(sf *sessionFixture) {
			sf.replace(sf.login)
			must(t, os.Chmod(filepath.Join(sf.base, "cohivela", fileName), 0o644))
		}, kind: errs.Invalid, rule: RuleLoginFileUnsafe},
		{name: "the login holds an ID token that is not one", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken = "not-a-token"
			sf.replace(l)
		}, kind: errs.Invalid, rule: RuleLoginFileMalformed},
		{name: "another command has renewed it", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken, l.RefreshToken = mint(sf, "test-subject", time.Hour), "rotated-refresh-token"
			sf.replace(l)
		}, token: func(sf *sessionFixture) string {
			l, err := sf.store.Load(boundedContext(sf.t), sf.key)
			must(sf.t, err)
			return l.IDToken
		}},
		{name: "another command has replaced it with a login without a refresh token that is still valid", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken, l.RefreshToken = mint(sf, "test-subject", 30*time.Second), ""
			sf.replace(l)
		}, token: func(sf *sessionFixture) string {
			l, err := sf.store.Load(boundedContext(sf.t), sf.key)
			must(sf.t, err)
			return l.IDToken
		}},
		{name: "another command has replaced it with a login without a refresh token that has expired", edit: func(sf *sessionFixture) {
			l := sf.login
			l.IDToken, l.RefreshToken = mint(sf, "test-subject", 0), ""
			sf.replace(l)
		}, kind: errs.Unauthenticated, rule: RuleLoginRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.at(10 * time.Second)
			got, rec, err := sf.credentialAfter(func() { tt.edit(sf) })
			if reqs := rec.requests(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none: nothing is sent for a login that is not the one the command read", reqs)
			}
			if n := len(refreshRequests(sf.iss)); n != 0 {
				t.Errorf("refresh requests at the provider = %d, want 0", n)
			}
			if tt.token != nil {
				if err != nil || got != tt.token(sf) {
					t.Errorf("Credential = %v, want the token the other command stored", err)
				}
				return
			}
			wantFailure(t, err, tt.kind, tt.rule, sf.secrets(otherSubject, "another-refresh-token", "rotated-refresh-token")...)
			if got != "" {
				t.Error("a credential was returned with the error")
			}
			if errors.Is(err, ErrNotLoggedIn) != (tt.rule == RuleNotLoggedIn) {
				t.Errorf("errors.Is(err, ErrNotLoggedIn) = %v for rule %s", !(tt.rule == RuleNotLoggedIn), tt.rule)
			}
		})
	}
}

func TestCredentialRefusesAStoredIDTokenItCannotReadAndSendsNothing(t *testing.T) {
	t.Parallel()
	claims := func(drop string) map[string]any {
		m := map[string]any{"iss": "https://issuer.example", "sub": "s", "aud": "c", "exp": epoch.Add(30 * time.Second).Unix()}
		delete(m, drop)
		return m
	}
	tests := []struct{ name, token string }{
		{"a string that is no token", "not-a-token"},
		{"a token without exp", compactToken(t, claims("exp"))},
		{"a token without sub", compactToken(t, claims("sub"))},
		{"a token without aud", compactToken(t, claims("aud"))},
		{"a token without iss", compactToken(t, claims("iss"))},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is login_file_malformed", func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			l := sf.login
			l.IDToken = tt.token
			must(t, sf.store.Save(boundedContext(t), l))
			d, rec := sf.deps()
			before := snapshot(t, sf.base)
			got, err := sf.credential(d)
			wantFailure(t, err, errs.Invalid, RuleLoginFileMalformed, sf.secrets(tt.token)...)
			if got != "" || len(rec.requests()) != 0 {
				t.Errorf("credential %q and requests %v, want neither", got, rec.requests())
			}
			requireUnchanged(t, sf.base, before)
		})
	}
}

func TestCredentialIsNotLoggedInForAnotherServerIssuerOrClientAndSendsNothing(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.at(10 * time.Second)
	d, rec := sf.deps()
	keys := map[string]Key{
		"another server":    {ServerURL: "https://another-server.example", Issuer: sf.key.Issuer, ClientID: sf.key.ClientID},
		"another issuer":    {ServerURL: sf.key.ServerURL, Issuer: "https://another-issuer.example", ClientID: sf.key.ClientID},
		"another client ID": {ServerURL: sf.key.ServerURL, Issuer: sf.key.Issuer, ClientID: "another-client"},
		"no server URL":     {Issuer: sf.key.Issuer, ClientID: sf.key.ClientID},
	}
	before := snapshot(t, sf.base)
	for name, key := range keys {
		got, _, err := Credential(boundedContext(t), sf.store, key, d)
		if err == nil || errs.KindOf(err) != errs.Unauthenticated || ruleOf(err) != RuleNotLoggedIn || got != "" {
			t.Errorf("%s: Credential = %q, %v, want unauthenticated not_logged_in", name, got, err)
		}
	}
	if reqs := rec.requests(); len(reqs) != 0 {
		t.Errorf("requests = %v, want none", reqs)
	}
	requireUnchanged(t, sf.base, before)
	// The OIDC settings that are not set are not compared (09 §9.6, Use).
	got, _, err := Credential(boundedContext(t), sf.store, Key{ServerURL: sf.key.ServerURL}, d)
	if err != nil {
		t.Fatalf("Credential with only the server URL = %v, want the login renewed", err)
	}
	sf.requireRenewed(got)
}

// The key a command keeps for its step-up names all three members of the login it
// sent, whatever the settings that were set (09 §9.6, Step-up in the CLI).
func TestCredentialReturnsTheFullKeyOfTheLoginItUsedForAKeyOfTheSettingsThatAreSet(t *testing.T) {
	t.Parallel()
	for name, ahead := range map[string]time.Duration{"used as it is": time.Hour, "renewed": 10 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sf := newSession(t, epoch)
			sf.at(ahead)
			d, _ := sf.deps()
			for keyName, key := range map[string]Key{
				"server only":    {ServerURL: sf.key.ServerURL},
				"server, issuer": {ServerURL: sf.key.ServerURL, Issuer: sf.key.Issuer},
				"server, client": {ServerURL: sf.key.ServerURL, ClientID: sf.key.ClientID},
				"every member":   sf.key,
			} {
				if _, used, err := Credential(boundedContext(t), sf.store, key, d); err != nil || used != sf.key {
					t.Errorf("%s: Credential returned the key %+v, %v; want %+v", keyName, used, err, sf.key)
				}
			}
		})
	}
}

func TestCredentialIsNotLoggedInWithoutAStoredLogin(t *testing.T) {
	t.Parallel()
	store := newStoreIn(t, t.TempDir())
	d := SessionDeps{Clock: fixedClock{epoch}}
	got, _, err := Credential(boundedContext(t), store, testKey(), d)
	if got != "" || errs.KindOf(err) != errs.Unauthenticated || ruleOf(err) != RuleNotLoggedIn || !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("Credential = %q, %v, want unauthenticated not_logged_in", got, err)
	}
}

func TestCredentialNeedsAStoreAndAClock(t *testing.T) {
	t.Parallel()
	store := newStoreIn(t, t.TempDir())
	if _, _, err := Credential(boundedContext(t), nil, testKey(), SessionDeps{Clock: fixedClock{epoch}}); err == nil {
		t.Error("Credential without a store succeeded")
	}
	if _, _, err := Credential(boundedContext(t), store, testKey(), SessionDeps{}); err == nil {
		t.Error("Credential without a clock succeeded")
	}
}

func TestCredentialEndsAsCanceledWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	t.Run("a context that has ended touches nothing", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		sf.at(10 * time.Second)
		d, rec := sf.deps()
		ctx, cancel := context.WithCancel(boundedContext(t))
		cancel()
		before := snapshot(t, sf.base)
		_, _, err := Credential(ctx, sf.store, sf.key, d)
		wantFailure(t, err, errs.Unavailable, RuleCanceled, sf.secrets()...)
		if !errors.Is(err, context.Canceled) || len(rec.requests()) != 0 {
			t.Errorf("Credential = %v with requests %v, want canceled with none", err, rec.requests())
		}
		requireUnchanged(t, sf.base, before)
	})
	t.Run("a context that ends while the refresh token is at the provider", func(t *testing.T) {
		t.Parallel()
		sf := newSession(t, epoch)
		sf.at(10 * time.Second)
		d, rec := sf.deps()
		gate := newGate(rec)
		d.Transport = gate
		ctx, cancel := context.WithCancel(boundedContext(t))
		defer cancel()
		before := snapshot(t, sf.base)
		var err error
		var wg sync.WaitGroup
		wg.Go(func() { _, _, err = Credential(ctx, sf.store, sf.key, d) })
		waitFor(t, gate.arrived, "the refresh request")
		cancel()
		wg.Wait()
		wantFailure(t, err, errs.Unavailable, RuleCanceled, sf.secrets()...)
		requireUnchanged(t, sf.base, before)
		// The lock is free again: the next command renews.
		d2, _ := sf.deps()
		got, err := sf.credential(d2)
		if err != nil {
			t.Fatalf("Credential after the cancellation = %v", err)
		}
		sf.requireRenewed(got)
	})
}

func TestALostAnswerLeavesTheFileAndTheNextRenewalEndsLoginRequired(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	sf.at(10 * time.Second)
	d, _ := sf.deps()
	d.Transport = lostAnswerTransport{rt: d.Transport, match: isTokenPost}
	before := snapshot(t, sf.base)
	_, err := sf.credential(d)
	wantFailure(t, err, errs.Unavailable, RuleIssuerUnreachable, sf.secrets()...)
	requireUnchanged(t, sf.base, before)
	if state := sf.iss.RefreshTokenState(sf.login.RefreshToken); state != httpapitest.TokenSpent {
		t.Fatalf("the provider's state of the refresh token = %s, want %s: it accepted the request whose answer was lost", state, httpapitest.TokenSpent)
	}
	// 09 §9.10: the file holds a refresh token the provider has spent, so the
	// next renewal ends login_required (the provider takes it for a reuse).
	d2, _ := sf.deps()
	_, err = sf.credential(d2)
	wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, sf.secrets()...)
	requireUnchanged(t, sf.base, before)
}

func TestCredentialRefusesAStoredIssuerThatIsNotHTTPSAndSendsNothing(t *testing.T) {
	t.Parallel()
	sf := newSession(t, epoch)
	l := sf.login
	l.Issuer = "http://" + sf.host()
	must(t, sf.store.Save(boundedContext(t), l))
	sf.at(10 * time.Second)
	d, rec := sf.deps()
	before := snapshot(t, sf.base)
	got, _, err := Credential(boundedContext(t), sf.store, l.Key(), d)
	wantFailure(t, err, errs.Invalid, RuleLoginFileMalformed, sf.secrets()...)
	if got != "" || len(rec.requests()) != 0 {
		t.Errorf("credential %q and requests %v, want neither", got, rec.requests())
	}
	requireUnchanged(t, sf.base, before)
	// A token that is still fresh needs no renewal and so no issuer.
	sf.at(time.Hour)
	if got, _, err := Credential(boundedContext(t), sf.store, l.Key(), d); err != nil || got != l.IDToken {
		t.Errorf("Credential of a fresh token = %v, want the stored one", err)
	}
}

// TestCredentialNeverRepeatsWhatTheStoredLoginAndTheProviderHold puts a unique
// canary in every secret of a login whose refresh token the provider does not
// know (TEST-NEG-07): its subject and audience, its tokens and the description
// of the provider's error.
func TestCredentialNeverRepeatsWhatTheStoredLoginAndTheProviderHold(t *testing.T) {
	t.Parallel()
	const (
		canarySubject = "canary-subject-3b9e1c"
		canaryRefresh = "canary-refresh-token-8d27f1"
		canaryPage    = "canary-page-body-51aa07"
	)
	sf := newSession(t, epoch)
	sf.iss.Configure(func(b *httpapitest.Behavior) { b.ErrorDescription = canaryDescription })
	forged := sf.login
	forged.RefreshToken = canaryRefresh
	forged.IDToken = compactToken(t, map[string]any{
		"iss": sf.iss.URL(), "sub": canarySubject, "aud": sf.iss.ClientID, "exp": epoch.Add(30 * time.Second).Unix(), "auth_time": epoch.Unix(),
	})
	must(t, sf.store.Save(boundedContext(t), forged))
	sf.clk.Set(epoch)
	secrets := []string{canarySubject, canaryRefresh, forged.IDToken, canaryDescription, canaryPage, sf.base, sf.iss.URL(), "127.0.0.1"}
	d, _ := sf.deps()
	run := func(name string) (string, error) {
		got, _, err := Credential(boundedContext(t), sf.store, forged.Key(), d)
		if got != "" {
			t.Errorf("%s: a credential was returned with the error", name)
		}
		return got, err
	}
	// The provider answers invalid_grant with a description, as it does for a token it does not know.
	_, err := run("unknown refresh token")
	wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, secrets...)
	// A page with the canary where the token endpoint should answer.
	sf.iss.Override(httpapitest.TokenPath, bytesAnswer(502, "text/html", []byte("<html>"+canaryPage+" "+canaryRefresh+"</html>")))
	_, err = run("page")
	wantFailure(t, err, errs.Unavailable, RuleIssuerUnreachable, secrets...)
	// An OAuth error with the canary as its code and its description.
	sf.iss.Override(httpapitest.TokenPath, httpapitest.OAuthError(400, "invalid_request", canaryDescription+canaryPage))
	_, err = run("OAuth error")
	wantFailure(t, err, errs.Unauthenticated, RuleTokenRefused, secrets...)
	// A renewed token that the login refuses, whose claims hold the canaries, for
	// the real login, whose refresh token the provider knows.
	sf.iss.Override(httpapitest.TokenPath, nil)
	raw := sf.iss.Mint(sf.iss.Claims(epoch, map[string]any{"sub": canarySubject, "aud": canaryPage}))
	sf.iss.SetIDTokenFault(httpapitest.GrantRefresh, &httpapitest.IDTokenFault{Raw: raw})
	must(t, sf.store.Save(boundedContext(t), sf.login))
	sf.at(10 * time.Second)
	got, _, err := Credential(boundedContext(t), sf.store, sf.key, d)
	wantFailure(t, err, errs.Unauthenticated, RuleLoginRequired, append(secrets, raw, sf.login.IDToken, sf.login.RefreshToken)...)
	if got != "" || sf.iss.TokenHits() != 5 {
		t.Errorf("credential %q with %d token hits, want none and 5: the renewed token was refused after the provider answered", got, sf.iss.TokenHits())
	}
}
