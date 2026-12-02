package login

// The authorization code flow with PKCE (RFC 7636) as a public client on a
// loopback redirect (RFC 8252), steps 1 to 7 of 09 §9.6, Login. It never
// contacts the Cohivela server, so it works before the workspace exists, and it
// starts no process: the person opens the printed URL.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The rules of the errors of a login, besides those of the stored login
// (store.go), as the "rule" detail of an errs.Error (09 §9.6, Login errors).
// The operation is "login.Run". An ID token that is refused ends the login with
// its word of 09 §9.3 as the rule.
const (
	// RuleLoginRefused (unauthenticated): the provider answered with an error.
	RuleLoginRefused = "login_refused"
	// RuleLoginMalformed (unauthenticated): the answer has no code, or several.
	RuleLoginMalformed = "login_malformed"
	// RuleResponseIssuerMismatch (unauthenticated): the iss of the answer is
	// wrong or, when the provider advertises it, missing (RFC 9207).
	RuleResponseIssuerMismatch = "response_issuer_mismatch"
	// RuleLoginTimeout (unauthenticated): no answer within 5 minutes.
	RuleLoginTimeout = "login_timeout"
	// RuleTokenRefused (unauthenticated): the token endpoint answered with an
	// OAuth error.
	RuleTokenRefused = "token_refused"
	// RuleNonceMismatch (unauthenticated): the ID token's nonce is missing, is
	// not a string or is not the one the login sent.
	RuleNonceMismatch = "nonce_mismatch"

	// The rules of a discovery document that cannot be used (invalid, with
	// variable=COHIVELA_OIDC_ISSUER).
	RuleIssuerMismatch     = "issuer_mismatch"
	RuleNoAllowedAlgorithm = "no_allowed_algorithm"
	RuleEndpointInvalid    = "endpoint_invalid"
	RuleS256Unsupported    = "s256_unsupported"
	RuleBodyTooLarge       = "body_too_large"
	RuleMalformedDocument  = "malformed_document"

	// RuleIssuerUnreachable (unavailable): no answer from the issuer, a status
	// other than 200 that is not an OAuth error, a key set that cannot be
	// fetched, or an answer of the token endpoint that cannot be used.
	RuleIssuerUnreachable = "issuer_unreachable"
	// RuleCannotListen (unavailable): the callback port is taken.
	RuleCannotListen = "cannot_listen"
)

// The words of the settings a login checks, as the CLI's settings errors use
// them (09 §9.6, Mode and settings): invalid, with variable and rule.
const (
	ruleMalformed  = "malformed"
	ruleOutOfRange = "out_of_range"
)

const (
	opRun        = "login.Run"
	callbackPath = "/callback"
	loopbackIP   = "127.0.0.1"
	// waitLimit is how long the login waits for the person (09 §9.6, Login, step 2).
	waitLimit = 5 * time.Minute
	// secretBytes is the size of the state, the nonce and the PKCE verifier.
	secretBytes = 32
	minPort     = 1024
	maxPort     = 65535

	// The limits of the callback listener (step 4).
	callbackHeaderBytes = 16 << 10
	callbackTimeout     = 5 * time.Second
	// shutdownGrace is how long the listener lets a response finish when the
	// login ends.
	shutdownGrace = 2 * time.Second
)

// errMissingDependency is a programmer's error: Run needs these and has no
// default for them.
var errMissingDependency = errors.New("login.Run: the clock, the store and the prompt are required")

// Config is what one login needs from the person's settings.
type Config struct {
	// Issuer is COHIVELA_OIDC_ISSUER, and ClientID COHIVELA_OIDC_CLIENT_ID.
	Issuer   string
	ClientID string
	// ServerURL is COHIVELA_SERVER_URL as the CLI normalized it. The login
	// only records it, as the one server the ID token may be sent to: it never
	// contacts it.
	ServerURL string
	// Port is COHIVELA_LOGIN_PORT, 1024 to 65535, or 0 for a port the
	// operating system picks.
	Port int
}

// Saver stores a login (step 7). *Store is the one implementation; the seam is
// what lets a test see that nothing was stored for a refused login.
type Saver interface {
	Save(ctx context.Context, l Login) error
}

// Deps is what a login takes from outside, so that a test controls it.
type Deps struct {
	// Clock is the CLI's clock: ID tokens are checked against it (required).
	Clock clock.Clock
	// Random is the source of the state, the nonce and the PKCE verifier; nil
	// is crypto/rand.
	Random io.Reader
	// Transport sends the requests to the issuer; nil is the production
	// transport: the system's roots, TLS 1.2 or later, the standard proxy
	// environment. A test passes the transport of its fake issuer.
	Transport http.RoundTripper
	// Store keeps the login (required).
	Store Saver
	// Prompt receives the authorization URL, for the person to open (the
	// standard error stream; required).
	Prompt io.Writer
	// WaitLimit and RequestTimeout are the 5 minutes of the wait and the 10
	// seconds of a request to the issuer when zero. A test shortens them.
	WaitLimit      time.Duration
	RequestTimeout time.Duration
}

func (d Deps) random() io.Reader {
	if d.Random != nil {
		return d.Random
	}
	return rand.Reader
}

func (d Deps) waitLimit() time.Duration {
	if d.WaitLimit > 0 {
		return d.WaitLimit
	}
	return waitLimit
}

func (d Deps) requestTimeout() time.Duration {
	if d.RequestTimeout > 0 {
		return d.RequestTimeout
	}
	return requestTimeout
}

// Result is what a login did, for the CLI to show. It holds no token. The
// subject is the provider's text: the CLI escapes it before it prints it.
type Result struct {
	ServerURL string
	Issuer    string
	Subject   string
	// ExpiresAt is the exp of the ID token, in UTC.
	ExpiresAt time.Time
	// Refreshable is whether a refresh token was stored.
	Refreshable bool
}

// Run logs a person in: it reads the discovery document, listens on the
// loopback address, prints the authorization URL on d.Prompt, waits for the
// provider's answer, exchanges the code once, checks the ID token as 09 §9.3
// says and stores the login. The listener and every goroutine are gone when Run
// returns, whatever the outcome.
//
// Errors are *errs.Error with the rules of 09 §9.6, Login errors: invalid for
// a setting or a discovery document that cannot be used, unauthenticated for a
// refusal, unavailable for an issuer that cannot be reached, a port that is
// taken and an end of ctx (RuleCanceled), and what Store.Save returns. They
// hold no token, code, claim value, path or URL, and no text of a library.
func Run(ctx context.Context, cfg Config, d Deps) (Result, error) {
	if d.Clock == nil || d.Store == nil || d.Prompt == nil {
		return Result{}, errMissingDependency
	}
	if err := cfg.validate(); err != nil {
		return Result{}, err
	}
	a, err := authenticate(ctx, cfg, d, flowOptions{invitation: inviteLogin}) // steps 1 to 6
	if err != nil {
		return Result{}, err
	}
	// Step 7. The access token is dropped.
	l := Login{ServerURL: cfg.ServerURL, Issuer: cfg.Issuer, ClientID: cfg.ClientID, IDToken: a.idToken, RefreshToken: a.refreshToken}
	if err := d.Store.Save(ctx, l); err != nil {
		return Result{}, err
	}
	return Result{
		ServerURL: cfg.ServerURL, Issuer: cfg.Issuer, Subject: a.claims.sub, ExpiresAt: a.claims.exp,
		Refreshable: a.refreshToken != "",
	}, nil
}

// What the authorization URL is introduced with on the prompt.
const (
	inviteLogin  = "Open this URL in a browser to log in:"
	inviteStepUp = "Open this URL in a browser to log in again:"
)

// flowOptions is what a login and a step-up do differently in steps 1 to 6.
type flowOptions struct {
	// invitation is the line that comes before the authorization URL.
	invitation string
	// params are added to the authorization URL after the eight of step 3.
	params []oauth2.AuthCodeOption
	// reserved are the names of those parameters: the query of the authorization
	// endpoint may not name one, so that the URL never repeats it.
	reserved []string
}

// authenticated is what steps 1 to 6 give: an ID token that passed every check
// and the refresh token that came with it. Both are secrets.
type authenticated struct {
	idToken      string
	refreshToken string
	claims       verifiedToken
}

// authenticate is steps 1 to 6 of 09 §9.6, Login: it stores nothing and prints
// nothing but the authorization URL on d.Prompt. cfg and d are checked by the
// caller.
func authenticate(ctx context.Context, cfg Config, d Deps, o flowOptions) (authenticated, error) {
	if err := ctxError(ctx, opRun); err != nil {
		return authenticated{}, err
	}
	transport := d.Transport
	if transport == nil {
		transport = defaultTransport()
	}
	eg := newEgress(transport, cfg.Issuer)
	client := newClient(eg, d.requestTimeout())
	defer client.CloseIdleConnections()

	p, err := discover(ctx, client, eg, cfg.Issuer) // step 1
	if err != nil {
		return authenticated{}, err
	}
	if authorizationQueryNames(p.authorizationEndpoint, o.reserved) {
		return authenticated{}, issuerError(RuleEndpointInvalid, nil)
	}
	a, err := newAttempt(d.random())
	if err != nil {
		return authenticated{}, err
	}
	cb, err := startCallback(cfg.Port, a.state) // step 2
	if err != nil {
		return authenticated{}, err
	}
	defer cb.close(ctx)

	oc := &oauth2.Config{
		ClientID: cfg.ClientID,
		Endpoint: oauth2.Endpoint{
			AuthURL:   p.authorizationEndpoint,
			TokenURL:  p.tokenEndpoint,
			AuthStyle: oauth2.AuthStyleInParams, // a public client: the ID in the body, no secret
		},
		RedirectURL: cb.redirectURI(),
		Scopes:      []string{"openid"},
	}
	opts := append([]oauth2.AuthCodeOption{oauth2.SetAuthURLParam("nonce", a.nonce), oauth2.S256ChallengeOption(a.verifier)}, o.params...)
	authURL := oc.AuthCodeURL(a.state, opts...) // step 3
	if _, err := fmt.Fprintf(d.Prompt, "%s\n%s\n", o.invitation, authURL); err != nil {
		return authenticated{}, errors.New("login.Run: the authorization URL could not be written to the prompt") // the writer's error is not the login's to keep
	}

	q, err := cb.await(ctx, d.waitLimit()) // step 4
	if err != nil {
		return authenticated{}, err
	}
	code, err := answerCode(q, p.issuer, p.issParameter)
	if err != nil {
		return authenticated{}, err
	}

	// Step 5: the key set first, so that step 6 asks the network for nothing
	// and a login that cannot be verified never spends the code.
	keySet, err := fetchKeySet(ctx, client, p.jwksURI)
	if err != nil {
		return authenticated{}, err
	}
	tok, err := exchange(ctx, oc, client, eg, code, a.verifier)
	if err != nil {
		return authenticated{}, err
	}

	// Step 6. A missing id_token, or one that is not a JSON string, is the
	// empty token, which is malformed.
	raw, _ := tok.Extra("id_token").(string)
	v, err := newVerifier(ctx, p, cfg.ClientID, d.Clock, keySet)
	if err != nil {
		return authenticated{}, err
	}
	claims, err := v.verify(ctx, raw)
	if err != nil {
		return authenticated{}, refusal(ctx, err)
	}
	if !claims.nonceIs(a.nonce) {
		return authenticated{}, ruleError(errs.Unauthenticated, opRun, RuleNonceMismatch, nil)
	}
	return authenticated{idToken: raw, refreshToken: tok.RefreshToken, claims: claims}, nil
}

// settingError is the `invalid` error of a setting that cannot be used.
func settingError(variable, rule string) error {
	return errs.E(errs.Invalid, opRun, map[string]string{"variable": variable, "rule": rule}, nil)
}

// validate checks the settings the login uses, before anything is sent or
// opened. The CLI has checked them already; this keeps a login from starting on
// a value that would fail later, or that would send a request to the wrong place.
func (c Config) validate() error {
	switch {
	case !validIssuer(c.Issuer):
		return settingError(config.EnvOIDCIssuer, ruleMalformed)
	case !validClientID(c.ClientID):
		return settingError(config.EnvOIDCClientID, ruleMalformed)
	case !visible(c.ServerURL, maxServerURLChars):
		return settingError(config.EnvServerURL, ruleMalformed)
	case c.Port != 0 && (c.Port < minPort || c.Port > maxPort):
		return settingError(config.EnvLoginPort, ruleOutOfRange)
	}
	return nil
}

// ValidIssuer reports whether v can be COHIVELA_OIDC_ISSUER: the checks serve
// makes (09 §9.7), so that the CLI and the server refuse the same values.
func ValidIssuer(v string) bool { return validIssuer(v) }

// ValidClientID reports whether v can be COHIVELA_OIDC_CLIENT_ID: 1 to 255
// characters without whitespace or control characters, as serve checks.
func ValidClientID(v string) bool { return validClientID(v) }

// validIssuer applies the checks serve makes (09 §9.7): an https URL of
// printable ASCII within the length of an identity's issuer, with a host and no
// user information, query or fragment.
func validIssuer(v string) bool {
	if !visible(v, tenancy.MaxIssuerChars) || !strings.HasPrefix(v, "https://") || strings.ContainsAny(v, "?#") {
		return false
	}
	u, err := url.Parse(v)
	return err == nil && u.Hostname() != "" && u.User == nil
}

// attempt is the fresh secrets of one login (step 3).
type attempt struct {
	state    string
	nonce    string
	verifier string // the PKCE code verifier
}

// newAttempt reads 32 bytes each for the state, the nonce and the verifier, in
// that order, from r.
func newAttempt(r io.Reader) (attempt, error) {
	var a attempt
	for _, dst := range []*string{&a.state, &a.nonce, &a.verifier} {
		var b [secretBytes]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return attempt{}, errors.New("login.Run: the random source failed")
		}
		*dst = base64.RawURLEncoding.EncodeToString(b[:])
	}
	return a, nil
}

// fetchKeySet GETs the key set (step 5) and returns its bytes, which must be a
// JSON object with a list "keys". Anything else is an issuer that cannot be
// reached, because go-oidc would report it as a failed signature.
func fetchKeySet(ctx context.Context, client *http.Client, jwksURI string) ([]byte, error) {
	body, err := fetch(ctx, client, jwksURI)
	if err != nil {
		return nil, unreachable(ctx)
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || len(doc["keys"]) == 0 || doc["keys"][0] != '[' {
		return nil, unreachable(ctx)
	}
	return body, nil
}

// exchange sends the code once to the token endpoint, as a public client, with
// the PKCE verifier (step 5). An OAuth error is a refusal; every other failure
// is an issuer that cannot be reached, with the library's text dropped: it can
// hold the provider's body and its error_description (GO-SEC-01).
func exchange(ctx context.Context, oc *oauth2.Config, client *http.Client, e *egress, code, verifier string) (*oauth2.Token, error) {
	// The token endpoint's own client: the same egress, with the rules for
	// the answer of a token endpoint on top. oauth2 takes its client from the
	// context.
	tokenClient := newClient(tokenAnswers{rt: e}, client.Timeout)
	tok, err := oc.Exchange(context.WithValue(ctx, oauth2.HTTPClient, tokenClient), code, oauth2.VerifierOption(verifier))
	if err == nil {
		return tok, nil
	}
	if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok && re.ErrorCode != "" {
		return nil, ruleError(errs.Unauthenticated, opRun, RuleTokenRefused, nil)
	}
	return nil, unreachable(ctx)
}

// refusal turns the error of verify into the error of the login: an ID token
// that is refused ends it with its word as the rule.
func refusal(ctx context.Context, err error) error {
	if e, ok := errors.AsType[*idTokenError](err); ok {
		return ruleError(errs.Unauthenticated, opRun, e.word, nil)
	}
	return unreachable(ctx) // only an end of ctx reaches here, which unreachable reports as such
}

// nonceIs reports whether the token's nonce claim is a string equal to sent.
func (t verifiedToken) nonceIs(sent string) bool {
	return t.hasNonce && subtle.ConstantTimeCompare([]byte(t.nonce), []byte(sent)) == 1
}

// answerCode reads the answer of the provider once its state has matched
// (step 4): iss (RFC 9207), when present, is given once and equals the issuer,
// and is present when the provider says it sends it; an error ends the login;
// otherwise there is exactly one code.
func answerCode(q url.Values, issuer string, issRequired bool) (string, error) {
	iss := q["iss"]
	if len(iss) > 1 || (len(iss) == 1 && iss[0] != issuer) || (len(iss) == 0 && issRequired) {
		return "", ruleError(errs.Unauthenticated, opRun, RuleResponseIssuerMismatch, nil)
	}
	if q.Has("error") {
		return "", ruleError(errs.Unauthenticated, opRun, RuleLoginRefused, nil)
	}
	codes := q["code"]
	if len(codes) != 1 || codes[0] == "" {
		return "", ruleError(errs.Unauthenticated, opRun, RuleLoginMalformed, nil)
	}
	return codes[0], nil
}

// The callback page is fixed text that repeats nothing of the request.
const (
	pageAnswered   = "The answer was received. You can close this window and return to the terminal.\n"
	pageBadRequest = "bad request\n"
	pageNotFound   = "not found\n"
)

// callbackServer is the listener of the redirect URI (step 2) and the handler
// of its one answer (step 4). It listens on 127.0.0.1 only and serves one
// request per connection.
type callbackServer struct {
	srv   *http.Server
	ln    net.Listener
	host  string // 127.0.0.1:<port>, the Host a request must carry
	state string

	answers  chan url.Values // the query of the first request with the right state
	answered atomic.Bool
	dead     chan struct{} // closed when the listener failed by itself

	serving sync.WaitGroup // the goroutine that accepts
}

// startCallback listens on 127.0.0.1 on port, or on a port the system picks
// when it is 0, and starts answering. A port that is taken is RuleCannotListen.
func startCallback(port int, state string) (*callbackServer, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(loopbackIP, strconv.Itoa(port)))
	if err != nil {
		return nil, ruleError(errs.Unavailable, opRun, RuleCannotListen, nil) // the *net.OpError names the address
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, ruleError(errs.Unavailable, opRun, RuleCannotListen, nil)
	}
	c := &callbackServer{
		ln:      ln,
		host:    net.JoinHostPort(loopbackIP, strconv.Itoa(tcp.Port)),
		state:   state,
		answers: make(chan url.Values, 1),
		dead:    make(chan struct{}),
	}
	c.srv = &http.Server{
		Handler:           c,
		ReadHeaderTimeout: callbackTimeout,
		ReadTimeout:       callbackTimeout,
		WriteTimeout:      callbackTimeout,
		MaxHeaderBytes:    callbackHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0), // the default would write to the standard logger
	}
	c.srv.SetKeepAlivesEnabled(false)
	c.serving.Go(func() {
		if err := c.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			close(c.dead) // nothing can answer any more
		}
	})
	return c, nil
}

func (c *callbackServer) redirectURI() string { return "http://" + c.host + callbackPath }

// await waits for the first request with the right state, for at most limit.
// An end of ctx is RuleCanceled, and the limit is RuleLoginTimeout.
func (c *callbackServer) await(ctx context.Context, limit time.Duration) (url.Values, error) {
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	select {
	case q := <-c.answers:
		return q, nil
	case <-c.dead:
		return nil, ruleError(errs.Unavailable, opRun, RuleCannotListen, nil)
	case <-waitCtx.Done():
		if err := ctxError(ctx, opRun); err != nil {
			return nil, err
		}
		return nil, ruleError(errs.Unauthenticated, opRun, RuleLoginTimeout, nil)
	}
}

// close stops the listener and returns when the goroutine that accepts has
// returned. A response that is being written, such as the page of the answer
// that has just ended the wait, gets shutdownGrace to reach the browser before
// the connections are dropped; ctx ending, a Ctrl-C, drops them at once.
func (c *callbackServer) close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, shutdownGrace)
	defer cancel()
	if err := c.srv.Shutdown(ctx); err != nil {
		_ = c.srv.Close() // best-effort cleanup: what was left is dropped
	}
	c.serving.Wait()
}

// ServeHTTP implements http.Handler. Every response is the same kind of page,
// with the headers that keep a browser from caching it, sniffing it or sending
// the address on.
func (c *callbackServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	status, page := c.answer(r)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, page) // a browser that went away is not the login's concern
}

// answer decides what a request is. Only GET /callback with the Host of the
// redirect URI and exactly one state, equal in constant time, is the answer;
// the first one ends the wait and a later one is refused. Anything else gets a
// fixed 404 or 400 and the wait goes on, so a stray request from the same
// machine cannot end the login.
func (c *callbackServer) answer(r *http.Request) (int, string) {
	switch {
	case r.Host != c.host:
		return http.StatusBadRequest, pageBadRequest // a name that resolves to this address from a page elsewhere
	case r.URL.EscapedPath() != callbackPath:
		return http.StatusNotFound, pageNotFound
	case r.Method != http.MethodGet:
		return http.StatusBadRequest, pageBadRequest
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return http.StatusBadRequest, pageBadRequest
	}
	states := q["state"]
	if len(states) != 1 || subtle.ConstantTimeCompare([]byte(states[0]), []byte(c.state)) != 1 {
		return http.StatusBadRequest, pageBadRequest
	}
	if !c.answered.CompareAndSwap(false, true) {
		return http.StatusBadRequest, pageBadRequest
	}
	c.answers <- q // the buffer holds one, and only the request that won the swap sends
	return http.StatusOK, pageAnswered
}
