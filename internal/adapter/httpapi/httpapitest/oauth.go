package httpapitest

// The provider side of the authorization code flow with PKCE
// (RFC 6749, RFC 7636, RFC 9207, RFC 7009) for a public client on a loopback
// redirect (RFC 8252). The issuer renders no page: a test plays the browser
// by calling the authorization endpoint (Issuer.Authorize) and then the
// callback the redirect names.
//
// Secrets (codes, refresh tokens and access tokens) come from crypto/rand, are
// kept only in memory and are never written to a log, an error or a record
// that a test reads: a test asks RefreshTokenState about a token it holds.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	challengeMethod = "S256"
	codeLifetime    = 10 * time.Minute // RFC 6749 §4.1.2: a short life, 10 minutes at most
	maxFormBytes    = 64 << 10
	secretBytes     = 32
	pkceMinLen      = 43 // RFC 7636 §4.1 and §4.2
	pkceMaxLen      = 128
	formContentType = "application/x-www-form-urlencoded"
	accessTokenTTL  = tokenLifetime
)

// Grant is the grant_type of a token request.
type Grant string

// The grants the token endpoint serves.
const (
	GrantCode    Grant = "authorization_code"
	GrantRefresh Grant = "refresh_token"
)

// Behavior is what the provider does besides the plain flow. The zero value
// is a well-behaved provider: it issues a refresh token with the code grant,
// rotates it at every refresh, returns an ID token at every refresh, asks the
// person to log in again when prompt=login or max_age demands it, and sends no
// iss parameter. Change it with Issuer.Configure.
type Behavior struct {
	// Subject is the sub of the person who logs in; "" means "test-subject".
	// A code carries the subject it was issued for, so a change takes effect
	// at the next authorization.
	Subject string
	// IssParameter makes the redirects carry iss (RFC 9207), with the issuer's
	// URL, and the discovery document say so with
	// authorization_response_iss_parameter_supported.
	IssParameter bool
	// IssValue, when not empty, is the iss the redirects carry instead of the
	// issuer's URL (a wrong one: a mix-up attack). It implies IssParameter.
	IssValue string
	// AuthorizeError, when set, makes the authorization endpoint redirect with
	// this error code (access_denied, say) instead of a code, once the request
	// is valid.
	AuthorizeError string
	// ErrorDescription is the error_description of every OAuth error the
	// issuer writes: a test puts a canary here and asserts that no output of
	// the code under test repeats it.
	ErrorDescription string
	// NoReauthentication makes the provider ignore prompt=login and max_age,
	// as one that does not support them does: auth_time stays the login time.
	NoReauthentication bool
	// NoRefreshToken makes the code grant answer without a refresh_token.
	NoRefreshToken bool
	// NoRotation makes the refresh grant answer without a refresh_token and
	// keep the one it was given valid.
	NoRotation bool
	// NoRefreshIDToken makes the refresh grant answer without an id_token.
	NoRefreshIDToken bool
	// RefreshKeepsNonce puts the nonce of the original authentication in the
	// ID token of a refresh, which OIDC Core §12.2 allows. By default that ID
	// token has none.
	RefreshKeepsNonce bool
}

// Configure applies f to the issuer's Behavior. f runs on the caller's
// goroutine while the issuer holds its lock, so it must not call the Issuer.
func (i *Issuer) Configure(f func(b *Behavior)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	f(&i.behavior)
}

func (i *Issuer) currentBehavior() Behavior {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.behavior
}

// IDTokenFault changes the ID token the token endpoint returns for one
// grant. The zero value changes nothing.
type IDTokenFault struct {
	// Omit leaves id_token out of the answer.
	Omit bool
	// Claims replace the claims of the token, as Issuer.Claims takes
	// overrides: a nil value removes the claim (a wrong iss, aud, nonce or
	// sub, or no auth_time).
	Claims map[string]any
	// Options are given to Mint (a bad algorithm, kid or signature).
	Options []MintOption
	// Raw, when it is not empty, is the id_token of the answer exactly as
	// given, and Claims and Options are not used: a token that is not a signed
	// JWS, or one a case of IDTokenCases built. An empty Raw is no raw token;
	// Omit leaves id_token out, which a verifier reads as the empty token.
	Raw string
}

// SetIDTokenFault makes every ID token the token endpoint returns for g carry
// f. SetIDTokenFault(g, nil) removes the fault. Claims is copied.
func (i *Issuer) SetIDTokenFault(g Grant, f *IDTokenFault) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if f == nil {
		delete(i.idFaults, g)
		return
	}
	c := *f
	c.Claims = maps.Clone(f.Claims)
	i.idFaults[g] = c
}

// SetLoginTime sets the moment the person logged in at the provider: the
// auth_time of every ID token until the person logs in again. Without it the
// person logs in when the first authorization request arrives, by the issuer's
// clock. An authorization request that carries prompt=login, or a max_age the
// login is older than (0 always), makes the person log in again at the clock's
// time, unless Behavior.NoReauthentication is set.
func (i *Issuer) SetLoginTime(at time.Time) {
	s := i.oauth
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loginTime = at.UTC().Truncate(time.Microsecond)
}

// AuthorizeRequest is a request the authorization endpoint has handled.
type AuthorizeRequest struct {
	// Query holds every parameter as it arrived, repeated ones included, so a
	// test can assert that nothing more than the expected was sent.
	Query url.Values
	// AuthTime is the auth_time of the code the request got, or the zero time
	// when it got none.
	AuthTime time.Time
	// Outcome is "code", the OAuth error code the request was redirected with,
	// or "refused" when it named no known client or no loopback redirect URI
	// and got a 400 page.
	Outcome string
}

// TokenRequest is a request the token endpoint has handled itself: one an
// Override answered is only counted by TokenHits. It holds no secret.
type TokenRequest struct {
	Grant       Grant
	ClientID    string
	RedirectURI string
	// Params are the names of the form parameters, sorted.
	Params []string
	// Outcome is "ok" or the OAuth error code of the answer.
	Outcome string
}

// RevokeRequest is a request the revocation endpoint has handled itself.
type RevokeRequest struct {
	ClientID string
	Hint     string
	// Params are the names of the form parameters, sorted.
	Params []string
	// Outcome is "ok" or the OAuth error code of the answer.
	Outcome string
}

// AuthorizeRequests returns a copy of the requests the authorization endpoint
// has handled, in the order they arrived.
func (i *Issuer) AuthorizeRequests() []AuthorizeRequest {
	s := i.oauth
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.authorizes)
	for n := range out {
		out[n].Query = cloneValues(out[n].Query)
	}
	return out
}

// TokenRequests returns a copy of the requests the token endpoint has
// handled, in the order they arrived.
func (i *Issuer) TokenRequests() []TokenRequest {
	s := i.oauth
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.tokens)
	for n := range out {
		out[n].Params = slices.Clone(out[n].Params)
	}
	return out
}

// RevokeRequests returns a copy of the requests the revocation endpoint has
// handled, in the order they arrived.
func (i *Issuer) RevokeRequests() []RevokeRequest {
	s := i.oauth
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.revokes)
	for n := range out {
		out[n].Params = slices.Clone(out[n].Params)
	}
	return out
}

// TokenState is what the issuer knows about a refresh token.
type TokenState string

// The states RefreshTokenState reports.
const (
	TokenUnknown TokenState = "unknown" // never issued by this issuer
	TokenCurrent TokenState = "current" // can be used
	TokenSpent   TokenState = "spent"   // rotated out: using it is a reuse
	TokenRevoked TokenState = "revoked" // its family was revoked
)

// RefreshTokenState reports the state of a refresh token a test holds, so a
// test can assert a rotation, a reuse or a revocation without the issuer
// ever returning or printing a secret.
func (i *Issuer) RefreshTokenState(token string) TokenState {
	s := i.oauth
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.refresh[token]
	switch {
	case !ok:
		return TokenUnknown
	case e.fam.revoked:
		return TokenRevoked
	case e.spent:
		return TokenSpent
	}
	return TokenCurrent
}

// Authorize plays the browser: it requests authURL (the authorization
// endpoint with its query) through Transport, follows no redirect, and returns
// the Location of the 302, which is the callback URL of the code-carrying (or
// error) redirect. Any other answer is an error that names only the status.
func (i *Issuer) Authorize(ctx context.Context, authURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
	if err != nil {
		return "", fmt.Errorf("httpapitest: build authorization request: %w", err)
	}
	client := &http.Client{
		Transport:     i.Transport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("httpapitest: request the authorization endpoint: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxFormBytes))
	if resp.StatusCode != http.StatusFound {
		return "", fmt.Errorf("httpapitest: the authorization endpoint answered %d, want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", fmt.Errorf("httpapitest: the authorization endpoint's 302 has no Location")
	}
	return loc, nil
}

// oauthState is what the authorization code flow keeps in memory.
type oauthState struct {
	mu         sync.Mutex
	codes      map[string]*authCode
	refresh    map[string]*refreshEntry
	loginTime  time.Time
	authorizes []AuthorizeRequest
	tokens     []TokenRequest
	revokes    []RevokeRequest
}

func newOAuthState() *oauthState {
	return &oauthState{codes: make(map[string]*authCode), refresh: make(map[string]*refreshEntry)}
}

type authCode struct {
	clientID, redirectURI, challenge, nonce, sub string
	authTime, issuedAt                           time.Time
	used                                         bool
	fam                                          *family // set when the code is exchanged
}

// family is one authorization grant's chain of refresh tokens.
type family struct {
	clientID, sub, nonce string
	authTime             time.Time
	revoked              bool
}

type refreshEntry struct {
	fam   *family
	spent bool
}

// issued is what a grant hands to the token response.
type issued struct {
	sub, nonce string
	authTime   time.Time
	refresh    string // "" when no refresh token goes out
}

type oauthError struct {
	status int
	code   string
}

var (
	errInvalidRequest = &oauthError{http.StatusBadRequest, "invalid_request"}
	errInvalidGrant   = &oauthError{http.StatusBadRequest, "invalid_grant"}
	errInvalidClient  = &oauthError{http.StatusUnauthorized, "invalid_client"}
)

// authorize is the authorization endpoint (RFC 6749 §3.1, OIDC Core §3.1.2).
func (i *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	rec := AuthorizeRequest{Query: q}
	finish := func(outcome string) {
		rec.Outcome = outcome
		i.oauth.mu.Lock()
		defer i.oauth.mu.Unlock()
		i.oauth.authorizes = append(i.oauth.authorizes, rec)
	}
	// A request that names no known client or no usable redirect URI is never
	// redirected (RFC 6749 §4.1.2.1).
	redirect, redirectOK := single(q, "redirect_uri")
	clientID, clientOK := single(q, "client_id")
	target, redirectErr := loopbackRedirect(redirect)
	if err != nil || !clientOK || clientID != i.ClientID || !redirectOK || redirectErr != nil {
		finish("refused")
		http.Error(w, "unknown client or redirect URI", http.StatusBadRequest)
		return
	}
	b := i.currentBehavior()
	state := q.Get("state")
	fail := func(code string) {
		finish(code)
		params := url.Values{"error": {code}}
		if b.ErrorDescription != "" {
			params.Set("error_description", b.ErrorDescription)
		}
		i.redirect(w, target, params, state, b)
	}
	maxAge := int64(-1)
	if v := q.Get("max_age"); q.Has("max_age") {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			fail("invalid_request")
			return
		}
		maxAge = n
	}
	switch {
	case slices.ContainsFunc(slices.Collect(maps.Values(q)), func(v []string) bool { return len(v) != 1 }):
		fail("invalid_request") // RFC 6749 §3.1: no parameter more than once
	case q.Get("response_type") != "code":
		fail("unsupported_response_type")
	case !slices.Contains(strings.Fields(q.Get("scope")), "openid"):
		fail("invalid_scope")
	case !pkceString(q.Get("code_challenge")), q.Get("code_challenge_method") != challengeMethod:
		fail("invalid_request") // PKCE with S256 is required; plain is refused
	case b.AuthorizeError != "":
		fail(b.AuthorizeError)
	default:
		now := i.clock.Now()
		code := secret()
		rec.AuthTime = i.oauth.authenticate(now, b, strings.Fields(q.Get("prompt")), maxAge)
		sub := b.Subject
		if sub == "" {
			sub = defaultSubject
		}
		i.oauth.mu.Lock()
		i.oauth.codes[code] = &authCode{
			clientID: clientID, redirectURI: redirect, challenge: q.Get("code_challenge"),
			nonce: q.Get("nonce"), sub: sub, authTime: rec.AuthTime, issuedAt: now,
		}
		i.oauth.mu.Unlock()
		finish("code")
		i.redirect(w, target, url.Values{"code": {code}}, state, b)
	}
}

// authenticate returns the time the person logged in, and logs them in at now
// when they have no session or the request demands a new login.
func (s *oauthState) authenticate(now time.Time, b Behavior, prompts []string, maxAge int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	again := slices.Contains(prompts, "login") ||
		(maxAge >= 0 && (maxAge == 0 || now.Sub(s.loginTime) > time.Duration(maxAge)*time.Second))
	if s.loginTime.IsZero() || (again && !b.NoReauthentication) {
		s.loginTime = now
	}
	return s.loginTime
}

// redirect answers with the 302 to the client's redirect URI (its own query
// kept) plus params, the state when there is one and iss when the provider
// sends it (RFC 9207 puts it in error redirects too).
func (i *Issuer) redirect(w http.ResponseWriter, target *url.URL, params url.Values, state string, b Behavior) {
	u := *target
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	if state != "" {
		q.Set("state", state)
	}
	if b.IssValue != "" {
		q.Set("iss", b.IssValue)
	} else if b.IssParameter {
		q.Set("iss", i.URL())
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Location", u.String())
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}

// token is the token endpoint (RFC 6749 §3.2, §4.1.3, §6; RFC 7636 §4.6).
func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	b := i.currentBehavior()
	var rec TokenRequest
	finish := func(oerr *oauthError) {
		rec.Outcome = "ok"
		if oerr != nil {
			rec.Outcome = oerr.code
			writeOAuthError(w, oerr.status, oerr.code, b.ErrorDescription)
		}
		i.oauth.mu.Lock()
		defer i.oauth.mu.Unlock()
		i.oauth.tokens = append(i.oauth.tokens, rec)
	}
	form, oerr := i.readClientForm(w, r)
	rec.Params, rec.ClientID, rec.RedirectURI = paramNames(form), form.Get("client_id"), form.Get("redirect_uri")
	rec.Grant = Grant(form.Get("grant_type"))
	if oerr != nil {
		finish(oerr)
		return
	}
	now := i.clock.Now()
	var (
		res issued
		err *oauthError
	)
	switch rec.Grant {
	case GrantCode:
		res, err = i.oauth.exchangeCode(form, now, b)
	case GrantRefresh:
		res, err = i.oauth.refreshGrant(form, b)
	default:
		err = &oauthError{http.StatusBadRequest, "unsupported_grant_type"}
	}
	if err != nil {
		finish(err)
		return
	}
	resp := map[string]any{
		"access_token": secret(),
		"token_type":   "Bearer",
		"expires_in":   int(accessTokenTTL / time.Second),
		"scope":        "openid",
	}
	if res.refresh != "" {
		resp["refresh_token"] = res.refresh
	}
	if !(rec.Grant == GrantRefresh && b.NoRefreshIDToken) {
		idToken, present, mintErr := i.idToken(rec.Grant, res, now, b)
		if mintErr != nil {
			http.Error(w, "fake issuer: "+mintErr.Error(), http.StatusInternalServerError)
			return
		}
		if present {
			resp["id_token"] = idToken
		}
	}
	finish(nil)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(resp)
}

// idToken builds the ID token of a token response, with the grant's fault.
func (i *Issuer) idToken(g Grant, res issued, now time.Time, b Behavior) (token string, present bool, err error) {
	i.mu.Lock()
	fault := i.idFaults[g]
	i.mu.Unlock()
	if fault.Omit {
		return "", false, nil
	}
	if fault.Raw != "" {
		return fault.Raw, true, nil
	}
	over := map[string]any{"sub": res.sub, "auth_time": res.authTime.Unix()}
	if res.nonce != "" && (g == GrantCode || b.RefreshKeepsNonce) {
		over["nonce"] = res.nonce
	}
	maps.Copy(over, fault.Claims)
	token, err = i.mint(i.Claims(now, over), fault.Options...)
	return token, err == nil, err
}

// exchangeCode is the authorization code grant. The code is spent as soon as
// it is found, whatever else is wrong with the request, and a second use also
// revokes what the first one issued (RFC 6749 §4.1.2).
func (s *oauthState) exchangeCode(form url.Values, now time.Time, b Behavior) (issued, *oauthError) {
	code, verifier := form.Get("code"), form.Get("code_verifier")
	if code == "" || verifier == "" || form.Get("redirect_uri") == "" {
		return issued{}, errInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.codes[code]
	if c == nil {
		return issued{}, errInvalidGrant
	}
	if c.used {
		if c.fam != nil {
			c.fam.revoked = true
		}
		return issued{}, errInvalidGrant
	}
	c.used = true
	sum := sha256.Sum256([]byte(verifier))
	switch {
	case now.Sub(c.issuedAt) > codeLifetime,
		form.Get("client_id") != c.clientID,
		form.Get("redirect_uri") != c.redirectURI,
		!pkceString(verifier),
		subtle.ConstantTimeCompare([]byte(b64(sum[:])), []byte(c.challenge)) != 1:
		return issued{}, errInvalidGrant
	}
	c.fam = &family{clientID: c.clientID, sub: c.sub, nonce: c.nonce, authTime: c.authTime}
	res := issued{sub: c.sub, nonce: c.nonce, authTime: c.authTime}
	if !b.NoRefreshToken {
		res.refresh = secret()
		s.refresh[res.refresh] = &refreshEntry{fam: c.fam}
	}
	return res, nil
}

// refreshGrant is the refresh token grant with rotation. A token that was
// rotated out and comes back is a reuse: the whole family is revoked, the
// current token included, as providers do (RFC 9700 §4.14).
func (s *oauthState) refreshGrant(form url.Values, b Behavior) (issued, *oauthError) {
	token := form.Get("refresh_token")
	if token == "" {
		return issued{}, errInvalidRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.refresh[token]
	switch {
	case e == nil, e.fam.revoked, form.Get("client_id") != e.fam.clientID:
		return issued{}, errInvalidGrant
	case e.spent:
		e.fam.revoked = true
		return issued{}, errInvalidGrant
	}
	res := issued{sub: e.fam.sub, nonce: e.fam.nonce, authTime: e.fam.authTime}
	if !b.NoRotation {
		e.spent = true
		res.refresh = secret()
		s.refresh[res.refresh] = &refreshEntry{fam: e.fam}
	}
	return res, nil
}

// revoke is the revocation endpoint (RFC 7009). An unknown or already revoked
// token is a 200 too, so the endpoint tells nothing about the token.
func (i *Issuer) revoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	b := i.currentBehavior()
	var rec RevokeRequest
	finish := func(oerr *oauthError) {
		rec.Outcome = "ok"
		if oerr != nil {
			rec.Outcome = oerr.code
			writeOAuthError(w, oerr.status, oerr.code, b.ErrorDescription)
		}
		i.oauth.mu.Lock()
		defer i.oauth.mu.Unlock()
		i.oauth.revokes = append(i.oauth.revokes, rec)
	}
	form, oerr := i.readClientForm(w, r)
	rec.Params, rec.ClientID, rec.Hint = paramNames(form), form.Get("client_id"), form.Get("token_type_hint")
	switch {
	case oerr != nil:
		finish(oerr)
		return
	case form.Get("token") == "":
		finish(errInvalidRequest)
		return
	case !slices.Contains([]string{"", "refresh_token", "access_token"}, rec.Hint):
		finish(&oauthError{http.StatusBadRequest, "unsupported_token_type"})
		return
	}
	s := i.oauth
	s.mu.Lock()
	if e := s.refresh[form.Get("token")]; e != nil && e.fam.clientID == rec.ClientID {
		e.fam.revoked = true
	}
	s.mu.Unlock()
	finish(nil)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// readClientForm reads the body of a request from a public client: a form
// with each parameter once, the client ID in it, no query, and no client
// authentication of any kind. It returns the form even with an error, so the
// caller can record the parameter names.
func (i *Issuer) readClientForm(w http.ResponseWriter, r *http.Request) (url.Values, *oauthError) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != formContentType || r.URL.RawQuery != "" {
		return nil, errInvalidRequest
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormBytes))
	if err != nil {
		return nil, errInvalidRequest
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, errInvalidRequest
	}
	for _, v := range form {
		if len(v) != 1 {
			return form, errInvalidRequest
		}
	}
	if r.Header.Get("Authorization") != "" || form.Has("client_secret") || form.Has("client_assertion") ||
		form.Get("client_id") != i.ClientID {
		return form, errInvalidClient
	}
	return form, nil
}

func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	if code == "invalid_client" {
		w.Header().Set("WWW-Authenticate", `Basic realm="fake issuer"`)
	}
	w.WriteHeader(status)
	body := map[string]string{"error": code}
	if description != "" {
		body["error_description"] = description
	}
	_ = json.NewEncoder(w).Encode(body)
}

// single returns the one value of a parameter, and false when it is repeated.
func single(q url.Values, name string) (string, bool) {
	v := q[name]
	if len(v) > 1 {
		return "", false
	}
	return q.Get(name), true
}

// loopbackRedirect accepts what RFC 8252 §7.3 lets a native app register: an
// http URI whose host is a loopback IP literal, on any port.
func loopbackRedirect(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	addr, addrErr := netip.ParseAddr(u.Hostname())
	if u.Scheme != "http" || u.User != nil || strings.Contains(raw, "#") || addrErr != nil || !addr.IsLoopback() {
		return nil, fmt.Errorf("not a loopback redirect URI")
	}
	return u, nil
}

// pkceString reports whether s is a code verifier or challenge in form: 43 to
// 128 characters of the unreserved set (RFC 7636 §4.1).
func pkceString(s string) bool {
	if len(s) < pkceMinLen || len(s) > pkceMaxLen {
		return false
	}
	for _, c := range []byte(s) {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

func paramNames(form url.Values) []string {
	return slices.Sorted(maps.Keys(form))
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vals := range v {
		out[k] = slices.Clone(vals)
	}
	return out
}

// secret returns 32 fresh random bytes, base64url without padding.
func secret() string {
	buf := make([]byte, secretBytes)
	_, _ = rand.Read(buf) // crypto/rand.Read does not fail: it ends the program if the system has no randomness
	return b64(buf)
}
