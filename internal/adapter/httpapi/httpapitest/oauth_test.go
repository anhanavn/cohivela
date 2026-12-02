package httpapitest_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

const (
	redirectURI = "http://127.0.0.1:43210/callback"
	formType    = "application/x-www-form-urlencoded"
	canary      = "canary-description-7f3a"
)

var (
	verifier      = strings.Repeat("a", 43)
	otherVerifier = strings.Repeat("b", 43)
)

// testClock is a settable clock for the issuer under test.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newProvider is an issuer whose clock is fixed at now.
func newProvider(t testing.TB) (*httpapitest.Issuer, *testClock) {
	t.Helper()
	clk := &testClock{t: now}
	return httpapitest.NewIssuer(t, httpapitest.WithClock(clk)), clk
}

func challengeOf(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authParams are the parameters of a valid authorization request, with the
// challenge of verifier.
func authParams(extra url.Values) url.Values {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {httpapitest.DefaultClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"openid"},
		"state":                 {"state-1"},
		"nonce":                 {"nonce-1"},
		"code_challenge":        {challengeOf(verifier)},
		"code_challenge_method": {"S256"},
	}
	for k, v := range extra {
		if len(v) == 0 {
			q.Del(k)
			continue
		}
		q[k] = v
	}
	return q
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func trySend(ctx context.Context, iss *httpapitest.Issuer, method, target string, header http.Header, body string) (response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return response{}, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	client := &http.Client{
		Transport:     iss.Transport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return response{resp.StatusCode, resp.Header, b}, err
}

func send(t testing.TB, iss *httpapitest.Issuer, method, target string, header http.Header, body string) response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	r, err := trySend(ctx, iss, method, target, header, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return r
}

func postForm(t testing.TB, iss *httpapitest.Issuer, path string, form url.Values) response {
	t.Helper()
	return send(t, iss, http.MethodPost, iss.URL()+path, http.Header{"Content-Type": {formType}}, form.Encode())
}

func (r response) json(t testing.TB) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(r.body, &doc); err != nil {
		t.Fatalf("decode answer %q: %v", r.body, err)
	}
	return doc
}

func wantOAuthError(t testing.TB, r response, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Errorf("status = %d, want %d (body %s)", r.status, status, r.body)
	}
	if got := r.json(t)["error"]; got != code {
		t.Errorf("error = %v, want %q", got, code)
	}
	if ct := r.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if cc := r.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func wantTokens(t testing.TB, r response) map[string]any {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("token endpoint status = %d, want 200 (body %s)", r.status, r.body)
	}
	if cc := r.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store (RFC 6749 §5.1)", cc)
	}
	return r.json(t)
}

func codeForm(code, verifier string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {httpapitest.DefaultClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
}

func refreshForm(token string) url.Values {
	return url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {httpapitest.DefaultClientID},
		"refresh_token": {token},
	}
}

// browse plays the browser: it requests the authorization endpoint with q and
// returns the callback URL of the redirect.
func browse(t testing.TB, iss *httpapitest.Issuer, q url.Values) *url.URL {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	loc, err := iss.Authorize(ctx, iss.URL()+httpapitest.AuthorizePath+"?"+q.Encode())
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse Location %q: %v", loc, err)
	}
	return u
}

func authorizeCode(t testing.TB, iss *httpapitest.Issuer, extra url.Values) string {
	t.Helper()
	code := browse(t, iss, authParams(extra)).Query().Get("code")
	if code == "" {
		t.Fatal("the authorization redirect has no code")
	}
	return code
}

// login runs the whole flow with the defaults and returns the token response.
func login(t testing.TB, iss *httpapitest.Issuer, extra url.Values) map[string]any {
	t.Helper()
	return wantTokens(t, postForm(t, iss, httpapitest.TokenPath, codeForm(authorizeCode(t, iss, extra), verifier)))
}

func claimsOf(t testing.TB, token any) map[string]any {
	t.Helper()
	s, ok := token.(string)
	if !ok {
		t.Fatalf("id_token = %v, want a string", token)
	}
	_, payload, _, _, err := parts(s)
	if err != nil {
		t.Fatalf("parse ID token: %v", err)
	}
	return payload
}

func str(v any) string { s, _ := v.(string); return s }

func TestIssuerDiscoveryAdvertisesTheFlowEndpoints(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	doc := fetchDiscovery(t, iss)
	for member, path := range map[string]string{
		"authorization_endpoint": httpapitest.AuthorizePath,
		"token_endpoint":         httpapitest.TokenPath,
		"revocation_endpoint":    httpapitest.RevokePath,
	} {
		if got, want := doc[member], iss.URL()+path; got != want {
			t.Errorf("%s = %v, want %q", member, got, want)
		}
	}
	if got := fmt.Sprint(doc["code_challenge_methods_supported"]); got != "[S256]" {
		t.Errorf("code_challenge_methods_supported = %s, want [S256]", got)
	}
	if got := fmt.Sprint(doc["id_token_signing_alg_values_supported"]); got != "[RS256 PS256 ES256]" {
		t.Errorf("id_token_signing_alg_values_supported = %s, want [RS256 PS256 ES256]", got)
	}
	if _, ok := doc["authorization_response_iss_parameter_supported"]; ok {
		t.Error("the document advertises the iss parameter although the provider does not send it")
	}

	iss.Configure(func(b *httpapitest.Behavior) { b.IssParameter = true })
	if got := fetchDiscovery(t, iss)["authorization_response_iss_parameter_supported"]; got != true {
		t.Errorf("authorization_response_iss_parameter_supported = %v, want true while IssParameter is set", got)
	}
}

func TestIssuerDiscoveryEditsForTheLoginFaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		edit  func(doc map[string]any)
		check func(t *testing.T, doc map[string]any)
	}{
		{"HTTPEndpoint turns the member into an http URL", httpapitest.HTTPEndpoint("token_endpoint"), func(t *testing.T, doc map[string]any) {
			if got := str(doc["token_endpoint"]); !strings.HasPrefix(got, "http://127.0.0.1:") || !strings.HasSuffix(got, httpapitest.TokenPath) {
				t.Errorf("token_endpoint = %q, want http://127.0.0.1:<port>/token", got)
			}
			if got := str(doc["authorization_endpoint"]); !strings.HasPrefix(got, "https://") {
				t.Errorf("authorization_endpoint = %q, want it untouched", got)
			}
		}},
		{"HTTPEndpoint of an absent member changes nothing", httpapitest.HTTPEndpoint("no_such_endpoint"), func(t *testing.T, doc map[string]any) {
			if _, ok := doc["no_such_endpoint"]; ok {
				t.Error("HTTPEndpoint added a member")
			}
		}},
		{"PlainChallengeOnly lists plain and not S256", httpapitest.PlainChallengeOnly, func(t *testing.T, doc map[string]any) {
			if got := fmt.Sprint(doc["code_challenge_methods_supported"]); got != "[plain]" {
				t.Errorf("code_challenge_methods_supported = %s, want [plain]", got)
			}
		}},
		{"NoChallengeMethods removes the member", httpapitest.NoChallengeMethods, func(t *testing.T, doc map[string]any) {
			if _, ok := doc["code_challenge_methods_supported"]; ok {
				t.Error("code_challenge_methods_supported is still present")
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t)
			iss.SetDiscovery(tt.edit)
			tt.check(t, fetchDiscovery(t, iss))
		})
	}
}

func TestIssuerAuthorizeRedirectsToTheCallbackWithCodeAndState(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	q := authParams(url.Values{"max_age": {"600"}, "prompt": {"login"}})
	u := browse(t, iss, q)
	if got := u.Scheme + "://" + u.Host + u.Path; got != redirectURI {
		t.Errorf("redirected to %q, want %q", got, redirectURI)
	}
	if got := u.Query().Get("state"); got != "state-1" {
		t.Errorf("state = %q, want the one sent", got)
	}
	if got := u.Query().Get("code"); len(got) != 43 {
		t.Errorf("code = %d characters, want 43 (32 random bytes, base64url)", len(got))
	}
	if u.Query().Has("iss") {
		t.Error("the redirect has iss although the provider does not send it")
	}

	reqs := iss.AuthorizeRequests()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d authorization requests, want 1", len(reqs))
	}
	if reqs[0].Outcome != "code" || !reqs[0].AuthTime.Equal(now) {
		t.Errorf("recorded outcome %q, auth time %v, want code and %v", reqs[0].Outcome, reqs[0].AuthTime, now)
	}
	for name, want := range q {
		if got := reqs[0].Query[name]; !slices.Equal(got, want) {
			t.Errorf("recorded %s = %v, want %v", name, got, want)
		}
	}
	if len(reqs[0].Query) != len(q) {
		t.Errorf("recorded %d parameters, want %d", len(reqs[0].Query), len(q))
	}
	// The copy is the test's own.
	reqs[0].Query.Set("state", "changed")
	if got := iss.AuthorizeRequests()[0].Query.Get("state"); got != "state-1" {
		t.Errorf("recorded state = %q after the test changed its copy, want state-1", got)
	}
}

func TestIssuerAuthorizeKeepsTheQueryOfTheRedirectURIAndSendsIss(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		b       httpapitest.Behavior
		wantIss string // "" means no iss parameter
	}{
		{"no iss by default", httpapitest.Behavior{}, ""},
		{"IssParameter sends the issuer", httpapitest.Behavior{IssParameter: true}, "ISSUER"},
		{"IssValue sends another value", httpapitest.Behavior{IssValue: "https://evil.example"}, "https://evil.example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			iss.Configure(func(b *httpapitest.Behavior) { *b = tt.b })
			u := browse(t, iss, authParams(url.Values{"redirect_uri": {redirectURI + "?keep=1"}}))
			if u.Query().Get("keep") != "1" || u.Query().Get("code") == "" {
				t.Errorf("redirect query = %v, want keep=1 and a code", u.Query())
			}
			want := tt.wantIss
			if want == "ISSUER" {
				want = iss.URL()
			}
			if got := u.Query().Get("iss"); got != want {
				t.Errorf("iss = %q, want %q", got, want)
			}
		})
	}
}

func TestIssuerAuthorizeErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		extra     url.Values
		behavior  httpapitest.Behavior
		wantCode  string // the error of the redirect; "" means a 400 page and no redirect
		wantState bool
	}{
		{name: "unknown client is refused without a redirect", extra: url.Values{"client_id": {"someone-else"}}},
		{name: "redirect URI with a host name is refused without a redirect", extra: url.Values{"redirect_uri": {"http://localhost:43210/callback"}}},
		{name: "https redirect URI is refused without a redirect", extra: url.Values{"redirect_uri": {"https://127.0.0.1:43210/callback"}}},
		{name: "remote redirect URI is refused without a redirect", extra: url.Values{"redirect_uri": {"http://203.0.113.9/callback"}}},
		{name: "redirect URI with a fragment is refused without a redirect", extra: url.Values{"redirect_uri": {redirectURI + "#x"}}},
		{name: "missing redirect URI is refused without a redirect", extra: url.Values{"redirect_uri": nil}},
		{name: "repeated client ID is refused without a redirect", extra: url.Values{"client_id": {httpapitest.DefaultClientID, httpapitest.DefaultClientID}}},
		{name: "response type token", extra: url.Values{"response_type": {"token"}}, wantCode: "unsupported_response_type", wantState: true},
		{name: "scope without openid", extra: url.Values{"scope": {"profile"}}, wantCode: "invalid_scope", wantState: true},
		{name: "missing challenge", extra: url.Values{"code_challenge": nil}, wantCode: "invalid_request", wantState: true},
		{name: "challenge that is too short", extra: url.Values{"code_challenge": {"short"}}, wantCode: "invalid_request", wantState: true},
		{name: "plain challenge method", extra: url.Values{"code_challenge_method": {"plain"}}, wantCode: "invalid_request", wantState: true},
		{name: "missing challenge method", extra: url.Values{"code_challenge_method": nil}, wantCode: "invalid_request", wantState: true},
		{name: "repeated state", extra: url.Values{"state": {"a", "b"}}, wantCode: "invalid_request", wantState: true},
		{name: "unknown parameter sent twice", extra: url.Values{"extra": {"a", "b"}}, wantCode: "invalid_request", wantState: true},
		{name: "negative max_age", extra: url.Values{"max_age": {"-1"}}, wantCode: "invalid_request", wantState: true},
		{name: "max_age that is not a number", extra: url.Values{"max_age": {"soon"}}, wantCode: "invalid_request", wantState: true},
		{name: "a provider error", behavior: httpapitest.Behavior{AuthorizeError: "access_denied"}, wantCode: "access_denied", wantState: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			iss.Configure(func(b *httpapitest.Behavior) { *b = tt.behavior; b.ErrorDescription = canary })
			q := authParams(tt.extra)
			r := send(t, iss, http.MethodGet, iss.URL()+httpapitest.AuthorizePath+"?"+q.Encode(), nil, "")
			reqs := iss.AuthorizeRequests()
			if len(reqs) != 1 || reqs[0].AuthTime != (time.Time{}) {
				t.Fatalf("recorded %+v, want one request with no auth time", reqs)
			}
			if tt.wantCode == "" {
				if r.status != http.StatusBadRequest || r.header.Get("Location") != "" || reqs[0].Outcome != "refused" {
					t.Errorf("status %d, Location %q, outcome %q, want 400, none and refused", r.status, r.header.Get("Location"), reqs[0].Outcome)
				}
				return
			}
			if r.status != http.StatusFound || reqs[0].Outcome != tt.wantCode {
				t.Fatalf("status %d, outcome %q, want 302 and %q", r.status, reqs[0].Outcome, tt.wantCode)
			}
			u, err := url.Parse(r.header.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if got := u.Query().Get("error"); got != tt.wantCode || u.Query().Has("code") {
				t.Errorf("error = %q, code present %t, want %q and no code", got, u.Query().Has("code"), tt.wantCode)
			}
			if got := u.Query().Get("error_description"); got != canary {
				t.Errorf("error_description = %q, want the configured one", got)
			}
			if tt.wantState && u.Query().Get("state") == "" {
				t.Error("the error redirect has no state")
			}
		})
	}
}

func TestIssuerAuthorizeHelperReportsAnythingButARedirect(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()
	_, err := iss.Authorize(ctx, iss.URL()+httpapitest.AuthorizePath+"?"+authParams(url.Values{"client_id": {"x"}}).Encode())
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("Authorize of an unknown client: %v, want an error naming 400", err)
	}
	if r := send(t, iss, http.MethodPost, iss.URL()+httpapitest.AuthorizePath, nil, ""); r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != http.MethodGet {
		t.Errorf("POST authorize = %d (Allow %q), want 405 (GET)", r.status, r.header.Get("Allow"))
	}
}

func TestIssuerCodeGrantReturnsTokensWithNonceAndAuthTime(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	got := login(t, iss, nil)
	if got["token_type"] != "Bearer" || str(got["access_token"]) == "" || str(got["refresh_token"]) == "" {
		t.Errorf("response members %v, want Bearer, an access token and a refresh token", slices.Sorted(maps.Keys(got)))
	}
	idToken := str(got["id_token"])
	if err := verify(fetchJWKS(t, iss), idToken); err != nil {
		t.Fatalf("the ID token does not verify against the JWKS: %v", err)
	}
	claims := claimsOf(t, idToken)
	want := map[string]any{
		"iss":       iss.URL(),
		"aud":       httpapitest.DefaultClientID,
		"sub":       "test-subject",
		"nonce":     "nonce-1",
		"iat":       float64(now.Unix()),
		"exp":       float64(now.Add(time.Hour).Unix()),
		"auth_time": float64(now.Unix()),
	}
	for k, v := range want {
		if claims[k] != v {
			t.Errorf("claim %s = %v, want %v", k, claims[k], v)
		}
	}
	if state := iss.RefreshTokenState(str(got["refresh_token"])); state != httpapitest.TokenCurrent {
		t.Errorf("refresh token state = %q, want current", state)
	}
	reqs := iss.TokenRequests()
	if len(reqs) != 1 || reqs[0].Grant != httpapitest.GrantCode || reqs[0].ClientID != httpapitest.DefaultClientID ||
		reqs[0].RedirectURI != redirectURI || reqs[0].Outcome != "ok" {
		t.Fatalf("recorded %+v, want one authorization_code request that succeeded", reqs)
	}
	if want := []string{"client_id", "code", "code_verifier", "grant_type", "redirect_uri"}; !slices.Equal(reqs[0].Params, want) {
		t.Errorf("recorded parameters %v, want %v", reqs[0].Params, want)
	}
}

func TestIssuerSubjectOfTheLoginIsConfigurable(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	iss.Configure(func(b *httpapitest.Behavior) { b.Subject = "another-person" })
	if got := claimsOf(t, login(t, iss, nil)["id_token"])["sub"]; got != "another-person" {
		t.Errorf("sub = %v, want another-person", got)
	}
}

func TestIssuerChecksThePKCEVerifier(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		verifier string
		wantCode string // "" means success
		status   int
	}{
		{"the right verifier", verifier, "", http.StatusOK},
		{"another verifier of the right form", otherVerifier, "invalid_grant", http.StatusBadRequest},
		{"the challenge itself used as the verifier", challengeOf(verifier), "invalid_grant", http.StatusBadRequest},
		{"a verifier that is too short", "short", "invalid_grant", http.StatusBadRequest},
		{"a verifier that is too long", strings.Repeat("a", 129), "invalid_grant", http.StatusBadRequest},
		{"a verifier with a character outside the unreserved set", strings.Repeat("a", 42) + "+", "invalid_grant", http.StatusBadRequest},
		{"no verifier", "", "invalid_request", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			r := postForm(t, iss, httpapitest.TokenPath, codeForm(authorizeCode(t, iss, nil), tt.verifier))
			if tt.wantCode == "" {
				wantTokens(t, r)
				return
			}
			wantOAuthError(t, r, tt.status, tt.wantCode)
			if reqs := iss.TokenRequests(); len(reqs) != 1 || reqs[0].Outcome != tt.wantCode {
				t.Errorf("recorded %+v, want one request with outcome %q", reqs, tt.wantCode)
			}
		})
	}
}

func TestIssuerCodeIsSingleUseAndAFailedTryBurnsIt(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)

	code := authorizeCode(t, iss, nil)
	first := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, codeForm(code, verifier)))
	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, codeForm(code, verifier)), http.StatusBadRequest, "invalid_grant")
	// RFC 6749 §4.1.2: the second use also takes back what the first one issued.
	if state := iss.RefreshTokenState(str(first["refresh_token"])); state != httpapitest.TokenRevoked {
		t.Errorf("refresh token after a code reuse = %q, want revoked", state)
	}

	burnt := authorizeCode(t, iss, nil)
	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, codeForm(burnt, otherVerifier)), http.StatusBadRequest, "invalid_grant")
	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, codeForm(burnt, verifier)), http.StatusBadRequest, "invalid_grant")

	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, codeForm("never-issued", verifier)), http.StatusBadRequest, "invalid_grant")
	if iss.TokenHits() != 4+1 {
		t.Errorf("TokenHits = %d, want 5", iss.TokenHits())
	}
}

func TestIssuerCodeIsBoundToClientRedirectURIAndTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		advance time.Duration
		edit    func(f url.Values)
		wantErr string // "" means success
		status  int
	}{
		{name: "used at once"},
		{name: "used after exactly ten minutes", advance: 10 * time.Minute},
		{name: "used after more than ten minutes", advance: 10*time.Minute + time.Second, wantErr: "invalid_grant", status: 400},
		{name: "another redirect URI", edit: func(f url.Values) { f.Set("redirect_uri", "http://127.0.0.1:1/callback") }, wantErr: "invalid_grant", status: 400},
		{name: "no redirect URI", edit: func(f url.Values) { f.Del("redirect_uri") }, wantErr: "invalid_request", status: 400},
		{name: "no code", edit: func(f url.Values) { f.Del("code") }, wantErr: "invalid_request", status: 400},
		{name: "another client", edit: func(f url.Values) { f.Set("client_id", "someone-else") }, wantErr: "invalid_client", status: 401},
		{name: "no client ID", edit: func(f url.Values) { f.Del("client_id") }, wantErr: "invalid_client", status: 401},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, clk := newProvider(t)
			code := authorizeCode(t, iss, nil)
			clk.Advance(tt.advance)
			form := codeForm(code, verifier)
			if tt.edit != nil {
				tt.edit(form)
			}
			r := postForm(t, iss, httpapitest.TokenPath, form)
			if tt.wantErr == "" {
				wantTokens(t, r)
				return
			}
			wantOAuthError(t, r, tt.status, tt.wantErr)
		})
	}
}

func TestIssuerTokenEndpointIsForPublicClientsWithParametersInTheBody(t *testing.T) {
	t.Parallel()
	good := func() url.Values { return refreshForm("x") }
	tests := []struct {
		name    string
		method  string
		path    string
		header  http.Header
		body    string
		status  int
		wantErr string
	}{
		{"client secret in the body", "POST", "", nil, func() string { f := good(); f.Set("client_secret", "s"); return f.Encode() }(), 401, "invalid_client"},
		{"client assertion in the body", "POST", "", nil, func() string { f := good(); f.Set("client_assertion", "s"); return f.Encode() }(), 401, "invalid_client"},
		{"HTTP basic authentication", "POST", "", http.Header{"Authorization": {"Basic Zm9vOmJhcg=="}}, good().Encode(), 401, "invalid_client"},
		{"parameters in the query", "POST", "?" + good().Encode(), nil, "", 400, "invalid_request"},
		{"a JSON body", "POST", "", http.Header{"Content-Type": {"application/json"}}, `{"grant_type":"refresh_token"}`, 400, "invalid_request"},
		{"a parameter sent twice", "POST", "", nil, good().Encode() + "&grant_type=refresh_token", 400, "invalid_request"},
		{"an unknown grant type", "POST", "", nil, func() string { f := good(); f.Set("grant_type", "password"); return f.Encode() }(), 400, "unsupported_grant_type"},
		{"no grant type", "POST", "", nil, func() string { f := good(); f.Del("grant_type"); return f.Encode() }(), 400, "unsupported_grant_type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			header := http.Header{"Content-Type": {formType}}
			for k, v := range tt.header {
				header[k] = v
			}
			r := send(t, iss, tt.method, iss.URL()+httpapitest.TokenPath+tt.path, header, tt.body)
			wantOAuthError(t, r, tt.status, tt.wantErr)
			if tt.status == 401 && r.header.Get("WWW-Authenticate") == "" {
				t.Error("a 401 has no WWW-Authenticate (RFC 6749 §5.2)")
			}
		})
	}

	iss, _ := newProvider(t)
	if r := send(t, iss, http.MethodGet, iss.URL()+httpapitest.TokenPath, nil, ""); r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != http.MethodPost {
		t.Errorf("GET token = %d (Allow %q), want 405 (POST)", r.status, r.header.Get("Allow"))
	}
}

func TestIssuerRefreshRotatesTheTokenAndReturnsAnIDToken(t *testing.T) {
	t.Parallel()
	iss, clk := newProvider(t)
	first := login(t, iss, nil)
	r1 := str(first["refresh_token"])

	clk.Advance(30 * time.Minute)
	second := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))
	r2 := str(second["refresh_token"])
	if r2 == "" || r2 == r1 {
		t.Fatalf("the refresh gave %q after %q, want a new token", r2, r1)
	}
	if iss.RefreshTokenState(r1) != httpapitest.TokenSpent || iss.RefreshTokenState(r2) != httpapitest.TokenCurrent {
		t.Errorf("states after the refresh: old %q, new %q, want spent and current", iss.RefreshTokenState(r1), iss.RefreshTokenState(r2))
	}
	idToken := str(second["id_token"])
	if err := verify(fetchJWKS(t, iss), idToken); err != nil {
		t.Fatalf("the refreshed ID token does not verify: %v", err)
	}
	claims := claimsOf(t, idToken)
	if claims["sub"] != "test-subject" || claims["iss"] != iss.URL() || claims["aud"] != httpapitest.DefaultClientID {
		t.Errorf("claims = %v, want the same iss, aud and sub", claims)
	}
	if claims["auth_time"] != float64(now.Unix()) || claims["iat"] != float64(now.Add(30*time.Minute).Unix()) {
		t.Errorf("auth_time %v, iat %v, want the login's time and the refresh's", claims["auth_time"], claims["iat"])
	}
	if _, ok := claims["nonce"]; ok {
		t.Error("the refreshed ID token has a nonce, which OIDC Core §12.2 says it need not")
	}

	// The chain goes on, and the old token stays unusable.
	third := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r2)))
	if str(third["refresh_token"]) == r2 {
		t.Error("the second refresh returned the token it was given")
	}
	reqs := iss.TokenRequests()
	if len(reqs) != 3 || reqs[1].Grant != httpapitest.GrantRefresh {
		t.Fatalf("recorded %+v, want a code grant and two refresh grants", reqs)
	}
	if want := []string{"client_id", "grant_type", "refresh_token"}; !slices.Equal(reqs[1].Params, want) {
		t.Errorf("recorded parameters %v, want %v", reqs[1].Params, want)
	}
}

func TestIssuerRefreshRequestIsChecked(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	for _, tt := range []struct {
		name    string
		edit    func(f url.Values)
		status  int
		wantErr string
	}{
		{"an unknown token", func(f url.Values) { f.Set("refresh_token", "never-issued") }, 400, "invalid_grant"},
		{"no token", func(f url.Values) { f.Del("refresh_token") }, 400, "invalid_request"},
		{"another client", func(f url.Values) { f.Set("client_id", "someone-else") }, 401, "invalid_client"},
	} {
		form := refreshForm(r1)
		tt.edit(form)
		wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, form), tt.status, tt.wantErr)
	}
	if state := iss.RefreshTokenState(r1); state != httpapitest.TokenCurrent {
		t.Errorf("state of the token after refusals that did not name it = %q, want current", state)
	}
	if state := iss.RefreshTokenState("never-issued"); state != httpapitest.TokenUnknown {
		t.Errorf("state of a token never issued = %q, want unknown", state)
	}
}

func TestIssuerReusingARotatedOutTokenRevokesTheWholeFamily(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	r2 := str(wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))["refresh_token"])
	r3 := str(wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r2)))["refresh_token"])

	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)), http.StatusBadRequest, "invalid_grant")
	for name, tok := range map[string]string{"r1": r1, "r2": r2, "r3": r3} {
		if state := iss.RefreshTokenState(tok); state != httpapitest.TokenRevoked {
			t.Errorf("%s after the reuse = %q, want revoked", name, state)
		}
	}
	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r3)), http.StatusBadRequest, "invalid_grant")

	// Another login is another family and is not touched.
	other := str(login(t, iss, nil)["refresh_token"])
	if state := iss.RefreshTokenState(other); state != httpapitest.TokenCurrent {
		t.Errorf("a token of another family = %q, want current", state)
	}
}

func TestIssuerRevocationRevokesTheFamily(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	r2 := str(wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))["refresh_token"])

	form := url.Values{"token": {r2}, "token_type_hint": {"refresh_token"}, "client_id": {httpapitest.DefaultClientID}}
	r := postForm(t, iss, httpapitest.RevokePath, form)
	if r.status != http.StatusOK {
		t.Fatalf("revocation status = %d, want 200", r.status)
	}
	for name, tok := range map[string]string{"r1": r1, "r2": r2} {
		if state := iss.RefreshTokenState(tok); state != httpapitest.TokenRevoked {
			t.Errorf("%s after the revocation = %q, want revoked", name, state)
		}
	}
	wantOAuthError(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r2)), http.StatusBadRequest, "invalid_grant")

	// RFC 7009 §2.2: an unknown or already revoked token is a 200 as well.
	for _, tok := range []string{r2, "never-issued"} {
		if r := postForm(t, iss, httpapitest.RevokePath, url.Values{"token": {tok}, "client_id": {httpapitest.DefaultClientID}}); r.status != http.StatusOK {
			t.Errorf("revoking %q = %d, want 200", tok, r.status)
		}
	}
	reqs := iss.RevokeRequests()
	if len(reqs) != 3 || reqs[0].Hint != "refresh_token" || reqs[0].ClientID != httpapitest.DefaultClientID || reqs[0].Outcome != "ok" {
		t.Fatalf("recorded %+v, want three revocations, the first with the hint and the client", reqs)
	}
	if want := []string{"client_id", "token", "token_type_hint"}; !slices.Equal(reqs[0].Params, want) {
		t.Errorf("recorded parameters %v, want %v", reqs[0].Params, want)
	}
	if reqs[2].Hint != "" {
		t.Errorf("hint of the third = %q, want none", reqs[2].Hint)
	}
}

func TestIssuerRevocationOfASpentTokenRevokesTheFamilyToo(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	r2 := str(wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))["refresh_token"])
	postForm(t, iss, httpapitest.RevokePath, url.Values{"token": {r1}, "client_id": {httpapitest.DefaultClientID}})
	if state := iss.RefreshTokenState(r2); state != httpapitest.TokenRevoked {
		t.Errorf("current token after revoking a spent one = %q, want revoked", state)
	}
}

func TestIssuerRevocationRequestIsChecked(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	tests := []struct {
		name    string
		form    url.Values
		status  int
		wantErr string
	}{
		{"no token", url.Values{"client_id": {httpapitest.DefaultClientID}}, 400, "invalid_request"},
		{"unknown hint", url.Values{"token": {r1}, "token_type_hint": {"id_token"}, "client_id": {httpapitest.DefaultClientID}}, 400, "unsupported_token_type"},
		{"another client", url.Values{"token": {r1}, "client_id": {"someone-else"}}, 401, "invalid_client"},
		{"client secret", url.Values{"token": {r1}, "client_id": {httpapitest.DefaultClientID}, "client_secret": {"s"}}, 401, "invalid_client"},
	}
	for _, tt := range tests {
		wantOAuthError(t, postForm(t, iss, httpapitest.RevokePath, tt.form), tt.status, tt.wantErr)
	}
	if state := iss.RefreshTokenState(r1); state != httpapitest.TokenCurrent {
		t.Errorf("token after refused revocations = %q, want current", state)
	}
	if r := send(t, iss, http.MethodGet, iss.URL()+httpapitest.RevokePath, nil, ""); r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != http.MethodPost {
		t.Errorf("GET revoke = %d (Allow %q), want 405 (POST)", r.status, r.header.Get("Allow"))
	}
	if got := iss.RevokeRequests(); len(got) != len(tests) {
		t.Errorf("recorded %d revocation requests, want %d", len(got), len(tests))
	}
}

func TestIssuerBehaviorChangesTheRefreshPolicy(t *testing.T) {
	t.Parallel()
	t.Run("NoRefreshToken gives no refresh token with the code", func(t *testing.T) {
		t.Parallel()
		iss, _ := newProvider(t)
		iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
		got := login(t, iss, nil)
		if _, ok := got["refresh_token"]; ok || str(got["id_token"]) == "" {
			t.Errorf("members %v, want an ID token and no refresh token", slices.Sorted(maps.Keys(got)))
		}
	})
	t.Run("NoRotation keeps the token and returns no new one", func(t *testing.T) {
		t.Parallel()
		iss, _ := newProvider(t)
		iss.Configure(func(b *httpapitest.Behavior) { b.NoRotation = true })
		r1 := str(login(t, iss, nil)["refresh_token"])
		for range 2 {
			got := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))
			if _, ok := got["refresh_token"]; ok {
				t.Error("the refresh returned a refresh token")
			}
		}
		if state := iss.RefreshTokenState(r1); state != httpapitest.TokenCurrent {
			t.Errorf("token = %q, want current", state)
		}
	})
	t.Run("NoRefreshIDToken returns no ID token at a refresh", func(t *testing.T) {
		t.Parallel()
		iss, _ := newProvider(t)
		iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshIDToken = true })
		got := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(str(login(t, iss, nil)["refresh_token"]))))
		if _, ok := got["id_token"]; ok || str(got["refresh_token"]) == "" {
			t.Errorf("members %v, want a refresh token and no ID token", slices.Sorted(maps.Keys(got)))
		}
	})
	t.Run("RefreshKeepsNonce puts the nonce in the refreshed ID token", func(t *testing.T) {
		t.Parallel()
		iss, _ := newProvider(t)
		iss.Configure(func(b *httpapitest.Behavior) { b.RefreshKeepsNonce = true })
		got := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(str(login(t, iss, nil)["refresh_token"]))))
		if n := claimsOf(t, got["id_token"])["nonce"]; n != "nonce-1" {
			t.Errorf("nonce = %v, want nonce-1", n)
		}
	})
}

func TestIssuerAuthTimeFollowsTheLoginTheTestSets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		loginAgo time.Duration // SetLoginTime(now - loginAgo) when not 0
		extra    url.Values
		noReauth bool
		wantAgo  time.Duration // the auth_time is now - wantAgo
	}{
		{name: "the first authorization logs the person in at the clock"},
		{name: "SetLoginTime sets auth_time", loginAgo: 30 * time.Minute, wantAgo: 30 * time.Minute},
		{name: "max_age=0 logs in again", loginAgo: 30 * time.Minute, extra: url.Values{"max_age": {"0"}}},
		{name: "prompt=login logs in again", loginAgo: 30 * time.Minute, extra: url.Values{"prompt": {"login"}}},
		{name: "prompt=none login keeps the login", loginAgo: 30 * time.Minute, extra: url.Values{"prompt": {"none"}}, wantAgo: 30 * time.Minute},
		{name: "a max_age above the login's age keeps it", loginAgo: 5 * time.Minute, extra: url.Values{"max_age": {"600"}}, wantAgo: 5 * time.Minute},
		{name: "a max_age equal to the login's age keeps it", loginAgo: 10 * time.Minute, extra: url.Values{"max_age": {"600"}}, wantAgo: 10 * time.Minute},
		{name: "a max_age below the login's age logs in again", loginAgo: 15 * time.Minute, extra: url.Values{"max_age": {"600"}}},
		{name: "NoReauthentication ignores max_age=0", loginAgo: 30 * time.Minute, extra: url.Values{"max_age": {"0"}}, noReauth: true, wantAgo: 30 * time.Minute},
		{name: "NoReauthentication ignores prompt=login", loginAgo: 30 * time.Minute, extra: url.Values{"prompt": {"login"}}, noReauth: true, wantAgo: 30 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			iss.Configure(func(b *httpapitest.Behavior) { b.NoReauthentication = tt.noReauth })
			if tt.loginAgo != 0 {
				iss.SetLoginTime(now.Add(-tt.loginAgo))
			}
			got := login(t, iss, tt.extra)
			want := now.Add(-tt.wantAgo)
			if at := claimsOf(t, got["id_token"])["auth_time"]; at != float64(want.Unix()) {
				t.Errorf("auth_time = %v, want %d (%v)", at, want.Unix(), want)
			}
			if at := iss.AuthorizeRequests()[0].AuthTime; !at.Equal(want) {
				t.Errorf("recorded auth time = %v, want %v", at, want)
			}
		})
	}
}

func TestIssuerKeepsTheLoginAcrossAuthorizationsAndAClockThatMoves(t *testing.T) {
	t.Parallel()
	iss, clk := newProvider(t)
	login(t, iss, nil)
	clk.Advance(20 * time.Minute)
	if at := claimsOf(t, login(t, iss, nil)["id_token"])["auth_time"]; at != float64(now.Unix()) {
		t.Errorf("auth_time of the second login = %v, want the first one's %d: the person has a session", at, now.Unix())
	}
	later := claimsOf(t, login(t, iss, url.Values{"max_age": {"0"}})["id_token"])
	if later["auth_time"] != float64(now.Add(20*time.Minute).Unix()) {
		t.Errorf("auth_time after max_age=0 = %v, want the clock's", later["auth_time"])
	}
}

func TestIssuerIDTokenFaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		fault      httpapitest.IDTokenFault
		wantClaims map[string]any
		absent     []string
		noToken    bool
		unverified bool
		wantAlg    string
	}{
		{name: "no ID token", fault: httpapitest.IDTokenFault{Omit: true}, noToken: true},
		{name: "wrong iss", fault: httpapitest.IDTokenFault{Claims: map[string]any{"iss": "https://other.example"}}, wantClaims: map[string]any{"iss": "https://other.example"}},
		{name: "wrong aud", fault: httpapitest.IDTokenFault{Claims: map[string]any{"aud": "another-client"}}, wantClaims: map[string]any{"aud": "another-client"}},
		{name: "wrong nonce", fault: httpapitest.IDTokenFault{Claims: map[string]any{"nonce": "wrong"}}, wantClaims: map[string]any{"nonce": "wrong"}},
		{name: "wrong sub", fault: httpapitest.IDTokenFault{Claims: map[string]any{"sub": "another-person"}}, wantClaims: map[string]any{"sub": "another-person"}},
		{name: "no nonce", fault: httpapitest.IDTokenFault{Claims: map[string]any{"nonce": nil}}, absent: []string{"nonce"}},
		{name: "no auth_time", fault: httpapitest.IDTokenFault{Claims: map[string]any{"auth_time": nil}}, absent: []string{"auth_time"}},
		{name: "expired", fault: httpapitest.IDTokenFault{Claims: map[string]any{"exp": now.Add(-time.Minute).Unix()}}, wantClaims: map[string]any{"exp": float64(now.Add(-time.Minute).Unix())}},
		{name: "signed by a key the JWKS does not list", fault: httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithUnlistedKey()}}, unverified: true},
		{name: "another algorithm", fault: httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithAlg(httpapitest.ES256)}}, wantAlg: httpapitest.ES256},
		{name: "alg none", fault: httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature(nil)}}, unverified: true, wantAlg: "none"},
	}
	for _, tt := range tests {
		for _, grant := range []httpapitest.Grant{httpapitest.GrantCode, httpapitest.GrantRefresh} {
			t.Run(fmt.Sprintf("%s at the %s grant", tt.name, grant), func(t *testing.T) {
				t.Parallel()
				iss, _ := newProvider(t)
				iss.Configure(func(b *httpapitest.Behavior) { b.RefreshKeepsNonce = true })
				fault := tt.fault
				iss.SetIDTokenFault(grant, &fault)
				var got map[string]any
				if grant == httpapitest.GrantCode {
					got = login(t, iss, nil)
				} else {
					clean := login(t, iss, nil)
					if err := verify(fetchJWKS(t, iss), str(clean["id_token"])); err != nil {
						t.Fatalf("the fault of the refresh grant changed the code grant's token: %v", err)
					}
					got = wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(str(clean["refresh_token"]))))
				}
				if tt.noToken {
					if _, ok := got["id_token"]; ok {
						t.Fatal("the answer has an ID token")
					}
					return
				}
				idToken := str(got["id_token"])
				claims := claimsOf(t, idToken)
				for k, want := range tt.wantClaims {
					if claims[k] != want {
						t.Errorf("claim %s = %v, want %v", k, claims[k], want)
					}
				}
				for _, k := range tt.absent {
					if v, ok := claims[k]; ok {
						t.Errorf("claim %s = %v, want it absent", k, v)
					}
				}
				header, _, _, _, _ := parts(idToken)
				if tt.wantAlg != "" && header["alg"] != tt.wantAlg {
					t.Errorf("alg = %v, want %s", header["alg"], tt.wantAlg)
				}
				if err := verify(fetchJWKS(t, iss), idToken); (err != nil) != tt.unverified {
					t.Errorf("verify = %v, want a failure: %t", err, tt.unverified)
				}
			})
		}
	}
}

func TestIssuerIDTokenFaultRawIsTheTokenOfTheAnswerWhateverElseTheFaultSays(t *testing.T) {
	t.Parallel()
	const raw = "not.a.signed-token"
	tests := []struct {
		name  string
		fault httpapitest.IDTokenFault
		want  any // the id_token member of the answer; nil: absent
	}{
		{name: "Raw alone", fault: httpapitest.IDTokenFault{Raw: raw}, want: raw},
		{name: "Raw wins over Claims and Options", want: raw, fault: httpapitest.IDTokenFault{
			Raw: raw, Claims: map[string]any{"sub": "ignored"}, Options: []httpapitest.MintOption{httpapitest.WithAlg(httpapitest.ES256)},
		}},
		{name: "Omit wins over Raw", fault: httpapitest.IDTokenFault{Raw: raw, Omit: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			fault := tt.fault
			iss.SetIDTokenFault(httpapitest.GrantCode, &fault)
			got := login(t, iss, nil)
			if v, present := got["id_token"]; present != (tt.want != nil) || (present && v != tt.want) {
				t.Errorf("id_token = %v (present %t), want %v", v, present, tt.want)
			}
			if str(got["access_token"]) == "" {
				t.Error("the answer has no access_token: the rest of the answer must stay a valid token response")
			}
		})
	}
	t.Run("an empty Raw changes nothing", func(t *testing.T) {
		t.Parallel()
		iss, _ := newProvider(t)
		iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{})
		if got := claimsOf(t, login(t, iss, nil)["id_token"])["sub"]; got != "test-subject" {
			t.Errorf("sub = %v, want test-subject: an empty Raw is no raw token", got)
		}
	})
}

func TestIssuerIDTokenFaultIsPerGrantAndCanBeRemoved(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	fault := httpapitest.IDTokenFault{Claims: map[string]any{"sub": "faulty"}}
	iss.SetIDTokenFault(httpapitest.GrantCode, &fault)
	fault.Claims["sub"] = "changed after the call" // the issuer copied it

	first := login(t, iss, nil)
	if got := claimsOf(t, first["id_token"])["sub"]; got != "faulty" {
		t.Errorf("sub at the code grant = %v, want faulty", got)
	}
	refreshed := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(str(first["refresh_token"]))))
	if got := claimsOf(t, refreshed["id_token"])["sub"]; got != "test-subject" {
		t.Errorf("sub at the refresh grant = %v, want test-subject: the fault is for the code grant", got)
	}
	iss.SetIDTokenFault(httpapitest.GrantCode, nil)
	if got := claimsOf(t, login(t, iss, nil)["id_token"])["sub"]; got != "test-subject" {
		t.Errorf("sub after the fault was removed = %v, want test-subject", got)
	}
}

func TestIssuerOverridesForceAFailureAtEachEndpoint(t *testing.T) {
	t.Parallel()
	post := func(t *testing.T, iss *httpapitest.Issuer, path string) response {
		return postForm(t, iss, path, url.Values{"client_id": {httpapitest.DefaultClientID}, "token": {"x"}})
	}
	tests := []struct {
		name    string
		path    string
		handler func(iss *httpapitest.Issuer) http.Handler
		request func(t *testing.T, iss *httpapitest.Issuer) response
		check   func(t *testing.T, r response)
	}{
		{"token endpoint answers invalid_grant", httpapitest.TokenPath,
			func(*httpapitest.Issuer) http.Handler { return httpapitest.OAuthError(400, "invalid_grant", canary) },
			func(t *testing.T, iss *httpapitest.Issuer) response { return post(t, iss, httpapitest.TokenPath) },
			func(t *testing.T, r response) {
				wantOAuthError(t, r, http.StatusBadRequest, "invalid_grant")
				if got := r.json(t)["error_description"]; got != canary {
					t.Errorf("error_description = %v, want the canary", got)
				}
			}},
		{"token endpoint answers server_error", httpapitest.TokenPath,
			func(*httpapitest.Issuer) http.Handler { return httpapitest.OAuthError(500, "server_error", "") },
			func(t *testing.T, iss *httpapitest.Issuer) response { return post(t, iss, httpapitest.TokenPath) },
			func(t *testing.T, r response) {
				wantOAuthError(t, r, http.StatusInternalServerError, "server_error")
				if _, ok := r.json(t)["error_description"]; ok {
					t.Error("an error_description appeared without one configured")
				}
			}},
		{"token endpoint redirects", httpapitest.TokenPath,
			func(iss *httpapitest.Issuer) http.Handler {
				return http.RedirectHandler(iss.URL()+httpapitest.JWKSPath, http.StatusTemporaryRedirect)
			},
			func(t *testing.T, iss *httpapitest.Issuer) response { return post(t, iss, httpapitest.TokenPath) },
			func(t *testing.T, r response) {
				if r.status != http.StatusTemporaryRedirect || !strings.HasSuffix(r.header.Get("Location"), httpapitest.JWKSPath) {
					t.Errorf("status %d, Location %q, want 307 to the JWKS", r.status, r.header.Get("Location"))
				}
			}},
		{"revocation endpoint answers server_error", httpapitest.RevokePath,
			func(*httpapitest.Issuer) http.Handler {
				return httpapitest.OAuthError(503, "temporarily_unavailable", "")
			},
			func(t *testing.T, iss *httpapitest.Issuer) response { return post(t, iss, httpapitest.RevokePath) },
			func(t *testing.T, r response) {
				wantOAuthError(t, r, http.StatusServiceUnavailable, "temporarily_unavailable")
			}},
		{"authorization endpoint redirects away", httpapitest.AuthorizePath,
			func(*httpapitest.Issuer) http.Handler {
				return http.RedirectHandler("http://127.0.0.1:1/elsewhere", http.StatusFound)
			},
			func(t *testing.T, iss *httpapitest.Issuer) response {
				return send(t, iss, http.MethodGet, iss.URL()+httpapitest.AuthorizePath+"?"+authParams(nil).Encode(), nil, "")
			},
			func(t *testing.T, r response) {
				if r.status != http.StatusFound || r.header.Get("Location") != "http://127.0.0.1:1/elsewhere" {
					t.Errorf("status %d, Location %q, want the override's redirect", r.status, r.header.Get("Location"))
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, _ := newProvider(t)
			iss.Override(tt.path, tt.handler(iss))
			tt.check(t, tt.request(t, iss))
			hits := map[string]int{
				httpapitest.AuthorizePath: iss.AuthorizeHits(), httpapitest.TokenPath: iss.TokenHits(), httpapitest.RevokePath: iss.RevokeHits(),
			}
			if hits[tt.path] != 1 {
				t.Errorf("hits at %s = %d, want 1: an overridden path still counts", tt.path, hits[tt.path])
			}
			if len(iss.TokenRequests())+len(iss.RevokeRequests())+len(iss.AuthorizeRequests()) != 0 {
				t.Error("the issuer recorded a request that an override answered")
			}
			iss.Override(tt.path, nil)
			if tt.path == httpapitest.TokenPath {
				// The default handler is back: this form has no grant type.
				wantOAuthError(t, post(t, iss, tt.path), http.StatusBadRequest, "unsupported_grant_type")
			}
		})
	}
}

func TestIssuerOversizeBody(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	for _, path := range []string{httpapitest.TokenPath, httpapitest.DiscoveryPath, httpapitest.JWKSPath} {
		iss.Override(path, httpapitest.OversizeBody(2<<20))
	}
	r := postForm(t, iss, httpapitest.TokenPath, url.Values{})
	if r.status != http.StatusOK || len(r.body) < 2<<20 {
		t.Errorf("status %d with %d bytes, want 200 and at least 2 MiB", r.status, len(r.body))
	}
	var doc map[string]any
	if err := json.Unmarshal(r.body, &doc); err != nil {
		t.Errorf("the oversize body is not a JSON object: %v", err)
	}
	if _, _, body := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.DiscoveryPath); len(body) < 2<<20 {
		t.Errorf("oversize discovery document = %d bytes, want at least 2 MiB", len(body))
	}
}

// waitBound only makes a hang fail the test; no run waits for it.
const waitBound = 30 * time.Second

func waitFor(t testing.TB, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitBound):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// stallAt overrides path with a stall that tells the test when a request has
// reached it and when that request has been released.
func stallAt(iss *httpapitest.Issuer, path string) (entered, released <-chan struct{}) {
	in, out := make(chan struct{}, 1), make(chan struct{}, 1)
	signal := func(ch chan<- struct{}) {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	stall := iss.Stall()
	iss.Override(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signal(in)
		stall.ServeHTTP(w, r)
		signal(out)
	}))
	return in, out
}

func TestIssuerStallAnswersAsSlowAsTheContextLetsIt(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	// The request is cancelled only once the handler has it, so how long the
	// TLS handshake takes does not matter.
	stallOnce := func(path string) error {
		entered, released := stallAt(iss, path)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var (
			wg  sync.WaitGroup
			err error
		)
		wg.Go(func() {
			_, err = trySend(ctx, iss, http.MethodPost, iss.URL()+path, http.Header{"Content-Type": {formType}}, "")
		})
		waitFor(t, entered, "the request to reach the handler at "+path)
		cancel()
		wg.Wait()
		waitFor(t, released, "the handler at "+path+" to be released by the request's end")
		return err
	}
	for _, path := range []string{httpapitest.TokenPath, httpapitest.AuthorizePath, httpapitest.RevokePath} {
		if err := stallOnce(path); !errors.Is(err, context.Canceled) {
			t.Errorf("POST %s: %v, want the context's cancellation", path, err)
		}
	}
	if iss.TokenHits() != 1 || iss.AuthorizeHits() != 1 || iss.RevokeHits() != 1 {
		t.Errorf("hits = token %d, authorize %d, revoke %d, want 1 each", iss.TokenHits(), iss.AuthorizeHits(), iss.RevokeHits())
	}
}

func TestIssuerCloseFreesAStalledRequest(t *testing.T) {
	t.Parallel()
	var enteredAt time.Time // measures this test's own elapsed time only
	t.Run("a request that waits for ever", func(t *testing.T) {
		// Cleanups run last in, first out. Registered before the issuer, these
		// two run after it is closed: the request must be freed by the close,
		// not by the client giving up. t.Context would end just before the
		// cleanups run, so the request's context does not come from it.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)
		var wg sync.WaitGroup
		t.Cleanup(wg.Wait)
		iss, _ := newProvider(t)
		entered, _ := stallAt(iss, httpapitest.TokenPath)
		wg.Go(func() {
			_, _ = trySend(ctx, iss, http.MethodPost, iss.URL()+httpapitest.TokenPath, nil, "")
		})
		waitFor(t, entered, "the request to reach the handler")
		enteredAt = time.Now()
	})
	if elapsed := time.Since(enteredAt); elapsed > 10*time.Second {
		t.Errorf("closing the issuer took %v: the stalled handler was not released", elapsed)
	}
}

func TestIssuerCountsEveryEndpoint(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	if iss.AuthorizeHits()+iss.TokenHits()+iss.RevokeHits() != 0 {
		t.Fatal("a new issuer has hits")
	}
	code := authorizeCode(t, iss, nil)                                                                              // authorize 1
	send(t, iss, http.MethodGet, iss.URL()+httpapitest.AuthorizePath+"?client_id=x", nil, "")                       // authorize 2, refused
	r1 := str(wantTokens(t, postForm(t, iss, httpapitest.TokenPath, codeForm(code, verifier)))["refresh_token"])    // token 1
	wantTokens(t, postForm(t, iss, httpapitest.TokenPath, refreshForm(r1)))                                         // token 2
	send(t, iss, http.MethodGet, iss.URL()+httpapitest.TokenPath, nil, "")                                          // token 3, wrong method
	postForm(t, iss, httpapitest.RevokePath, url.Values{"token": {r1}, "client_id": {httpapitest.DefaultClientID}}) // revoke 1
	if iss.AuthorizeHits() != 2 || iss.TokenHits() != 3 || iss.RevokeHits() != 1 {
		t.Errorf("hits = authorize %d, token %d, revoke %d, want 2, 3 and 1", iss.AuthorizeHits(), iss.TokenHits(), iss.RevokeHits())
	}
	if iss.DiscoveryHits() != 0 || iss.JWKSHits() != 0 {
		t.Errorf("hits = discovery %d, jwks %d, want 0 and 0", iss.DiscoveryHits(), iss.JWKSHits())
	}
	if len(iss.AuthorizeRequests()) != 2 || len(iss.TokenRequests()) != 2 || len(iss.RevokeRequests()) != 1 {
		t.Errorf("recorded %d, %d and %d requests, want 2, 2 and 1 (a wrong method is counted, not recorded)",
			len(iss.AuthorizeRequests()), len(iss.TokenRequests()), len(iss.RevokeRequests()))
	}
}

func TestIssuerAtMostOneOfTwoConcurrentUsesOfACodeSucceeds(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	code := authorizeCode(t, iss, nil)
	const callers = 6
	results := make([]response, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for n := range callers {
		wg.Go(func() {
			<-start
			ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
			defer cancel()
			r, err := trySend(ctx, iss, http.MethodPost, iss.URL()+httpapitest.TokenPath, http.Header{"Content-Type": {formType}}, codeForm(code, verifier).Encode())
			if err != nil {
				t.Errorf("caller %d: %v", n, err)
			}
			results[n] = r
		})
	}
	close(start)
	wg.Wait()
	var winner map[string]any
	ok := 0
	for _, r := range results {
		switch r.status {
		case http.StatusOK:
			ok++
			winner = r.json(t)
		case http.StatusBadRequest:
			wantOAuthError(t, r, http.StatusBadRequest, "invalid_grant")
		default:
			t.Errorf("status = %d, want 200 or 400", r.status)
		}
	}
	if ok != 1 || iss.TokenHits() != callers {
		t.Fatalf("%d successes and %d hits, want 1 and %d", ok, iss.TokenHits(), callers)
	}
	if state := iss.RefreshTokenState(str(winner["refresh_token"])); state != httpapitest.TokenRevoked {
		t.Errorf("the winner's refresh token = %q, want revoked by the reuse", state)
	}
}

func TestIssuerOneOfTwoConcurrentRefreshesOfATokenSucceedsAndTheOtherIsAReuse(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	r1 := str(login(t, iss, nil)["refresh_token"])
	results := make([]response, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for n := range results {
		wg.Go(func() {
			<-start
			ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
			defer cancel()
			r, err := trySend(ctx, iss, http.MethodPost, iss.URL()+httpapitest.TokenPath, http.Header{"Content-Type": {formType}}, refreshForm(r1).Encode())
			if err != nil {
				t.Errorf("caller %d: %v", n, err)
			}
			results[n] = r
		})
	}
	close(start)
	wg.Wait()
	statuses := []int{results[0].status, results[1].status}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusOK, http.StatusBadRequest}) {
		t.Fatalf("statuses = %v, want one 200 and one 400", statuses)
	}
	if iss.TokenHits() != 3 {
		t.Errorf("TokenHits = %d, want 3 (the code grant and both refreshes)", iss.TokenHits())
	}
	for _, r := range results {
		if r.status == http.StatusOK {
			if state := iss.RefreshTokenState(str(r.json(t)["refresh_token"])); state != httpapitest.TokenRevoked {
				t.Errorf("the winner's new token = %q, want revoked: the loser was a reuse", state)
			}
		}
	}
}

// tryLogin is login for a goroutine: it never calls t.Fatalf. It returns the
// refresh token of the login and the one the refresh gave.
func tryLogin(ctx context.Context, iss *httpapitest.Issuer) (first, second string, err error) {
	loc, err := iss.Authorize(ctx, iss.URL()+httpapitest.AuthorizePath+"?"+authParams(nil).Encode())
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(loc)
	if err != nil {
		return "", "", err
	}
	exchange := func(form url.Values) (string, error) {
		r, err := trySend(ctx, iss, http.MethodPost, iss.URL()+httpapitest.TokenPath, http.Header{"Content-Type": {formType}}, form.Encode())
		if err != nil {
			return "", err
		}
		var doc map[string]any
		if r.status != http.StatusOK || json.Unmarshal(r.body, &doc) != nil {
			return "", fmt.Errorf("token endpoint answered %d", r.status)
		}
		return str(doc["refresh_token"]), nil
	}
	if first, err = exchange(codeForm(u.Query().Get("code"), verifier)); err != nil {
		return "", "", err
	}
	second, err = exchange(refreshForm(first))
	return first, second, err
}

func TestIssuerServesManyLoginsAtOnceUnderTheRaceDetector(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	const callers = 8
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
			defer cancel()
			first, second, err := tryLogin(ctx, iss)
			if err != nil {
				t.Errorf("login: %v", err)
				return
			}
			// Reads and settings of the test, at the same time as the other callers' flows.
			iss.AuthorizeRequests()
			iss.TokenRequests()
			iss.RevokeRequests()
			iss.Configure(func(b *httpapitest.Behavior) { b.Subject = "test-subject" })
			iss.SetLoginTime(now)
			if iss.RefreshTokenState(first) != httpapitest.TokenSpent || iss.RefreshTokenState(second) != httpapitest.TokenCurrent {
				t.Errorf("states = %q and %q, want spent and current", iss.RefreshTokenState(first), iss.RefreshTokenState(second))
			}
		})
	}
	wg.Wait()
	if iss.AuthorizeHits() != callers || iss.TokenHits() != 2*callers || len(iss.TokenRequests()) != 2*callers {
		t.Errorf("hits = authorize %d, token %d, recorded %d, want %d, %d and %d",
			iss.AuthorizeHits(), iss.TokenHits(), len(iss.TokenRequests()), callers, 2*callers, 2*callers)
	}
}

func TestIssuerSecretsAreRandomAndAppearInNoRecord(t *testing.T) {
	t.Parallel()
	iss, _ := newProvider(t)
	code := authorizeCode(t, iss, nil)
	tokens := wantTokens(t, postForm(t, iss, httpapitest.TokenPath, codeForm(code, verifier)))
	refresh := str(tokens["refresh_token"])
	other := str(login(t, iss, nil)["refresh_token"])
	postForm(t, iss, httpapitest.RevokePath, url.Values{"token": {other}, "client_id": {httpapitest.DefaultClientID}})

	for name, secret := range map[string]string{"refresh token": refresh, "access token": str(tokens["access_token"])} {
		if len(secret) != 43 || strings.ContainsAny(secret, "=+/") {
			t.Errorf("%s = %d characters, want 43 of base64url without padding", name, len(secret))
		}
	}
	if refresh == other {
		t.Error("two logins got the same refresh token")
	}
	records := fmt.Sprintf("%+v %+v %+v", iss.AuthorizeRequests(), iss.TokenRequests(), iss.RevokeRequests())
	for name, secret := range map[string]string{"code": code, "verifier": verifier, "refresh token": refresh, "other refresh token": other, "access token": str(tokens["access_token"])} {
		if strings.Contains(records, secret) {
			t.Errorf("a record of the issuer holds the %s", name)
		}
	}
}

func TestIssuerKeepsTheExistingEndpointsUnchanged(t *testing.T) {
	t.Parallel()
	// A plain NewIssuer (no options) still mints and serves as before, and
	// answers a request with the new paths without a clock of the test's.
	iss := httpapitest.NewIssuer(t)
	if err := verify(fetchJWKS(t, iss), iss.Mint(iss.Claims(now, nil))); err != nil {
		t.Errorf("a token minted by a plain issuer does not verify: %v", err)
	}
	if r := send(t, iss, http.MethodGet, iss.URL()+"/other", nil, ""); r.status != http.StatusNotFound {
		t.Errorf("GET /other = %d, want 404", r.status)
	}
	if iss.AuthorizeHits()+iss.TokenHits()+iss.RevokeHits() != 0 {
		t.Error("an unknown path was counted as an endpoint")
	}
}
