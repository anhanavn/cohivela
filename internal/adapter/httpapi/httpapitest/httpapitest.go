// Package httpapitest provides a fake OpenID Connect issuer for the tests of
// adapter/httpapi and of the CLI's login: a TLS server that serves a discovery
// document and a JWKS, mints ID tokens, correct or deliberately broken, and
// plays the provider side of the authorization code flow with PKCE (an
// authorization endpoint, a token endpoint with refresh-token rotation and a
// revocation endpoint; oauth.go). It also holds the table of ID tokens that
// the server's verifier and the CLI's run alike (IDTokenCases; idtokens.go).
// Only _test.go files import it (GO-LAYOUT-12).
//
// The fake is as strict as the standards it imitates: base64url without
// padding (RFC 7515), RS256 and PS256 as RFC 7518 §3.3 and §3.5 define them
// (PSS with a salt as long as the hash), ES256 as a fixed 64-byte r||s
// (RFC 7518 §3.4) and JWKs as RFC 7517 and RFC 7518 §6 write them.
package httpapitest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/clock"
)

// The signing algorithms of the fake issuer. Each has its own key ID.
const (
	RS256 = "RS256"
	PS256 = "PS256"
	ES256 = "ES256"
)

// Paths the issuer serves, relative to its URL.
const (
	DiscoveryPath = "/.well-known/openid-configuration"
	JWKSPath      = "/jwks"
	AuthorizePath = "/authorize"
	TokenPath     = "/token"
	RevokePath    = "/revoke"
)

// DefaultClientID is the ClientID of a new Issuer.
const DefaultClientID = "cohivela-test"

const (
	rsaBits        = 2048
	ecCoordinate   = 32 // bytes of a P-256 coordinate, of r and of s
	defaultSubject = "test-subject"
	tokenLifetime  = time.Hour
)

// Issuer is a fake OIDC issuer on a TLS test server. Its methods are safe
// for concurrent use, except that ClientID must be set before the issuer is
// used. Mint and Rotate report a failure to the test with t.Fatalf, so call
// them from the test's goroutine.
type Issuer struct {
	// ClientID is the audience Claims puts in a token, and the only client ID
	// the authorization, token and revocation endpoints accept.
	ClientID string

	t      testing.TB
	srv    *httptest.Server
	clock  clock.Clock
	closed chan struct{} // closed before the server, so a stalled handler returns

	generation atomic.Int64
	hits       map[string]*atomic.Int64 // one counter per served path; never written after NewIssuer

	mu        sync.Mutex
	keys      *keySet
	discovery func(doc map[string]any)
	overrides map[string]http.Handler
	behavior  Behavior
	idFaults  map[Grant]IDTokenFault

	oauth *oauthState // has its own lock
}

// IssuerOption changes how NewIssuer builds an Issuer.
type IssuerOption func(*Issuer)

// WithClock sets the clock the token and authorization endpoints read: the
// iat, exp and auth_time of an ID token, the age of an authorization code and
// the moment a person logs in. The default is clock.System. A test that
// asserts a time passes a fixed or settable clock (GO-TIME-01).
func WithClock(c clock.Clock) IssuerOption {
	return func(i *Issuer) { i.clock = c }
}

// NewIssuer starts a fake issuer that t's cleanup closes. It generates one
// RSA key (published twice, as the RS256 and the PS256 key, with distinct
// key IDs) and one ECDSA P-256 key.
func NewIssuer(t testing.TB, opts ...IssuerOption) *Issuer {
	t.Helper()
	i := &Issuer{
		ClientID:  DefaultClientID,
		t:         t,
		clock:     clock.System{},
		closed:    make(chan struct{}),
		hits:      make(map[string]*atomic.Int64),
		overrides: make(map[string]http.Handler),
		idFaults:  make(map[Grant]IDTokenFault),
		oauth:     newOAuthState(),
	}
	for _, path := range []string{DiscoveryPath, JWKSPath, AuthorizePath, TokenPath, RevokePath} {
		i.hits[path] = new(atomic.Int64)
	}
	for _, opt := range opts {
		opt(i)
	}
	keys, err := newKeySet(i.generation.Add(1))
	if err != nil {
		t.Fatalf("httpapitest: generate keys: %v", err)
	}
	i.keys = keys
	i.srv = httptest.NewTLSServer(http.HandlerFunc(i.serve))
	t.Cleanup(i.srv.Close)
	// Cleanups run last in, first out: this one frees the stalled handlers
	// before srv.Close waits for them.
	t.Cleanup(func() { close(i.closed) })
	return i
}

// URL is the issuer: https://127.0.0.1:<port>, with no trailing slash.
func (i *Issuer) URL() string { return i.srv.URL }

// Transport is the transport of the test server's client. It trusts the
// certificate net/http/httptest gives its TLS servers (the same for all of
// them) and no system root, so only code given this transport can reach the
// issuer.
func (i *Issuer) Transport() http.RoundTripper { return i.srv.Client().Transport }

// DiscoveryHits is the number of requests the discovery path has received,
// whatever their method and whether or not a handler was overridden.
func (i *Issuer) DiscoveryHits() int { return int(i.hits[DiscoveryPath].Load()) }

// JWKSHits is the number of requests the JWKS path has received, counted
// like DiscoveryHits.
func (i *Issuer) JWKSHits() int { return int(i.hits[JWKSPath].Load()) }

// AuthorizeHits is the number of requests the authorization endpoint has
// received, counted like DiscoveryHits.
func (i *Issuer) AuthorizeHits() int { return int(i.hits[AuthorizePath].Load()) }

// TokenHits is the number of requests the token endpoint has received,
// counted like DiscoveryHits: a code exchange and a refresh both count, and
// so does a request an override answered.
func (i *Issuer) TokenHits() int { return int(i.hits[TokenPath].Load()) }

// RevokeHits is the number of requests the revocation endpoint has
// received, counted like DiscoveryHits.
func (i *Issuer) RevokeHits() int { return int(i.hits[RevokePath].Load()) }

// KeyID is the current key ID of alg (RS256, PS256 or ES256), or "" for any
// other value. Rotate changes it.
func (i *Issuer) KeyID(alg string) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.keys.kids[alg]
}

// SetDiscovery makes the issuer pass its discovery document to f before
// serving it, so a test can change a field, add one or delete one. The
// document starts as {issuer: URL, jwks_uri: URL + JWKSPath,
// id_token_signing_alg_values_supported: [RS256, PS256, ES256],
// authorization_endpoint, token_endpoint and revocation_endpoint: URL + the
// path, code_challenge_methods_supported: [S256]} and a few members a client
// ignores (response_types_supported, grant_types_supported,
// token_endpoint_auth_methods_supported, scopes_supported,
// subject_types_supported); authorization_response_iss_parameter_supported:
// true joins it while Behavior.IssParameter or IssValue is set. f runs on the
// server's goroutine for each request and must not call the Issuer.
// SetDiscovery(nil) restores the plain document. HTTPEndpoint,
// PlainChallengeOnly and NoChallengeMethods are ready-made edits.
func (i *Issuer) SetDiscovery(f func(doc map[string]any)) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.discovery = f
}

// Override replaces the handler of one of the issuer's paths (DiscoveryPath,
// JWKSPath, AuthorizePath, TokenPath or RevokePath) so a test can make it
// fail, redirect, stall or answer with something large: OAuthError,
// OversizeBody, Issuer.Stall and http.RedirectHandler are ready-made
// handlers. The hit counters still count the request, and so does an
// override that answers it. A nil handler restores the default.
func (i *Issuer) Override(path string, h http.Handler) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if h == nil {
		delete(i.overrides, path)
		return
	}
	i.overrides[path] = h
}

// Rotate replaces all keys with new ones that have new key IDs: tokens
// minted before fail, and tokens minted after verify once the JWKS has been
// fetched again.
func (i *Issuer) Rotate() {
	i.t.Helper()
	keys, err := newKeySet(i.generation.Add(1))
	if err != nil {
		i.t.Fatalf("httpapitest: rotate keys: %v", err)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.keys = keys
}

// Claims returns the claims of a valid ID token issued at now: iss is the
// issuer, aud the ClientID, sub "test-subject", iat and auth_time now, exp one
// hour later. A key in overrides replaces the default, and a nil value
// removes the claim. Times are NumericDate values (whole seconds), as RFC
// 7519 writes them. The helper never reads the clock: the caller passes now.
func (i *Issuer) Claims(now time.Time, overrides map[string]any) map[string]any {
	claims := map[string]any{
		"iss":       i.URL(),
		"aud":       i.ClientID,
		"sub":       defaultSubject,
		"iat":       now.Unix(),
		"exp":       now.Add(tokenLifetime).Unix(),
		"auth_time": now.Unix(),
	}
	for k, v := range overrides {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	return claims
}

// MintOption changes how Mint builds a token.
type MintOption func(*mintConfig)

type mintConfig struct {
	alg       string
	header    []headerField
	stray     bool
	rawSig    bool
	signature []byte
}

type headerField struct {
	name  string
	value any
}

// WithAlg chooses the algorithm that signs the token: RS256 (the default),
// PS256 or ES256. It also sets the header's alg and the default kid; use
// WithHeader to put something else in the header.
func WithAlg(alg string) MintOption {
	return func(c *mintConfig) { c.alg = alg }
}

// WithKID sets the header's kid to kid, which may be one the JWKS does not
// list.
func WithKID(kid string) MintOption { return WithHeader("kid", kid) }

// WithHeader sets a header field after the defaults and the earlier options,
// so it may replace alg, kid or typ. A nil value removes the field.
func WithHeader(name string, value any) MintOption {
	return func(c *mintConfig) { c.header = append(c.header, headerField{name, value}) }
}

// WithUnlistedKey signs with a fresh key of the algorithm's type whose public
// half is in no JWKS. The kid stays the listed key's, so a verifier finds a
// key and the signature fails.
func WithUnlistedKey() MintOption {
	return func(c *mintConfig) { c.stray = true }
}

// WithSignature replaces the signature with sig, which may be empty or
// garbage; nothing is signed. The header's alg is the one WithAlg and
// WithHeader chose, so an alg "none" token has no signature.
func WithSignature(sig []byte) MintOption {
	return func(c *mintConfig) { c.rawSig, c.signature = true, sig }
}

// Mint returns a compact JWS of claims (nil means no claims) signed as the
// options say: RS256 with the first key by default. The header is
// {alg, typ: "JWT", kid} and every segment is base64url without padding.
func (i *Issuer) Mint(claims map[string]any, opts ...MintOption) string {
	i.t.Helper()
	token, err := i.mint(claims, opts...)
	if err != nil {
		i.t.Fatalf("httpapitest: %v", err)
	}
	return token
}

// mint is Mint for a goroutine that must not call t.Fatalf: the token
// endpoint's handlers.
func (i *Issuer) mint(claims map[string]any, opts ...MintOption) (string, error) {
	cfg := mintConfig{alg: RS256}
	for _, opt := range opts {
		opt(&cfg)
	}
	if claims == nil {
		claims = map[string]any{}
	}
	i.mu.Lock()
	keys := i.keys
	i.mu.Unlock()

	header := map[string]any{"alg": cfg.alg, "typ": "JWT"}
	if kid, ok := keys.kids[cfg.alg]; ok {
		header["kid"] = kid
	}
	for _, f := range cfg.header {
		if f.value == nil {
			delete(header, f.name)
			continue
		}
		header[f.name] = f.value
	}
	head, err := segment(header)
	if err != nil {
		return "", err
	}
	body, err := segment(claims)
	if err != nil {
		return "", err
	}
	input := head + "." + body
	sig := cfg.signature
	if !cfg.rawSig {
		if sig, err = keys.sign(cfg.alg, input, cfg.stray); err != nil {
			return "", fmt.Errorf("sign: %w (to put another alg in the header use WithHeader)", err)
		}
	}
	return input + "." + b64(sig), nil
}

func segment(v map[string]any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("encode JWT segment: %w", err)
	}
	return b64(raw), nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// serve answers the issuer's paths. A hit is counted before any override or
// method check, so a test can prove that a request never arrived.
func (i *Issuer) serve(w http.ResponseWriter, r *http.Request) {
	hits, ok := i.hits[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	hits.Add(1)
	i.mu.Lock()
	override := i.overrides[r.URL.Path]
	i.mu.Unlock()
	if override != nil {
		override.ServeHTTP(w, r)
		return
	}
	switch r.URL.Path {
	case AuthorizePath:
		i.authorize(w, r)
		return
	case TokenPath:
		i.token(w, r)
		return
	case RevokePath:
		i.revoke(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var (
		body []byte
		err  error
	)
	if r.URL.Path == DiscoveryPath {
		body, err = i.discoveryDocument()
	} else {
		body, err = i.jwks()
	}
	if err != nil {
		http.Error(w, "fake issuer: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (i *Issuer) discoveryDocument() ([]byte, error) {
	doc := map[string]any{
		"issuer":                                i.URL(),
		"jwks_uri":                              i.URL() + JWKSPath,
		"id_token_signing_alg_values_supported": []string{RS256, PS256, ES256},
		"authorization_endpoint":                i.URL() + AuthorizePath,
		"token_endpoint":                        i.URL() + TokenPath,
		"revocation_endpoint":                   i.URL() + RevokePath,
		"code_challenge_methods_supported":      []string{challengeMethod},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{string(GrantCode), string(GrantRefresh)},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"openid"},
		"subject_types_supported":               []string{"public"},
	}
	i.mu.Lock()
	mutate, behavior := i.discovery, i.behavior
	i.mu.Unlock()
	if behavior.IssParameter || behavior.IssValue != "" {
		doc["authorization_response_iss_parameter_supported"] = true
	}
	if mutate != nil {
		mutate(doc)
	}
	return json.Marshal(doc)
}

func (i *Issuer) jwks() ([]byte, error) {
	i.mu.Lock()
	keys := i.keys
	i.mu.Unlock()
	return keys.jwks()
}

// keySet is one generation of keys. It never changes after it is built.
type keySet struct {
	rsa  *rsa.PrivateKey
	ec   *ecdsa.PrivateKey
	kids map[string]string // algorithm -> key ID
}

func newKeySet(generation int64) (*keySet, error) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		return nil, err
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kids := make(map[string]string)
	for _, alg := range []string{RS256, PS256, ES256} {
		kids[alg] = fmt.Sprintf("%s-g%d", strings.ToLower(alg), generation)
	}
	return &keySet{rsa: rsaKey, ec: ecKey, kids: kids}, nil
}

// jwk is a public key as RFC 7517 and RFC 7518 §6 write it.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

func (k *keySet) jwks() ([]byte, error) {
	pub := &k.rsa.PublicKey
	n, e := b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
	// The public half only: ecdsa.PrivateKey.Bytes would be the private scalar.
	point, err := k.ec.PublicKey.Bytes() // 0x04 || X || Y
	if err != nil {
		return nil, err
	}
	x, y := point[1:1+ecCoordinate], point[1+ecCoordinate:]
	return json.Marshal(map[string][]jwk{"keys": {
		{Kty: "RSA", Kid: k.kids[RS256], Use: "sig", Alg: RS256, N: n, E: e},
		{Kty: "RSA", Kid: k.kids[PS256], Use: "sig", Alg: PS256, N: n, E: e},
		{Kty: "EC", Kid: k.kids[ES256], Use: "sig", Alg: ES256, Crv: "P-256", X: b64(x), Y: b64(y)},
	}})
}

// sign signs input with alg. With stray it uses a fresh key that is in no JWKS.
func (k *keySet) sign(alg, input string, stray bool) ([]byte, error) {
	digest := sha256.Sum256([]byte(input))
	switch alg {
	case RS256, PS256:
		key := k.rsa
		if stray {
			var err error
			if key, err = rsa.GenerateKey(rand.Reader, rsaBits); err != nil {
				return nil, err
			}
		}
		if alg == RS256 {
			return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		}
		return rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	case ES256:
		key := k.ec
		if stray {
			var err error
			if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
				return nil, err
			}
		}
		r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
		if err != nil {
			return nil, err
		}
		sig := make([]byte, 2*ecCoordinate)
		r.FillBytes(sig[:ecCoordinate])
		s.FillBytes(sig[ecCoordinate:])
		return sig, nil
	}
	return nil, fmt.Errorf("cannot sign with algorithm %q", alg)
}
