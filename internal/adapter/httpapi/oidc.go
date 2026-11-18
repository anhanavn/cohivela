package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/text"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Limits of an ID token (§9.3, "Verification") and of the discovery retry.
const (
	maxIDTokenBytes      = 16 << 10 // the whole compact token (§9.4)
	maxIDTokenIATSkew    = 60 * time.Second
	maxIDTokenLifetime   = 24 * time.Hour
	discoveryMinInterval = 10 * time.Second
	discoveryPath        = "/.well-known/openid-configuration"
	// maxNumericDate is 9999-12-31T23:59:59Z in Unix seconds. A claim beyond it
	// is no date a provider issues, and the bound keeps the conversion to
	// time.Time exact and its zero value (no claim) unambiguous.
	maxNumericDate = 253402300799
)

// The reasons a token is refused: the fixed words of the failure_reason log
// field (§9.7). They are the only text an error from Verify carries.
const (
	reasonMalformedIDToken  = "malformed_id_token"
	reasonAlgNotAllowed     = "alg_not_allowed"
	reasonExpired           = "expired"
	reasonIDTokenRejected   = "id_token_rejected"
	reasonAZPMismatch       = "azp_mismatch"
	reasonIATInvalid        = "iat_invalid"
	reasonLifetimeTooLong   = "lifetime_too_long"
	reasonSubjectInvalid    = "subject_invalid"
	reasonIssuerUnavailable = "issuer_unavailable"
)

// Sentinels of a failed discovery. They tell the two outcomes apart for serve
// (§9.3): an issuer that could not be reached, which the server survives, and
// a document that was fetched but cannot be used, which is a configuration
// error. Both appear only inside a *discoveryError.
var (
	errIssuerUnreachable = errors.New("issuer unreachable")
	errIssuerUnusable    = errors.New("issuer discovery document unusable")
)

// VerifiedIDToken is what a verified ID token proves: who the provider says the
// person is and when they last authenticated.
type VerifiedIDToken struct {
	// Issuer is the configured issuer, which every verified token carries
	// exactly.
	Issuer string
	// Subject is the token's sub, 1 to 255 characters.
	Subject string
	// AuthTime is when the person last authenticated, in UTC, or the zero time
	// when the token has no auth_time claim.
	AuthTime time.Time
}

// idTokenError is the error of a refused ID token. It carries one fixed reason
// word and keeps the cause for errors.Is and errors.As, but never prints it:
// the text of a library error can repeat claim values and URLs, and the token
// is a credential (GO-SEC-01, GO-LOG-02).
type idTokenError struct {
	reason string
	cause  error
}

func (e *idTokenError) Error() string { return "id token refused: " + e.reason }
func (e *idTokenError) Unwrap() error { return e.cause }

func refuse(reason string, cause error) error { return &idTokenError{reason: reason, cause: cause} }

// idTokenFailureReason returns the fixed reason word of an error from
// oidcVerifier.Verify, or "" when err is not a refusal of the token (the
// request context ended, for example).
func idTokenFailureReason(err error) string {
	if e, ok := errors.AsType[*idTokenError](err); ok {
		return e.reason
	}
	return ""
}

// discoveryError is the error of a failed discovery attempt: kind is one of the
// two sentinels and rule a fixed word that says what was wrong. Its text is
// those two only, never the cause, which for a request error repeats the URL.
type discoveryError struct {
	kind  error
	rule  string
	cause error
}

func (e *discoveryError) Error() string { return e.kind.Error() + ": " + e.rule }

func (e *discoveryError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.kind}
	}
	return []error{e.kind, e.cause}
}

func discoveryFailure(kind error, rule string, cause error) error {
	return &discoveryError{kind: kind, rule: rule, cause: cause}
}

// discoveryRule returns the fixed rule word of a failed discovery, or "".
func discoveryRule(err error) string {
	if e, ok := errors.AsType[*discoveryError](err); ok {
		return e.rule
	}
	return ""
}

// discovered is the outcome of a successful discovery. It never changes.
type discovered struct {
	algs     []string // the document's algorithms that Cohivela accepts, never empty
	verifier *oidc.IDTokenVerifier
}

// oidcVerifier verifies the ID tokens of the one configured issuer (§9.3). It
// reads the issuer's discovery document once per process, with go-oidc
// verifying the signature and the standard claims against it, and adds the
// checks go-oidc does not make. It is safe for concurrent use. It logs nothing
// but the one line of each request to the issuer (loggedEgress).
//
// go-oidc is used for its key set and its verifier only. It checks the
// signature before iss, aud and exp, and fetches the JWKS again after any
// signature failure, even for a key ID it knows: the egress transport is what
// bounds those fetches to one per minute (egress.go).
type oidcVerifier struct {
	issuer   string
	clientID string
	clock    clock.Clock
	egress   *egress
	client   *http.Client

	// process is the verifier's one long-lived context: the context serve gives
	// the API, without its cancellation. It carries the process's values and none
	// of a request's. Every lazy discovery attempt and the key set run on it, never
	// on the context of the request that happens to need them.
	//
	// GO-CTX-02 exception: go-oidc's RemoteKeySet takes one context when it is
	// built and uses it for every later JWKS fetch, so that context must outlive
	// any request. Nothing here ends on it: the client's 10-second timeout bounds
	// each request to the issuer.
	process context.Context

	ready atomic.Pointer[discovered] // set once, by the first successful discovery

	mu         sync.Mutex // guards the three fields below
	attempting bool       // a discovery attempt is in flight
	tried      bool       // an attempt has finished
	lastTry    time.Time  // when the last attempt finished
}

// newOIDCVerifier returns a verifier for tokens of issuer (an https URL, as
// settings.go validates it) issued to clientID. ctx is the process's context:
// the verifier keeps its values and not its cancellation, for the key set and
// for lazy discovery attempts (see oidcVerifier.process); a request's context
// must never be passed. A nil base is the production transport: system roots,
// TLS 1.2 or later. Tests pass the transport of their fake issuer. Each request
// to the issuer logs one line to log (target and outcome only, see
// loggedEgress); a nil log logs nothing.
func newOIDCVerifier(ctx context.Context, issuer, clientID string, clk clock.Clock, base http.RoundTripper, log *slog.Logger) *oidcVerifier {
	e := newEgress(base, clk, issuer)
	var rt http.RoundTripper = e
	if log != nil {
		rt = &loggedEgress{e: e, log: log}
	}
	return &oidcVerifier{
		issuer: issuer, clientID: clientID, clock: clk, egress: e, client: newEgressClient(rt),
		process: context.WithoutCancel(ctx),
	}
}

// Discover fetches the issuer's discovery document now, unless an earlier call
// has already succeeded, and returns nil once the verifier can verify tokens.
// ctx is the caller's, and it ends the fetch: serve passes its signal context
// with the start timeout. The error wraps errIssuerUnreachable when the issuer
// could not be reached (a network error, an end of ctx, or an HTTP status other
// than 200) and errIssuerUnusable when a document was fetched that cannot be
// used. It ignores the ten-second spacing of the lazy retries, which it also
// counts as an attempt, and does not wait for an attempt that another call has
// in flight: that is unreachable. The key set it builds runs on the verifier's
// own context, never on ctx.
func (v *oidcVerifier) Discover(ctx context.Context) error {
	_, err := v.try(ctx, false)
	return err
}

// Available reports whether discovery has succeeded, trying it first when it has
// not and the ten-second spacing of the lazy retries allows. It returns nil when
// Verify can check tokens, and otherwise the error Discover gives, or one for
// "not attempted" when the spacing or another caller's attempt in flight kept
// this call from trying. It never waits for another caller's attempt.
//
// The attempt belongs to the process and not to the request that made it, so it
// runs on the verifier's own context and ignores the request's: a client that
// hangs up cannot fail it. The request that made it waits for it, for at most
// the client's 10-second timeout. That is why the request's context is not
// used here.
func (v *oidcVerifier) Available(context.Context) error {
	_, err := v.try(v.process, true)
	return err
}

// Verify checks a raw ID token and returns what it proves. Every refusal is an
// error whose reason idTokenFailureReason reads: malformed_id_token,
// alg_not_allowed, expired, id_token_rejected, azp_mismatch, iat_invalid,
// lifetime_too_long, subject_invalid, or issuer_unavailable when discovery has
// not succeeded. A request context that ends gives that context's error
// instead.
//
// The order is: the token's shape, its alg against the fixed allow-list and its
// typ, all before the issuer is contacted; discovery (retried at most once every
// ten seconds, never waiting for another caller's attempt, and on the
// verifier's own context); go-oidc; then the checks of §9.3 that go-oidc does
// not make. ctx is the request's and serves go-oidc: it ends a wait for the
// key set.
func (v *oidcVerifier) Verify(ctx context.Context, raw string) (VerifiedIDToken, error) {
	alg, err := checkHeader(raw)
	if err != nil {
		return VerifiedIDToken{}, err
	}
	d, err := v.try(v.process, true) // the request's ctx is for d.verifier below
	if err != nil {
		return VerifiedIDToken{}, refuse(reasonIssuerUnavailable, err)
	}
	if !slices.Contains(d.algs, alg) { // the document may list fewer than Cohivela accepts
		return VerifiedIDToken{}, refuse(reasonAlgNotAllowed, nil)
	}
	tok, err := d.verifier.Verify(ctx, raw)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return VerifiedIDToken{}, fmt.Errorf("verify id token: %w", cerr)
		}
		if _, ok := errors.AsType[*oidc.TokenExpiredError](err); ok {
			return VerifiedIDToken{}, refuse(reasonExpired, err)
		}
		return VerifiedIDToken{}, refuse(reasonIDTokenRejected, err)
	}
	return v.checkClaims(tok, v.clock.Now())
}

// checkClaims makes the checks of §9.3 that go-oidc does not: iss exactly equal
// (go-oidc accepts "accounts.google.com" for Google's issuer), exp strictly in
// the future, azp, iat, the lifetime, sub and auth_time. The claims it reads
// itself it reads by their exact names: encoding/json into a struct would match
// "AZP" or "Sub" too.
func (v *oidcVerifier) checkClaims(tok *oidc.IDToken, now time.Time) (VerifiedIDToken, error) {
	var claims map[string]json.RawMessage
	if err := tok.Claims(&claims); err != nil {
		return VerifiedIDToken{}, refuse(reasonIDTokenRejected, err)
	}
	if tok.Issuer != v.issuer {
		return VerifiedIDToken{}, refuse(reasonIDTokenRejected, nil)
	}
	if !tok.Expiry.After(now) { // go-oidc lets exp == now pass
		return VerifiedIDToken{}, refuse(reasonExpired, nil)
	}
	if !azpValid(claims["azp"], len(tok.Audience), v.clientID) {
		return VerifiedIDToken{}, refuse(reasonAZPMismatch, nil)
	}
	iat, ok := numericDate(claims["iat"])
	if !ok || iat.After(now.Add(maxIDTokenIATSkew)) {
		return VerifiedIDToken{}, refuse(reasonIATInvalid, nil)
	}
	if tok.Expiry.Sub(iat) > maxIDTokenLifetime {
		return VerifiedIDToken{}, refuse(reasonLifetimeTooLong, nil)
	}
	var sub string
	if err := json.Unmarshal(claims["sub"], &sub); err != nil || text.Chars(sub, tenancy.MaxSubjectChars) != "" {
		return VerifiedIDToken{}, refuse(reasonSubjectInvalid, nil)
	}
	out := VerifiedIDToken{Issuer: v.issuer, Subject: sub}
	if raw, present := claims["auth_time"]; present {
		authTime, ok := numericDate(raw)
		if !ok { // a claim that is there but unusable: refuse, never treat as absent
			return VerifiedIDToken{}, refuse(reasonIDTokenRejected, nil)
		}
		out.AuthTime = authTime
	}
	return out, nil
}

// azpValid applies the azp rule of §9.3: when the claim is present it is the
// client ID, and it is present whenever the audience has more than one value.
// An azp that is not a JSON string, or is null, is present and wrong.
func azpValid(azp json.RawMessage, audiences int, clientID string) bool {
	if azp == nil {
		return audiences <= 1
	}
	var s string
	return json.Unmarshal(azp, &s) == nil && s == clientID
}

// numericDate reads a JSON number of seconds since the epoch (RFC 7519 §2) as a
// UTC time, dropping the fraction as go-oidc does for exp. A missing claim, a
// string (which encoding/json would still read into a json.Number), null or a
// date outside 1970 to 9999 is not ok.
func numericDate(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return time.Time{}, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f < 0 || f > maxNumericDate {
		return time.Time{}, false
	}
	return time.Unix(int64(math.Floor(f)), 0).UTC(), true
}

// checkHeader checks that raw has the shape of a compact JWS and returns the alg
// of its JOSE header, which must be one of RS256, PS256 and ES256: none, the
// HMAC algorithms and the rest never reach go-oidc. A typ of an OAuth access
// token (at+jwt, RFC 9068 §4) is refused too: an access token is not an ID
// token, whatever else it carries. It is cheap and makes no network call, so it
// runs first. The shape is exactly three base64url segments of a token of at
// most 16 KiB; the alphabet check also keeps a JSON serialization (which
// go-jose would parse) and whitespace (which it would strip) out.
func checkHeader(raw string) (string, error) {
	if len(raw) > maxIDTokenBytes || strings.Count(raw, ".") != 2 || !compactAlphabet(raw) {
		return "", refuse(reasonMalformedIDToken, nil)
	}
	segment, _, _ := strings.Cut(raw, ".")
	headerJSON, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return "", refuse(reasonMalformedIDToken, nil)
	}
	// A map, so that the members are "alg" and "typ" exactly, as go-jose reads
	// them, and not any spelling that encoding/json would match.
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return "", refuse(reasonMalformedIDToken, nil)
	}
	rawAlg, ok := header["alg"]
	var alg string
	if !ok || json.Unmarshal(rawAlg, &alg) != nil {
		return "", refuse(reasonMalformedIDToken, nil)
	}
	switch alg {
	case oidc.RS256, oidc.PS256, oidc.ES256:
	default:
		return "", refuse(reasonAlgNotAllowed, nil)
	}
	// The media type may be written with or without "application/", in any case
	// (RFC 7515 §4.1.9). A typ that is not a string is not an access token's.
	var typ string
	if json.Unmarshal(header["typ"], &typ) == nil {
		switch strings.ToLower(typ) {
		case "at+jwt", "application/at+jwt":
			return "", refuse(reasonIDTokenRejected, nil)
		}
	}
	return alg, nil
}

// compactAlphabet reports whether s holds only base64url characters and dots.
func compactAlphabet(s string) bool {
	for i := range len(s) {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// try returns the result of discovery, attempting it when it has not succeeded.
// fetchCtx is the context of the fetch of the document: the caller's at start,
// the verifier's own for a lazy attempt. With spaced it respects the ten-second
// interval between attempts; either way at most one attempt is in flight and a
// caller that cannot attempt gets an error at once instead of waiting for the
// one that can.
func (v *oidcVerifier) try(fetchCtx context.Context, spaced bool) (*discovered, error) {
	if d := v.ready.Load(); d != nil {
		return d, nil
	}
	if !v.claim(spaced) {
		if d := v.ready.Load(); d != nil { // an attempt succeeded while we looked
			return d, nil
		}
		return nil, discoveryFailure(errIssuerUnreachable, "not_attempted", nil)
	}
	defer v.release()
	d, err := v.discover(fetchCtx)
	if err != nil {
		return nil, err
	}
	v.ready.Store(d) // before release: a caller that claims next sees it
	return d, nil
}

// claim reserves the one attempt in flight. It refuses when discovery has
// succeeded or an attempt is running and, when spaced, within ten seconds of
// the end of the last attempt, on the injected clock.
func (v *oidcVerifier) claim(spaced bool) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ready.Load() != nil || v.attempting {
		return false
	}
	if spaced && v.tried && v.clock.Now().Sub(v.lastTry) < discoveryMinInterval {
		return false
	}
	v.attempting = true
	return true
}

func (v *oidcVerifier) release() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.attempting, v.tried, v.lastTry = false, true, v.clock.Now()
}

// discoveryDocument is the part of the discovery document Cohivela reads, each
// member read by its exact name.
type discoveryDocument struct {
	Issuer  string
	JWKSURI string
	Algs    []string
}

// parseDiscoveryDocument reads the three members Cohivela uses. They are found by
// their exact names ("issuer", not "Issuer"), as the claims and the JOSE header
// are: decoding into a struct with encoding/json would take any spelling, and
// let a second, differently cased member decide which issuer the document names.
// A member that is absent is left empty; one of the wrong type is an error.
func parseDiscoveryDocument(body []byte) (discoveryDocument, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		return discoveryDocument{}, err
	}
	var doc discoveryDocument
	for _, m := range []struct {
		name string
		dst  any
	}{
		{"issuer", &doc.Issuer},
		{"jwks_uri", &doc.JWKSURI},
		{"id_token_signing_alg_values_supported", &doc.Algs},
	} {
		if raw, ok := members[m.name]; ok {
			if err := json.Unmarshal(raw, m.dst); err != nil {
				return discoveryDocument{}, err
			}
		}
	}
	return doc, nil
}

// discover fetches and checks the discovery document and builds the verifier
// from it. It does not use go-oidc's NewProvider: Cohivela fetches the document
// itself, through the egress client, so that every request to the issuer obeys
// §9.3.
//
// fetchCtx ends the fetch of the document and nothing after it. The key set is
// built on the verifier's own context, which it keeps for all its later fetches
// (see oidcVerifier.process), so it must not be one that ends with a request or
// with the start-up timeout.
func (v *oidcVerifier) discover(fetchCtx context.Context) (*discovered, error) {
	doc, err := v.fetchDocument(fetchCtx)
	if err != nil {
		return nil, err
	}
	if doc.Issuer != v.issuer {
		return nil, discoveryFailure(errIssuerUnusable, "issuer_mismatch", nil)
	}
	algs := acceptedAlgs(doc.Algs)
	if len(algs) == 0 {
		return nil, discoveryFailure(errIssuerUnusable, "no_allowed_algorithm", nil)
	}
	// The last check, and before any JWKS request: it allows the JWKS host and
	// starts the rate limit of its path. It also refuses a jwks_uri that is not
	// https.
	if err := v.egress.allowJWKS(doc.JWKSURI); err != nil {
		return nil, discoveryFailure(errIssuerUnusable, "jwks_uri_invalid", err)
	}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(v.process, v.client), doc.JWKSURI)
	verifier := oidc.NewVerifier(v.issuer, keys, &oidc.Config{
		ClientID:             v.clientID,
		SupportedSigningAlgs: algs,
		Now:                  v.clock.Now,
	})
	return &discovered{algs: algs, verifier: verifier}, nil
}

// fetchDocument GETs the discovery document. A failure to get an answer is
// unreachable, whether the network failed or ctx ended; an answer that cannot be
// read as a document is unusable.
func (v *oidcVerifier) fetchDocument(ctx context.Context) (discoveryDocument, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(v.issuer, "/")+discoveryPath, nil)
	if err != nil {
		return discoveryDocument{}, discoveryFailure(errIssuerUnusable, "issuer_url_invalid", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		// The error is a *url.Error that names the URL: kept as the cause, never printed.
		return discoveryDocument{}, discoveryFailure(errIssuerUnreachable, "request_failed", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return discoveryDocument{}, discoveryFailure(errIssuerUnreachable, "http_status", nil)
	}
	body, err := io.ReadAll(resp.Body)
	switch {
	case errors.Is(err, errEgressTooLarge):
		return discoveryDocument{}, discoveryFailure(errIssuerUnusable, "body_too_large", err)
	case err != nil:
		return discoveryDocument{}, discoveryFailure(errIssuerUnreachable, "request_failed", err)
	}
	doc, err := parseDiscoveryDocument(body)
	if err != nil {
		return discoveryDocument{}, discoveryFailure(errIssuerUnusable, "malformed_document", err)
	}
	return doc, nil
}

// acceptedAlgs is the intersection of the document's algorithms and the ones
// Cohivela accepts, in a fixed order.
func acceptedAlgs(listed []string) []string {
	var out []string
	for _, alg := range []string{oidc.RS256, oidc.PS256, oidc.ES256} {
		if slices.Contains(listed, alg) {
			out = append(out, alg)
		}
	}
	return out
}
