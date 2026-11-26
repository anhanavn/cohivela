package login

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// canary markers (TEST-GEN-13, TEST-NEG-07): they stand for what the login must
// never repeat.
const (
	canaryDescription = "canary-error-description-91c4"
	canaryRequest     = "canary-request-value-27be"
)

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// fetchBody GETs path of the issuer through its transport and returns the body.
func fetchBody(t testing.TB, iss *httpapitest.Issuer, path string) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(boundedContext(t), http.MethodGet, iss.URL()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: iss.Transport()}).Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestRunLogsAPersonInAndStoresTheLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	if closedPort(cb.Host) {
		t.Error("nothing listens at the callback address once the URL is printed: the listener must be up first")
	}
	answer := f.call(ctx, http.MethodGet, cb, "")
	o := f.wait(ch)
	if o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}

	if answer.status != http.StatusOK {
		t.Errorf("callback status = %d, want 200", answer.status)
	}
	want := Result{ServerURL: "https://cohivela.example", Issuer: f.iss.URL(), Subject: "test-subject", ExpiresAt: epoch.Add(time.Hour), Refreshable: true}
	if o.res.ServerURL != want.ServerURL || o.res.Issuer != want.Issuer || o.res.Subject != want.Subject ||
		!o.res.ExpiresAt.Equal(want.ExpiresAt) || o.res.ExpiresAt.Location() != time.UTC || o.res.Refreshable != want.Refreshable {
		t.Errorf("result = %+v, want %+v", o.res, want)
	}

	saved := f.store.logins()
	if len(saved) != 1 {
		t.Fatalf("the store was given %d logins, want 1", len(saved))
	}
	l := saved[0]
	if l.ServerURL != f.cfg.ServerURL || l.Issuer != f.iss.URL() || l.ClientID != f.iss.ClientID {
		t.Error("the stored login does not carry the server URL, the issuer and the client ID of the settings")
	}
	if got := claimOf(t, l.IDToken, "nonce"); got != wantNonce {
		t.Errorf("the stored ID token has the nonce %v, want the one the login sent", got)
	}
	if got := f.iss.RefreshTokenState(l.RefreshToken); got != httpapitest.TokenCurrent {
		t.Errorf("the stored refresh token is %s at the issuer, want the current one", got)
	}
	if o.res.Subject != claimOf(t, l.IDToken, "sub") {
		t.Error("the result's subject is not the stored token's")
	}

	// What the login sent to the issuer.
	auth := f.iss.AuthorizeRequests()
	if len(auth) != 1 {
		t.Fatalf("the authorization endpoint handled %d requests, want the browser's 1", len(auth))
	}
	q := auth[0].Query
	wantParams := []string{"client_id", "code_challenge", "code_challenge_method", "nonce", "redirect_uri", "response_type", "scope", "state"}
	if got := sortedKeys(q); !slices.Equal(got, wantParams) {
		t.Errorf("authorization parameters = %v, want exactly %v", got, wantParams)
	}
	for name, want := range map[string]string{
		"response_type": "code", "client_id": f.iss.ClientID, "scope": "openid", "code_challenge_method": "S256",
		"redirect_uri": "http://" + cb.Host + "/callback", "state": wantState, "nonce": wantNonce, "code_challenge": challengeOf(wantVerifier),
	} {
		if got := q.Get(name); got != want {
			t.Errorf("authorization parameter %s = %q, want %q", name, got, want)
		}
	}
	toks := f.iss.TokenRequests()
	if len(toks) != 1 || f.iss.TokenHits() != 1 {
		t.Fatalf("the token endpoint handled %d requests (%d hits), want the code sent exactly once", len(toks), f.iss.TokenHits())
	}
	if tr := toks[0]; tr.Grant != httpapitest.GrantCode || tr.ClientID != f.iss.ClientID || tr.RedirectURI != "http://"+cb.Host+"/callback" || tr.Outcome != "ok" {
		t.Errorf("token request = %+v, want the code grant of the client with the redirect URI", tr)
	} else if want := []string{"client_id", "code", "code_verifier", "grant_type", "redirect_uri"}; !slices.Equal(tr.Params, want) {
		t.Errorf("token request parameters = %v, want exactly %v: a public client sends no secret", tr.Params, want)
	}
	if f.iss.DiscoveryHits() != 1 || f.iss.JWKSHits() != 1 {
		t.Errorf("hits = discovery %d, jwks %d, want 1 and 1: one document, one key set, and go-oidc never asks again", f.iss.DiscoveryHits(), f.iss.JWKSHits())
	}
	if hosts, issuerHost := f.rec.hosts(), strings.TrimPrefix(f.iss.URL(), "https://"); !slices.Equal(hosts, []string{issuerHost}) {
		t.Errorf("the login contacted %v, want only the issuer %s", hosts, issuerHost)
	}

	// What the person saw.
	lines := strings.Split(f.prompt.String(), "\n")
	if len(lines) != 3 || lines[2] != "" || !strings.HasPrefix(lines[1], f.iss.URL()+httpapitest.AuthorizePath+"?") {
		t.Errorf("prompt = %q, want an invitation and the authorization URL, each on a line", lines)
	}
	requireNoSecret(t, nil, []string{f.prompt.String(), fmt.Sprintf("%v %+v %#v", o.res, o.res, o.res)}, l.IDToken, l.RefreshToken, wantVerifier, cb.Query().Get("code"))
	requireCallbackClosed(t, cb)
}

func sortedKeys(q url.Values) []string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestRunMakesFreshSecretsEachTimeFromTheSystemRandomness(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 2 {
		f := newFixture(t)
		f.deps.Random = nil
		if o := f.complete(); o.err != nil {
			t.Fatalf("Run = %v, want a login", o.err)
		}
		q := f.iss.AuthorizeRequests()[0].Query
		for _, name := range []string{"state", "nonce", "code_challenge"} {
			v := q.Get(name)
			if len(v) != 43 { // 32 bytes in base64url without padding
				t.Errorf("%s = %q has %d characters, want 43", name, v, len(v))
			}
			if seen[name+"="+v] {
				t.Errorf("%s was the same in two logins", name)
			}
			seen[name+"="+v] = true
		}
		if q.Get("state") == q.Get("nonce") {
			t.Error("the state and the nonce are one value")
		}
	}
}

func TestRunKeepsTheQueryOfTheAuthorizationEndpointAndNeverContactsItsHost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.SetDiscovery(func(doc map[string]any) {
		doc["authorization_endpoint"] = "https://login.example.test/oauth2/authorize?tenant=a%20b&prompt_hint=x"
	})
	ctx := boundedContext(t)
	ch := f.start(ctx)
	var printed *url.URL
	cb := f.browse(ctx, func(u *url.URL) {
		printed = &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}
		u.Host, u.Path = strings.TrimPrefix(f.iss.URL(), "https://"), httpapitest.AuthorizePath // the person's browser reaches it
	})
	f.call(ctx, http.MethodGet, cb, "")
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
	if printed.Host != "login.example.test" || printed.Path != "/oauth2/authorize" {
		t.Errorf("the printed URL is %s%s, want the authorization endpoint of the document", printed.Host, printed.Path)
	}
	q := printed.Query()
	if q.Get("tenant") != "a b" || q.Get("prompt_hint") != "x" {
		t.Errorf("the printed query %q lost the endpoint's own query", printed.RawQuery)
	}
	if got := len(q); got != 10 { // the endpoint's two and the eight of the login
		t.Errorf("the printed URL has %d parameters, want 10: nothing more than the eight and the endpoint's own", got)
	}
	for _, req := range f.rec.requests() {
		if strings.Contains(req, "login.example.test") {
			t.Errorf("the login sent %q: the authorization endpoint is only printed", req)
		}
	}
}

func TestRunPrintsAnAuthorizationURLOfPrintableASCIIOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.SetDiscovery(func(doc map[string]any) {
		doc["authorization_endpoint"] = f.iss.URL() + "/authorize?hint=%0d%0aInjected%20line%e2%80%ae"
	})
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	f.call(ctx, http.MethodGet, cb, "")
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
	printed := f.prompt.String()
	for i := 0; i < len(printed); i++ {
		if c := printed[i]; (c < ' ' || c > '~') && c != '\n' {
			t.Fatalf("the prompt holds the byte 0x%02x: only printable ASCII and the line ends may be printed", c)
		}
	}
	if n := strings.Count(printed, "\n"); n != 2 {
		t.Errorf("the prompt has %d line ends, want 2: the percent-encoded line break must stay encoded", n)
	}
}

func TestCallbackAnswersEveryRequestWithAFixedPage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	port := cb.Port()
	canaryQuery := func(q url.Values) { q.Set("note", canaryRequest) }
	tests := []struct {
		name   string
		method string
		target *url.URL
		host   string
		want   int
	}{
		{name: "a wrong state is refused", method: "GET", target: withQuery(cb, func(q url.Values) { canaryQuery(q); q.Set("state", "wrong") }), want: 400},
		{name: "a missing state is refused", method: "GET", target: withQuery(cb, func(q url.Values) { canaryQuery(q); q.Del("state") }), want: 400},
		{name: "an empty state is refused", method: "GET", target: withQuery(cb, func(q url.Values) { canaryQuery(q); q.Set("state", "") }), want: 400},
		{name: "a state repeated with the right value is refused", method: "GET", target: withQuery(cb, func(q url.Values) { q.Add("state", wantState) }), want: 400},
		{name: "a wrong state before the right one is refused", method: "GET", target: withQuery(cb, func(q url.Values) { q["state"] = []string{"wrong", wantState} }), want: 400},
		{name: "a state in another letter case is refused", method: "GET", target: withQuery(cb, func(q url.Values) { q.Set("state", strings.ToLower(wantState)) }), want: 400},
		{name: "a state that starts like the right one is refused", method: "GET", target: withQuery(cb, func(q url.Values) { q.Set("state", wantState[:20]) }), want: 400},
		{name: "a state with something after the right one is refused", method: "GET", target: withQuery(cb, func(q url.Values) { q.Set("state", wantState+"x") }), want: 400},
		{name: "a query that cannot be read is refused", method: "GET", target: &url.URL{Scheme: "http", Host: cb.Host, Path: "/callback", RawQuery: "state=" + wantState + "&x=%zz"}, want: 400},
		{name: "another path is not found", method: "GET", target: withPath(cb, "/"), want: 404},
		{name: "a path with something after it is not found", method: "GET", target: withPath(cb, "/callbackx"), want: 404},
		{name: "a path with a final slash is not found", method: "GET", target: withPath(cb, "/callback/"), want: 404},
		{name: "a path in another letter case is not found", method: "GET", target: withPath(cb, "/Callback"), want: 404},
		{name: "a path that climbs is not found", method: "GET", target: withPath(cb, "/x/../callback"), want: 404},
		{name: "the icon a browser asks for is not found", method: "GET", target: withPath(cb, "/favicon.ico"), want: 404},
		{name: "POST is refused", method: "POST", target: cb, want: 400},
		{name: "PUT is refused", method: "PUT", target: cb, want: 400},
		{name: "DELETE is refused", method: "DELETE", target: cb, want: 400},
		{name: "HEAD is refused", method: "HEAD", target: cb, want: 400},
		{name: "the name localhost as Host is refused", method: "GET", target: cb, host: "localhost:" + port, want: 400},
		{name: "a Host without the port is refused", method: "GET", target: cb, host: "127.0.0.1", want: 400},
		{name: "another port in Host is refused", method: "GET", target: cb, host: "127.0.0.1:1", want: 400},
		{name: "another name in Host is refused", method: "GET", target: cb, host: "attacker.example", want: 400},
		{name: "the right Host with a suffix is refused", method: "GET", target: cb, host: cb.Host + ".attacker.example", want: 400},
	}
	for _, tt := range tests {
		p := f.call(ctx, tt.method, tt.target, tt.host)
		if p.status != tt.want {
			t.Errorf("%s: status = %d, want %d", tt.name, p.status, tt.want)
		}
		requirePageHeaders(t, tt.name, p)
		if tt.method != "HEAD" {
			wantBody := map[int]string{400: pageBadRequest, 404: pageNotFound}[tt.want]
			if p.body != wantBody {
				t.Errorf("%s: body = %q, want the fixed %q", tt.name, p.body, wantBody)
			}
		}
		if strings.Contains(p.body, canaryRequest) || strings.Contains(p.body, "wrong") {
			t.Errorf("%s: the page repeats the request: %q", tt.name, p.body)
		}
	}
	if f.iss.TokenHits() != 0 {
		t.Errorf("token hits = %d, want 0: nothing of this was the answer", f.iss.TokenHits())
	}
	select {
	case o := <-ch:
		t.Fatalf("the login ended with %v: a request that is not the answer must not end it", o.err)
	default:
	}

	// The wait went on: the real answer still logs the person in.
	answer := f.call(ctx, http.MethodGet, cb, "")
	if answer.status != http.StatusOK || answer.body != pageAnswered {
		t.Errorf("the answer got %d %q, want 200 and the fixed page", answer.status, answer.body)
	}
	requirePageHeaders(t, "the answer", answer)
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want the login of the real answer", o.err)
	}
}

func withPath(u *url.URL, path string) *url.URL {
	c := *u
	c.Path, c.RawPath = path, ""
	return &c
}

// requirePageHeaders checks the headers of every page of the callback.
func requirePageHeaders(t testing.TB, name string, p page) {
	t.Helper()
	want := map[string]string{
		"Content-Type":            "text/plain; charset=utf-8",
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'",
		"Referrer-Policy":         "no-referrer",
	}
	for k, v := range want {
		if got := p.header.Get(k); got != v {
			t.Errorf("%s: %s = %q, want %q", name, k, got, v)
		}
	}
	if !p.closed {
		t.Errorf("%s: the connection stays open, want one request per connection", name)
	}
}

func TestCallbackAnswerPageIsFixedAndItsHeadersAreSet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	p := f.call(ctx, http.MethodGet, withQuery(cb, func(q url.Values) { q.Set("note", canaryRequest) }), "")
	if p.status != http.StatusOK || p.body != pageAnswered {
		t.Errorf("answer = %d %q, want 200 and the fixed page", p.status, p.body)
	}
	requirePageHeaders(t, "the answer", p)
	if strings.Contains(p.body, canaryRequest) || strings.Contains(p.body, cb.Query().Get("code")) {
		t.Errorf("the page repeats the request: %q", p.body)
	}
	f.wait(ch)
}

func TestCallbackRefusesALaterAnswerWhileTheLoginIsStillRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	jwks := fetchBody(t, f.iss, httpapitest.JWKSPath)
	gate, entered := make(chan struct{}), make(chan struct{})
	var once sync.Once
	// The key set is fetched after the answer and before the code is sent: hold
	// it there, so that the second answer arrives while the listener is open.
	f.iss.Override(httpapitest.JWKSPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwks)
	}))
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	if first := f.call(ctx, http.MethodGet, cb, ""); first.status != http.StatusOK {
		t.Fatalf("first answer status = %d, want 200", first.status)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the login never asked for the key set")
	}
	second := f.call(ctx, http.MethodGet, cb, "")
	if second.status != http.StatusBadRequest || second.body != pageBadRequest {
		t.Errorf("second answer = %d %q, want the fixed refusal", second.status, second.body)
	}
	close(gate)
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want the login of the first answer", o.err)
	}
	if f.iss.TokenHits() != 1 {
		t.Errorf("token hits = %d, want the code sent exactly once", f.iss.TokenHits())
	}
}

func TestRunEndsAtTheProvidersErrorWithoutRepeatingItsDescription(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.Configure(func(b *httpapitest.Behavior) {
		b.AuthorizeError, b.ErrorDescription = "access_denied", canaryDescription
	})
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	if cb.Query().Get("error_description") != canaryDescription {
		t.Fatal("the fake issuer did not send the description: the test proves nothing")
	}
	p := f.call(ctx, http.MethodGet, cb, "")
	o := f.wait(ch)
	wantError(t, o.err, errs.Unauthenticated, RuleLoginRefused)
	requireNoSecret(t, o.err, []string{f.prompt.String(), p.body}, canaryDescription, "access_denied")
	if f.iss.TokenHits() != 0 || f.iss.JWKSHits() != 0 || len(f.store.logins()) != 0 {
		t.Errorf("token hits %d, jwks hits %d, stored %d: an answer with an error sends nothing and stores nothing", f.iss.TokenHits(), f.iss.JWKSHits(), len(f.store.logins()))
	}
	requireCallbackClosed(t, cb)
}

func TestRunChecksTheIssuerOfTheAnswer(t *testing.T) {
	t.Parallel()
	const other = "https://other.example"
	tests := []struct {
		name     string
		behavior func(b *httpapitest.Behavior)
		edit     func(f *fixture, q url.Values)
		want     string // the rule; "" is a login
	}{
		{name: "the issuer given and advertised", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true }},
		{name: "no iss while the provider does not send it", behavior: func(*httpapitest.Behavior) {}},
		{name: "the right iss though not advertised", edit: func(f *fixture, q url.Values) { q.Set("iss", f.iss.URL()) }},
		{name: "another issuer is refused", behavior: func(b *httpapitest.Behavior) { b.IssValue = other }, want: RuleResponseIssuerMismatch},
		{name: "another issuer though not advertised is refused", edit: func(_ *fixture, q url.Values) { q.Set("iss", other) }, want: RuleResponseIssuerMismatch},
		{name: "a missing iss is refused when the provider advertises it", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true },
			edit: func(_ *fixture, q url.Values) { q.Del("iss") }, want: RuleResponseIssuerMismatch},
		{name: "an iss repeated is refused", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true },
			edit: func(f *fixture, q url.Values) { q.Add("iss", f.iss.URL()) }, want: RuleResponseIssuerMismatch},
		{name: "an empty iss is refused", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true },
			edit: func(_ *fixture, q url.Values) { q.Set("iss", "") }, want: RuleResponseIssuerMismatch},
		{name: "an iss in upper case is refused", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true },
			edit: func(f *fixture, q url.Values) { q.Set("iss", strings.ToUpper(f.iss.URL())) }, want: RuleResponseIssuerMismatch},
		{name: "an iss with a final slash is refused", behavior: func(b *httpapitest.Behavior) { b.IssParameter = true },
			edit: func(f *fixture, q url.Values) { q.Set("iss", f.iss.URL()+"/") }, want: RuleResponseIssuerMismatch},
		{name: "a wrong iss on an error answer is refused as the wrong iss", behavior: func(b *httpapitest.Behavior) { b.AuthorizeError, b.IssValue = "access_denied", other },
			want: RuleResponseIssuerMismatch},
		{name: "a missing iss on an error answer is refused as the wrong iss", behavior: func(b *httpapitest.Behavior) { b.AuthorizeError, b.IssParameter = "access_denied", true },
			edit: func(_ *fixture, q url.Values) { q.Del("iss") }, want: RuleResponseIssuerMismatch},
		{name: "a right iss on an error answer is the provider's refusal", behavior: func(b *httpapitest.Behavior) { b.AuthorizeError, b.IssParameter = "access_denied", true },
			want: RuleLoginRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tt.behavior != nil {
				f.iss.Configure(tt.behavior)
			}
			ctx := boundedContext(t)
			ch := f.start(ctx)
			cb := f.browse(ctx, nil)
			if tt.edit != nil {
				cb = withQuery(cb, func(q url.Values) { tt.edit(f, q) })
			}
			f.call(ctx, http.MethodGet, cb, "")
			o := f.wait(ch)
			if tt.want == "" {
				if o.err != nil {
					t.Fatalf("Run = %v, want a login", o.err)
				}
				return
			}
			wantError(t, o.err, errs.Unauthenticated, tt.want)
			if f.iss.TokenHits() != 0 || f.iss.JWKSHits() != 0 || len(f.store.logins()) != 0 {
				t.Errorf("token hits %d, jwks hits %d, stored %d: the code of an answer from the wrong issuer is never sent", f.iss.TokenHits(), f.iss.JWKSHits(), len(f.store.logins()))
			}
		})
	}
}

func TestRunRefusesAnAnswerWithoutExactlyOneCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		edit func(q url.Values)
	}{
		{"no code", func(q url.Values) { q.Del("code") }},
		{"an empty code", func(q url.Values) { q.Set("code", "") }},
		{"two codes", func(q url.Values) { q.Add("code", "another") }},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is login_malformed", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := boundedContext(t)
			ch := f.start(ctx)
			cb := f.browse(ctx, nil)
			p := f.call(ctx, http.MethodGet, withQuery(cb, tt.edit), "")
			if p.status != http.StatusOK {
				t.Errorf("the page status = %d, want 200: the answer was received whatever it holds", p.status)
			}
			o := f.wait(ch)
			wantError(t, o.err, errs.Unauthenticated, RuleLoginMalformed)
			if f.iss.TokenHits() != 0 || len(f.store.logins()) != 0 {
				t.Errorf("token hits %d, stored %d, want none", f.iss.TokenHits(), len(f.store.logins()))
			}
		})
	}
}

func TestRunRefusesSettingsItCannotUseBeforeSendingAnything(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		edit     func(c *Config)
		variable string
		rule     string
	}{
		{"an empty issuer", func(c *Config) { c.Issuer = "" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an http issuer", func(c *Config) { c.Issuer = "http://issuer.example" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer without a host", func(c *Config) { c.Issuer = "https://" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer with user information", func(c *Config) { c.Issuer = "https://user@issuer.example" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer with a query", func(c *Config) { c.Issuer = "https://issuer.example?a=b" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer with a fragment", func(c *Config) { c.Issuer = "https://issuer.example#a" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer with a space", func(c *Config) { c.Issuer = "https://issuer.example/a b" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer outside ASCII", func(c *Config) { c.Issuer = "https://issuér.example" }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an issuer of 2049 characters", func(c *Config) { c.Issuer = "https://" + strings.Repeat("i", 2049-len("https://")) }, "COHIVELA_OIDC_ISSUER", "malformed"},
		{"an empty client ID", func(c *Config) { c.ClientID = "" }, "COHIVELA_OIDC_CLIENT_ID", "malformed"},
		{"a client ID with a space", func(c *Config) { c.ClientID = "a b" }, "COHIVELA_OIDC_CLIENT_ID", "malformed"},
		{"a client ID with a control character", func(c *Config) { c.ClientID = "a\x01b" }, "COHIVELA_OIDC_CLIENT_ID", "malformed"},
		{"a client ID of 256 characters", func(c *Config) { c.ClientID = strings.Repeat("c", 256) }, "COHIVELA_OIDC_CLIENT_ID", "malformed"},
		{"no server URL", func(c *Config) { c.ServerURL = "" }, "COHIVELA_SERVER_URL", "malformed"},
		{"a server URL with a space", func(c *Config) { c.ServerURL = "https://cohivela.example/a b" }, "COHIVELA_SERVER_URL", "malformed"},
		{"a negative port", func(c *Config) { c.Port = -1 }, "COHIVELA_LOGIN_PORT", "out_of_range"},
		{"port 1", func(c *Config) { c.Port = 1 }, "COHIVELA_LOGIN_PORT", "out_of_range"},
		{"port 1023", func(c *Config) { c.Port = 1023 }, "COHIVELA_LOGIN_PORT", "out_of_range"},
		{"port 65536", func(c *Config) { c.Port = 65536 }, "COHIVELA_LOGIN_PORT", "out_of_range"},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is invalid", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.edit(&f.cfg)
			o := f.wait(f.start(boundedContext(t)))
			wantError(t, o.err, errs.Invalid, tt.rule)
			if e, _ := errors.AsType[*errs.Error](o.err); e.Detail["variable"] != tt.variable {
				t.Errorf("variable = %q, want %q", e.Detail["variable"], tt.variable)
			}
			if f.iss.DiscoveryHits() != 0 || f.prompt.String() != "" || len(f.rec.requests()) != 0 {
				t.Error("something was sent or printed for a setting that cannot be used")
			}
			var values []string
			for _, v := range []string{f.cfg.Issuer, f.cfg.ClientID, f.cfg.ServerURL} {
				if v != "" {
					values = append(values, v)
				}
			}
			requireNoSecret(t, o.err, nil, values...)
		})
	}
	t.Run("the limits themselves are accepted", func(t *testing.T) {
		t.Parallel()
		for _, c := range []Config{
			{Issuer: "https://" + strings.Repeat("i", 2048-len("https://")), ClientID: strings.Repeat("c", 255), ServerURL: "https://cohivela.example", Port: 1024},
			{Issuer: "https://issuer.example:8443/realm", ClientID: "x", ServerURL: "http://127.0.0.1:8080", Port: 65535},
			{Issuer: "https://issuer.example", ClientID: "x", ServerURL: "https://cohivela.example"},
		} {
			if err := c.validate(); err != nil {
				t.Errorf("validate(%+v) = %v, want nil", c, err)
			}
		}
	})
}

func TestRunRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(d *Deps){
		"a clock":  func(d *Deps) { d.Clock = nil },
		"a store":  func(d *Deps) { d.Store = nil },
		"a prompt": func(d *Deps) { d.Prompt = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			edit(&f.deps)
			if _, err := Run(boundedContext(t), f.cfg, f.deps); !errors.Is(err, errMissingDependency) {
				t.Errorf("Run = %v, want errMissingDependency", err)
			}
			if len(f.rec.requests()) != 0 {
				t.Error("a request was sent without the dependencies")
			}
		})
	}
}

func TestRunListensOnTheConfiguredPort(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.cfg.Port = port
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	if want := "127.0.0.1:" + strconv.Itoa(port); cb.Host != want {
		t.Errorf("the redirect goes to %s, want %s", cb.Host, want)
	}
	f.call(ctx, http.MethodGet, cb, "")
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
}

func TestRunReportsAPortThatIsTaken(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	f := newFixture(t)
	f.cfg.Port = taken.Addr().(*net.TCPAddr).Port
	o := f.wait(f.start(boundedContext(t)))
	wantError(t, o.err, errs.Unavailable, RuleCannotListen)
	requireNoSecret(t, o.err, nil, strconv.Itoa(f.cfg.Port), "127.0.0.1")
	if f.prompt.String() != "" || f.iss.AuthorizeHits() != 0 {
		t.Error("a URL was printed for a callback that cannot be reached")
	}
}

func TestRunReturnsWhatTheStoreReturns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	storeErr := ruleError(errs.Unavailable, "login.Save", RuleLoginFileUnwritable, errors.New("disk full"))
	f.store.err = storeErr
	o := f.complete()
	if !errors.Is(o.err, storeErr) {
		t.Fatalf("Run = %v, want the error of the store", o.err)
	}
	if (o.res != Result{}) {
		t.Errorf("result = %+v, want none: nothing was stored", o.res)
	}
}

func TestRunEndsAtTheLimitOfTheWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.deps.WaitLimit = 50 * time.Millisecond
	ctx := boundedContext(t)
	ch := f.start(ctx)
	printed, err := f.prompt.authURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	o := f.wait(ch)
	wantError(t, o.err, errs.Unauthenticated, RuleLoginTimeout)
	if f.iss.TokenHits() != 0 || len(f.store.logins()) != 0 {
		t.Error("a login that timed out sent or stored something")
	}
	requireClosedAt(t, printed)
}

// requireClosedAt checks that the listener of the redirect URI of a printed
// authorization URL is gone.
func requireClosedAt(t testing.TB, printed string) {
	t.Helper()
	u, err := url.Parse(printed)
	if err != nil {
		t.Fatal(err)
	}
	redirect, err := url.Parse(u.Query().Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	requireCallbackClosed(t, redirect)
}

func TestRunEndsWhenTheContextIsCanceledDuringTheWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(boundedContext(t))
	ch := f.start(ctx)
	printed, err := f.prompt.authURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	o := f.wait(ch)
	wantError(t, o.err, errs.Unavailable, RuleCanceled)
	if !errors.Is(o.err, context.Canceled) {
		t.Errorf("error %v does not wrap context.Canceled", o.err)
	}
	requireClosedAt(t, printed)
}

func TestRunEndsWhenTheContextIsCanceledAtTheTokenEndpoint(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	entered := make(chan struct{})
	var once sync.Once
	stall := f.iss.Stall()
	f.iss.Override(httpapitest.TokenPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		_, _ = io.Copy(io.Discard, r.Body) // the server notices a client that went away only once the body is read
		stall.ServeHTTP(w, r)
	}))
	ctx, cancel := context.WithCancel(boundedContext(t))
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	f.call(ctx, http.MethodGet, cb, "")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the code was never sent")
	}
	cancel()
	o := f.wait(ch)
	wantError(t, o.err, errs.Unavailable, RuleCanceled)
	requireCallbackClosed(t, cb)
}

func TestRunEndsWhenTheContextIsAlreadyDone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(boundedContext(t))
	cancel()
	o := f.wait(f.start(ctx))
	wantError(t, o.err, errs.Unavailable, RuleCanceled)
	if len(f.rec.requests()) != 0 {
		t.Error("a request was sent on a context that had ended")
	}
}

// goroutineCount waits for the goroutines of the process to settle at or below
// want, and returns the count. There is no event to wait for: goroutines of the
// net/http server and client end a moment after the connection closes.
func goroutineCount(want int) int {
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= want || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond) // the allowed sleep of a bounded poll (TEST-GEN-07)
	}
}

// The test is not parallel: other tests start and end goroutines of their own.
func TestRunLeavesNoGoroutineAndNoListenerOnSuccessRefusalTimeoutAndCancel(t *testing.T) {
	scenarios := []struct {
		name string
		run  func(t *testing.T, f *fixture) (printed string)
	}{
		{"a login", func(t *testing.T, f *fixture) string {
			ctx := boundedContext(t)
			ch := f.start(ctx)
			cb := f.browse(ctx, nil)
			f.call(ctx, http.MethodGet, cb, "")
			if o := f.wait(ch); o.err != nil {
				t.Fatalf("Run = %v, want a login", o.err)
			}
			return "http://" + cb.Host
		}},
		{"a refused ID token", func(t *testing.T, f *fixture) string {
			f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: map[string]any{"aud": "another-client"}})
			ctx := boundedContext(t)
			ch := f.start(ctx)
			cb := f.browse(ctx, nil)
			f.call(ctx, http.MethodGet, cb, "")
			wantError(t, f.wait(ch).err, errs.Unauthenticated, wordIDTokenRejected)
			return "http://" + cb.Host
		}},
		{"a timeout", func(t *testing.T, f *fixture) string {
			f.deps.WaitLimit = 20 * time.Millisecond
			ctx := boundedContext(t)
			ch := f.start(ctx)
			printed, err := f.prompt.authURL(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wantError(t, f.wait(ch).err, errs.Unauthenticated, RuleLoginTimeout)
			return printed
		}},
		{"a cancel", func(t *testing.T, f *fixture) string {
			ctx, cancel := context.WithCancel(boundedContext(t))
			ch := f.start(ctx)
			printed, err := f.prompt.authURL(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			wantError(t, f.wait(ch).err, errs.Unavailable, RuleCanceled)
			return printed
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			f := newFixture(t)
			before := runtime.NumGoroutine()
			printed := sc.run(t, f)
			if after := goroutineCount(before); after > before {
				buf := make([]byte, 1<<16)
				t.Errorf("goroutines = %d after %s, was %d before:\n%s", after, sc.name, before, buf[:runtime.Stack(buf, true)])
			}
			if strings.HasPrefix(printed, "http://") {
				u, err := url.Parse(printed)
				if err != nil {
					t.Fatal(err)
				}
				requireCallbackClosed(t, u)
			} else {
				requireClosedAt(t, printed)
			}
		})
	}
}
