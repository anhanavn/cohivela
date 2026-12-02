package login

// The stored login in use: its renewal and its revocation (09 §9.6, Stored
// login, Renewal and logout). Credential returns the ID token a request sends
// and renews the login first when it is about to expire; Logout removes the
// login and then revokes its refresh token at the provider. Both reach the
// provider only through the egress of egress.go, and neither ever puts a
// token, a path, a URL or a word of the provider in an error (GO-SEC-01).

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// The rules of a renewal besides those of the stored login and of the flow
// (09 §9.6, Login errors). The operations are "login.Credential" and
// "login.Logout".
const (
	// RuleLoginRequired (unauthenticated): the stored login has expired and
	// cannot be renewed: the provider refused the refresh token
	// (invalid_grant), answered with no ID token or with one that fails a
	// check, or there is no refresh token.
	RuleLoginRequired = "login_required"
	// RuleAnotherAccount (unauthenticated): the login stored when the renewal
	// began is another account's than the one the command started with.
	RuleAnotherAccount = "another_account"
)

const (
	opCredential = "login.Credential"

	// renewSkew is how close to its exp an ID token is renewed (09 §9.6,
	// Renewal): at most this far ahead on the CLI's clock.
	renewSkew = 60 * time.Second
	// renewLimit is how long a renewal may take once it holds the lock.
	renewLimit = 20 * time.Second

	errorInvalidGrant = "invalid_grant" // RFC 6749 §5.2
)

// The programmer's errors of Credential and Logout: these have no default.
var (
	errMissingCredentialDeps = errors.New("login.Credential: the store and the clock are required")
	errMissingLogoutDeps     = errors.New("login.Logout: the store is required")
)

// SessionDeps is what a renewal and a revocation take from outside, so that a
// test controls it.
type SessionDeps struct {
	// Clock is the CLI's clock: it decides when an ID token is close to its
	// exp and checks the new one (required by Credential).
	Clock clock.Clock
	// Transport sends the requests to the issuer; nil is the production
	// transport (as Deps.Transport).
	Transport http.RoundTripper
	// RequestTimeout and RenewLimit are the 10 seconds of a request to the
	// issuer and the 20 seconds of a renewal when zero. A test shortens them.
	RequestTimeout time.Duration
	RenewLimit     time.Duration
}

func (d SessionDeps) requestTimeout() time.Duration {
	if d.RequestTimeout > 0 {
		return d.RequestTimeout
	}
	return requestTimeout
}

func (d SessionDeps) renewLimit() time.Duration {
	if d.RenewLimit > 0 {
		return d.RenewLimit
	}
	return renewLimit
}

func (d SessionDeps) transport() http.RoundTripper {
	if d.Transport != nil {
		return d.Transport
	}
	return defaultTransport()
}

func loginRequired(op string) error {
	return ruleError(errs.Unauthenticated, op, RuleLoginRequired, nil)
}

// Credential returns the ID token a request to the server of key sends, and the
// key of the login it comes from with every member set (key itself holds only the
// settings that are set): the login a command acts for, which a step-up of that
// command must still find. The stored login must be for key (RuleNotLoggedIn
// otherwise). When the token's
// exp is at most 60 seconds ahead on d.Clock it is renewed first, once, under
// the file lock: the lock is held from the read of the file to its write, and
// the file is read again after it is taken, so of several commands that find
// the same login about to expire one sends the refresh token and the others
// use what it stored. The provider rotates the refresh token, and sending a
// spent one would be taken for theft and end the login.
//
// Without a refresh token the ID token is used until its exp, then
// RuleLoginRequired. After the lock is taken, a login that is gone or is for
// another server, issuer or client ID ends the command as RuleNotLoggedIn
// with nothing sent, and one of another subject as RuleAnotherAccount.
//
// A renewal ends as RuleLoginRequired when the provider says invalid_grant,
// answers with no ID token, or answers with one that fails a check; the file
// is left as it was. A provider that cannot be reached, or that answers with
// a status that is not an OAuth error, ends it as unavailable with
// RuleIssuerUnreachable, also with the file as it was: the refresh token may
// have been spent (09 §9.10). Any other OAuth error is RuleTokenRefused.
// Errors of the store are those of Store.Update. No error holds a token.
func Credential(ctx context.Context, s *Store, key Key, d SessionDeps) (string, Key, error) {
	if s == nil || d.Clock == nil {
		return "", Key{}, errMissingCredentialDeps
	}
	l, err := s.Load(ctx, key)
	if err != nil {
		return "", Key{}, err
	}
	started, ok := readStored(l.IDToken)
	if !ok {
		return "", Key{}, malformed(opCredential)
	}
	switch decide(started.exp, l.RefreshToken != "", d.Clock.Now()) {
	case actionUse:
		return l.IDToken, l.Key(), nil
	case actionEnd:
		return "", Key{}, loginRequired(opCredential)
	}
	r := renewal{deps: d, started: started}
	// The key of the login this command read, with every member set: a login
	// replaced by another's while the command waits for the lock is detected.
	updated, err := s.Update(ctx, l.Key(), r.renew)
	if err != nil {
		return "", Key{}, err
	}
	return updated.IDToken, updated.Key(), nil
}

type action int

const (
	actionUse   action = iota // send the ID token as it is
	actionRenew               // send the refresh token first
	actionEnd                 // the login is over
)

// decide is the rule of 09 §9.6, Renewal: an ID token whose exp is at most 60
// seconds ahead is renewed when there is a refresh token; without one it is
// used until exp, which the server counts as expired from the instant it is
// reached (09 §9.3, step 7).
func decide(exp time.Time, refreshable bool, now time.Time) action {
	switch {
	case exp.Sub(now) > renewSkew:
		return actionUse
	case refreshable:
		return actionRenew
	case exp.After(now):
		return actionUse
	}
	return actionEnd
}

// renewal is one renewal: what the command read before it asked for the lock.
type renewal struct {
	deps    SessionDeps
	started storedToken
}

// renew is the function of Store.Update: it runs with the lock held and the
// file read again. Nil tokens leave the file as it is.
func (r renewal) renew(ctx context.Context, cur Login) (*Tokens, error) {
	stored, ok := readStored(cur.IDToken)
	switch {
	case !ok || !validIssuer(cur.Issuer):
		return nil, malformed(opCredential)
	case stored.sub != r.started.sub:
		return nil, ruleError(errs.Unauthenticated, opCredential, RuleAnotherAccount, nil)
	}
	switch decide(stored.exp, cur.RefreshToken != "", r.deps.Clock.Now()) {
	case actionUse:
		return nil, nil // another command has renewed it, or it needs none
	case actionEnd:
		return nil, loginRequired(opCredential)
	}
	rctx, cancel := context.WithTimeout(ctx, r.deps.renewLimit())
	defer cancel()
	tokens, err := r.refresh(rctx, cur, stored)
	if err != nil {
		return nil, renewalError(ctx, err)
	}
	return tokens, nil
}

// refresh is the renewal against the provider (09 §9.6, Renewal): the
// discovery document and the key set first, then the refresh token once, then
// the checks of step 6 and of the renewal. It writes nothing.
func (r renewal) refresh(ctx context.Context, cur Login, stored storedToken) (*Tokens, error) {
	eg := newEgress(r.deps.transport(), cur.Issuer)
	client := newClient(eg, r.deps.requestTimeout())
	defer client.CloseIdleConnections()

	p, err := discover(ctx, client, eg, cur.Issuer)
	if err != nil {
		return nil, err
	}
	keySet, err := fetchKeySet(ctx, client, p.jwksURI)
	if err != nil {
		return nil, err
	}
	v, err := newVerifier(ctx, p, cur.ClientID, r.deps.Clock, keySet)
	if err != nil {
		return nil, err
	}
	tok, err := refreshGrant(ctx, eg, client.Timeout, p.tokenEndpoint, cur)
	if err != nil {
		return nil, err
	}
	// A missing id_token, or one that is not a JSON string, is the empty token,
	// which fails the first check.
	raw, _ := tok.Extra("id_token").(string)
	claims, err := v.verify(ctx, raw)
	if err != nil {
		if _, ok := errors.AsType[*idTokenError](err); ok {
			return nil, loginRequired(opCredential)
		}
		return nil, err // only an end of ctx reaches here
	}
	if !renewable(stored, claims) {
		return nil, loginRequired(opCredential)
	}
	// A rotated refresh token replaces the old one; a provider that sends none
	// keeps the old one valid.
	refresh := tok.RefreshToken
	if refresh == "" {
		refresh = cur.RefreshToken
	}
	return &Tokens{IDToken: raw, RefreshToken: refresh}, nil
}

// refreshGrant sends the refresh token once, as a public client, and returns
// the answer. An OAuth error is a refusal (invalid_grant ends the login); every
// other failure is an issuer that cannot be reached, with the library's text
// dropped because it can hold the provider's body and its error_description.
func refreshGrant(ctx context.Context, e *egress, timeout time.Duration, tokenURL string, cur Login) (*oauth2.Token, error) {
	oc := &oauth2.Config{
		ClientID: cur.ClientID,
		Endpoint: oauth2.Endpoint{TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
	// The same egress as the code exchange of a login, with the rules for the
	// answer of a token endpoint on top.
	tokenClient := newClient(tokenAnswers{rt: e}, timeout)
	src := oc.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, tokenClient), &oauth2.Token{RefreshToken: cur.RefreshToken})
	tok, err := src.Token()
	if err == nil {
		return tok, nil
	}
	if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok && re.ErrorCode != "" {
		if re.ErrorCode == errorInvalidGrant {
			return nil, loginRequired(opCredential)
		}
		return nil, ruleError(errs.Unauthenticated, opCredential, RuleTokenRefused, nil)
	}
	return nil, errAnswerUnusable
}

// renewalError ends a renewal that failed. An end of the command's own ctx is
// RuleCanceled; the renewal's own time limit, which ends a request without
// ending ctx, is an issuer that did not answer; the errors of the steps keep
// their kind and rule under this operation.
func renewalError(ctx context.Context, err error) error {
	if cerr := ctxError(ctx, opCredential); cerr != nil {
		return cerr
	}
	if e, ok := errors.AsType[*errs.Error](err); ok && !(e.Kind == errs.Unavailable && e.Detail["rule"] == RuleCanceled) {
		return errs.E(e.Kind, opCredential, maps.Clone(e.Detail), e.Err)
	}
	return ruleError(errs.Unavailable, opCredential, RuleIssuerUnreachable, nil)
}

// renewable applies the rules of 09 §9.6, Renewal, to a renewed ID token that
// has passed step 6: iss, sub and azp equal the stored token's, aud holds the
// same set of values, a nonce that is present is the stored one, and
// auth_time is neither new nor later (OIDC Core §12.2): a renewal never makes
// the login look more recent than it was, which a step-up depends on.
func renewable(stored storedToken, got verifiedToken) bool {
	switch {
	case got.iss != stored.iss, got.sub != stored.sub, got.azp != stored.azp:
		return false
	case !sameSet(got.aud, stored.aud):
		return false
	case got.hasNonce && !(stored.hasNonce && subtle.ConstantTimeCompare([]byte(got.nonce), []byte(stored.nonce)) == 1):
		return false
	case !got.authTime.IsZero() && (!stored.hasAuthTime || got.authTime.After(stored.authTime)):
		return false
	}
	return true
}

// sameSet reports whether a and b hold the same values, whatever their order
// and repetitions: a string and a list of that one string are the same set.
func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// storedToken is what the ID token in the login file says. It is read without
// checking the signature: the token was verified when it was stored, the file is
// the person's own (09 §9.6, Safe or refused), and the server checks the token
// again on every request. It only decides when to renew and what a renewed
// token is compared with.
type storedToken struct {
	iss, sub, azp string
	aud           []string
	exp           time.Time
	authTime      time.Time
	hasAuthTime   bool
	nonce         string
	hasNonce      bool
}

// readStored reads the claims of a compact ID token by their exact names.
// A token that has not the claims a verified one has is not ok: the file is
// malformed.
func readStored(raw string) (storedToken, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return storedToken{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return storedToken{}, false
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil || claims == nil {
		return storedToken{}, false
	}
	var (
		t  storedToken
		ok bool
	)
	if !jsonString(claims["iss"], &t.iss) || !jsonString(claims["sub"], &t.sub) {
		return storedToken{}, false
	}
	if t.exp, ok = numericDate(claims["exp"]); !ok {
		return storedToken{}, false
	}
	if t.aud, ok = audiences(claims["aud"]); !ok {
		return storedToken{}, false
	}
	if rawAZP, present := claims["azp"]; present && !jsonString(rawAZP, &t.azp) {
		return storedToken{}, false
	}
	if rawTime, present := claims["auth_time"]; present {
		if t.authTime, ok = numericDate(rawTime); !ok {
			return storedToken{}, false
		}
		t.hasAuthTime = true
	}
	if rawNonce, present := claims["nonce"]; present {
		if !jsonString(rawNonce, &t.nonce) {
			return storedToken{}, false
		}
		t.hasNonce = true
	}
	return t, true
}

// audiences reads aud, a string or a list of strings (RFC 7519 §4.1.3).
func audiences(raw json.RawMessage) ([]string, bool) {
	var one string
	if jsonString(raw, &one) {
		return []string{one}, true
	}
	var list []string
	if jsonStrings(raw, &list) {
		return list, true
	}
	return nil, false
}

// Revocation is what a logout did about the refresh token (09 §9.6,
// Documents of the new commands): the word of `cohivela.logout.v1`.
type Revocation string

// The outcomes of a revocation.
const (
	// RevocationRevoked: the provider's revocation endpoint answered 200.
	RevocationRevoked Revocation = "revoked"
	// RevocationNotSupported: the discovery document names no revocation
	// endpoint.
	RevocationNotSupported Revocation = "not_supported"
	// RevocationFailed: not confirmed. It includes a file that was unsafe or
	// malformed, whose refresh token was never read.
	RevocationFailed Revocation = "failed"
	// RevocationNone: there was nothing to revoke, no login or no refresh
	// token.
	RevocationNone Revocation = "none"
)

// LogoutResult is what Logout did. It holds no token.
type LogoutResult struct {
	// Removed is true when a login file was there and is gone.
	Removed bool
	// Revocation is what became of the refresh token.
	Revocation Revocation
}

// Logout removes the stored login, whatever it is for (the CLI's COHIVELA_TOKEN
// and OIDC settings are not read), and then, when the file held a refresh
// token, reads the discovery document of the file's issuer and revokes the
// token at its revocation endpoint (RFC 7009), if it names one (09 §9.6,
// Stored login). Deleting comes first and a failed revocation, an end of ctx
// included, does not undo it: the result says so and the error is nil.
// Without a login it succeeds with Removed false. Only the errors of
// Store.Delete are returned, and then nothing was revoked.
func Logout(ctx context.Context, s *Store, d SessionDeps) (LogoutResult, error) {
	if s == nil {
		return LogoutResult{}, errMissingLogoutDeps
	}
	deleted, err := s.Delete(ctx)
	if err != nil {
		return LogoutResult{}, err
	}
	switch {
	case !deleted.Removed:
		return LogoutResult{Revocation: RevocationNone}, nil
	case deleted.Login == nil:
		return LogoutResult{Removed: true, Revocation: RevocationFailed}, nil
	case deleted.Login.RefreshToken == "":
		return LogoutResult{Removed: true, Revocation: RevocationNone}, nil
	}
	return LogoutResult{Removed: true, Revocation: revoke(ctx, d, *deleted.Login)}, nil
}

// revoke asks the provider to revoke the refresh token of l. The revocation
// host is allowed here and nowhere else: a login and a renewal never contact it.
func revoke(ctx context.Context, d SessionDeps, l Login) Revocation {
	if !validIssuer(l.Issuer) {
		return RevocationFailed
	}
	eg := newEgress(d.transport(), l.Issuer)
	client := newClient(eg, d.requestTimeout())
	defer client.CloseIdleConnections()

	p, err := discover(ctx, client, eg, l.Issuer)
	if err != nil {
		return RevocationFailed
	}
	if p.revocationEndpoint == "" {
		return RevocationNotSupported
	}
	eg.allow(p.revocationEndpoint)
	form := url.Values{"token": {l.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {l.ClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.revocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return RevocationFailed // dropped: the error repeats the URL
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return RevocationFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return RevocationFailed
	}
	return RevocationRevoked
}
