package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

const (
	// oidcTestBound limits every call a test makes to the fake issuer (TEST-GEN-09).
	oidcTestBound = 5 * time.Second
	// oidcCanary is put in claim values, headers and URLs to prove that an error
	// never repeats them (TEST-NEG-07).
	oidcCanary = "canary-5d2e9b"
)

// oidcReasons is every reason word Verify may give (§9.7).
func oidcReasons() []string {
	return []string{
		reasonMalformedIDToken, reasonAlgNotAllowed, reasonExpired, reasonIDTokenRejected, reasonAZPMismatch,
		reasonIATInvalid, reasonLifetimeTooLong, reasonSubjectInvalid, reasonIssuerUnavailable,
	}
}

// oidcEpoch is the instant every verifierFixture's clock starts at.
func oidcEpoch() time.Time { return newManualClock().Now() }

// oidcCtx is a context that ends after oidcTestBound (TEST-GEN-09).
func oidcCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), oidcTestBound)
	t.Cleanup(cancel)
	return ctx
}

// verifierFixture is a verifier of a fake issuer, on a clock the test moves.
type verifierFixture struct {
	t   testing.TB
	iss *httpapitest.Issuer
	clk *manualClock
	v   *oidcVerifier
}

func newVerifierFixture(t testing.TB) *verifierFixture {
	t.Helper()
	iss := httpapitest.NewIssuer(t)
	clk := newManualClock()
	return &verifierFixture{t: t, iss: iss, clk: clk, v: newOIDCVerifier(t.Context(), iss.URL(), iss.ClientID, clk, iss.Transport(), nil)}
}

// token mints a token of the fake issuer at the fixture's time, with the
// default claims changed by overrides.
func (f *verifierFixture) token(overrides map[string]any, opts ...httpapitest.MintOption) string {
	f.t.Helper()
	return f.iss.Mint(f.iss.Claims(f.clk.Now(), overrides), opts...)
}

func (f *verifierFixture) verify(raw string) (VerifiedIDToken, error) {
	ctx, cancel := context.WithTimeout(f.t.Context(), oidcTestBound)
	defer cancel()
	return f.v.Verify(ctx, raw)
}

func (f *verifierFixture) discover() error {
	ctx, cancel := context.WithTimeout(f.t.Context(), oidcTestBound)
	defer cancel()
	return f.v.Discover(ctx)
}

// ready runs discovery and fails the test if it does not succeed.
func (f *verifierFixture) ready() {
	f.t.Helper()
	if err := f.discover(); err != nil {
		f.t.Fatalf("Discover = %v, want nil", err)
	}
}

// mustVerify verifies a token the test expects to be accepted.
func (f *verifierFixture) mustVerify(raw string) VerifiedIDToken {
	f.t.Helper()
	got, err := f.verify(raw)
	if err != nil {
		f.t.Fatalf("Verify = %v, want the token accepted", err)
	}
	return got
}

// wantReason checks that err is a refusal with the reason want and that its
// text repeats none of the secrets.
func wantReason(t testing.TB, err error, want string, secrets ...string) {
	t.Helper()
	if got := idTokenFailureReason(err); got != want {
		t.Errorf("reason = %q (error %v), want %q", got, err, want)
	}
	if err != nil {
		assertNoLeak(t, err, secrets...)
	}
}

// assertNoLeak checks that no way of printing err contains a secret.
func assertNoLeak(t testing.TB, err error, secrets ...string) {
	t.Helper()
	texts := []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err), fmt.Sprintf("%s", err)}
	for _, secret := range secrets {
		for _, text := range texts {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("error text %q repeats %q", text, secret)
			}
		}
	}
}

// verifyAll verifies the tokens at once and returns the error of each.
func (f *verifierFixture) verifyAll(tokens []string) []error {
	results := make([]error, len(tokens))
	var wg sync.WaitGroup
	for i, raw := range tokens {
		wg.Go(func() { _, results[i] = f.verify(raw) })
	}
	wg.Wait()
	return results
}

// hs256Token signs the claims of a token with HMAC-SHA256 under secret: the
// algorithm-confusion attack when the secret is the issuer's public key.
func hs256Token(t testing.TB, iss *httpapitest.Issuer, claims map[string]any, secret []byte) string {
	t.Helper()
	unsigned := iss.Mint(claims, httpapitest.WithHeader("alg", "HS256"), httpapitest.WithSignature(nil))
	input := strings.TrimSuffix(unsigned, ".") // header.payload
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// rsaPublicKey reads the issuer's RSA key from its JWKS: its PKIX DER encoding
// and its modulus bytes, the two things an attacker would try as an HMAC secret.
func rsaPublicKey(t testing.TB, iss *httpapitest.Issuer) (der, modulus []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), oidcTestBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, iss.URL()+httpapitest.JWKSPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: iss.Transport()}).Do(req)
	if err != nil {
		t.Fatalf("fetch the JWKS: %v", err)
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		t.Fatalf("decode the JWKS: %v", err)
	}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			t.Fatal(err)
		}
		e, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())})
		if err != nil {
			t.Fatal(err)
		}
		return der, n
	}
	t.Fatal("the JWKS has no RSA key")
	return nil, nil
}

func TestVerifyAcceptsEachAllowedAlgorithm(t *testing.T) {
	t.Parallel()
	for _, alg := range []string{httpapitest.RS256, httpapitest.PS256, httpapitest.ES256} {
		t.Run(alg+" token returns issuer, subject and auth_time", func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			got := f.mustVerify(f.token(map[string]any{"sub": "subject-of-" + alg}, httpapitest.WithAlg(alg)))
			if got.Issuer != f.iss.URL() || got.Subject != "subject-of-"+alg {
				t.Errorf("issuer and subject = %q, %q, want %q, %q", got.Issuer, got.Subject, f.iss.URL(), "subject-of-"+alg)
			}
			if !got.AuthTime.Equal(f.clk.Now()) || got.AuthTime.Location() != time.UTC {
				t.Errorf("auth_time = %v, want %v in UTC", got.AuthTime, f.clk.Now())
			}
		})
	}
}

func TestVerifyReadsAuthTime(t *testing.T) {
	t.Parallel()
	epoch := oidcEpoch()
	tests := []struct {
		name      string
		authTime  any // the auth_time claim; nil removes it
		want      time.Time
		wantRefus string // the reason when the token is refused
	}{
		{"a token without auth_time has the zero time", nil, time.Time{}, ""},
		{"auth_time is returned as sent", epoch.Add(-3 * time.Minute).Unix(), epoch.Add(-3 * time.Minute), ""},
		{"an old auth_time is returned for the step-up check to judge", epoch.Add(-48 * time.Hour).Unix(), epoch.Add(-48 * time.Hour), ""},
		{"a future auth_time is returned for the step-up check to judge", epoch.Add(time.Hour).Unix(), epoch.Add(time.Hour), ""},
		{"a fraction of a second is dropped", float64(epoch.Unix()) + 0.9, epoch, ""},
		{"the epoch is a date", 0, time.Unix(0, 0), ""},
		{"a string is refused, even a numeric one", fmt.Sprint(epoch.Unix()), time.Time{}, reasonIDTokenRejected},
		{"null is refused, not read as absent", json.RawMessage("null"), time.Time{}, reasonIDTokenRejected},
		{"a boolean is refused", true, time.Time{}, reasonIDTokenRejected},
		{"an object is refused", map[string]any{"t": 1}, time.Time{}, reasonIDTokenRejected},
		{"a negative date is refused", -1, time.Time{}, reasonIDTokenRejected},
		{"the last second of year 9999 is a date", int64(253402300799), time.Unix(253402300799, 0), ""},
		{"a date after year 9999 is refused", int64(253402300800), time.Time{}, reasonIDTokenRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			got, err := f.verify(f.token(map[string]any{"auth_time": tt.authTime}))
			if tt.wantRefus != "" {
				wantReason(t, err, tt.wantRefus)
				return
			}
			if err != nil {
				t.Fatalf("Verify = %v, want the token accepted", err)
			}
			if !got.AuthTime.Equal(tt.want) || got.AuthTime.IsZero() != tt.want.IsZero() {
				t.Errorf("auth_time = %v, want %v", got.AuthTime, tt.want)
			}
		})
	}
}

func TestVerifyFetchesTheJWKSOnceAndKeepsIt(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	for _, alg := range []string{httpapitest.RS256, httpapitest.PS256, httpapitest.ES256, httpapitest.RS256} {
		f.mustVerify(f.token(nil, httpapitest.WithAlg(alg)))
	}
	if f.iss.DiscoveryHits() != 1 || f.iss.JWKSHits() != 1 {
		t.Errorf("hits = discovery %d, jwks %d, want 1 and 1: the document is read once and the keys are cached", f.iss.DiscoveryHits(), f.iss.JWKSHits())
	}
}

func TestVerifyRefusesWithAFixedReason(t *testing.T) {
	t.Parallel()
	epoch := oidcEpoch()
	at := func(d time.Duration) int64 { return epoch.Add(d).Unix() }
	rsaDER := func(t testing.TB, f *verifierFixture) []byte { der, _ := rsaPublicKey(t, f.iss); return der }
	rsaN := func(t testing.TB, f *verifierFixture) []byte { _, n := rsaPublicKey(t, f.iss); return n }
	longSubject := func(n int, r string) string { return strings.Repeat(r, n) }

	tests := []struct {
		name   string
		claims map[string]any
		opts   []httpapitest.MintOption
		build  func(t testing.TB, f *verifierFixture) string // replaces the minted token
		want   string                                        // "": the token is accepted
	}{
		// The algorithm.
		{name: "alg none is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature(nil)}, want: reasonAlgNotAllowed},
		{name: "alg none with a signature is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature([]byte("sig"))}, want: reasonAlgNotAllowed},
		{name: "HS256 signed with the RSA public key as secret is refused", want: reasonAlgNotAllowed,
			build: func(t testing.TB, f *verifierFixture) string {
				return hs256Token(t, f.iss, f.iss.Claims(f.clk.Now(), nil), rsaDER(t, f))
			}},
		{name: "HS256 signed with the RSA modulus as secret is refused", want: reasonAlgNotAllowed,
			build: func(t testing.TB, f *verifierFixture) string {
				return hs256Token(t, f.iss, f.iss.Claims(f.clk.Now(), nil), rsaN(t, f))
			}},
		{name: "RS384 is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "RS384")}, want: reasonAlgNotAllowed},
		{name: "ES384 is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "ES384")}, want: reasonAlgNotAllowed},
		{name: "EdDSA is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "EdDSA")}, want: reasonAlgNotAllowed},
		{name: "a lower-case alg is refused", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", "rs256")}, want: reasonAlgNotAllowed},
		{name: "an alg that is not a string is malformed", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", 256)}, want: reasonMalformedIDToken},
		{name: "a header without alg is malformed", opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", nil)}, want: reasonMalformedIDToken},

		// The signature.
		{name: "an unknown key ID is rejected", opts: []httpapitest.MintOption{httpapitest.WithKID("no-such-key")}, want: reasonIDTokenRejected},
		{name: "a listed key ID signed by an unlisted RSA key is rejected", opts: []httpapitest.MintOption{httpapitest.WithUnlistedKey()}, want: reasonIDTokenRejected},
		{name: "a listed key ID signed by an unlisted ES256 key is rejected", opts: []httpapitest.MintOption{httpapitest.WithAlg(httpapitest.ES256), httpapitest.WithUnlistedKey()}, want: reasonIDTokenRejected},
		{name: "a garbage signature is rejected", opts: []httpapitest.MintOption{httpapitest.WithSignature([]byte("not a signature"))}, want: reasonIDTokenRejected},
		{name: "an empty signature is rejected", opts: []httpapitest.MintOption{httpapitest.WithSignature(nil)}, want: reasonIDTokenRejected},
		{name: "an ES256 header on an RSA key ID is rejected", want: reasonIDTokenRejected,
			build: func(_ testing.TB, f *verifierFixture) string {
				return f.token(nil, httpapitest.WithAlg(httpapitest.ES256), httpapitest.WithKID(f.iss.KeyID(httpapitest.RS256)))
			}},

		// The shape.
		{name: "a token of two segments is malformed", build: func(testing.TB, *verifierFixture) string { return "e30.e30" }, want: reasonMalformedIDToken},
		{name: "a token of four segments is malformed", build: func(testing.TB, *verifierFixture) string { return "e30.e30.e30.e30" }, want: reasonMalformedIDToken},
		{name: "an empty token is malformed", build: func(testing.TB, *verifierFixture) string { return "" }, want: reasonMalformedIDToken},
		{name: "a header that is not base64url is malformed", build: func(testing.TB, *verifierFixture) string { return "!!!.e30.e30" }, want: reasonMalformedIDToken},
		{name: "a header with base64 padding is malformed", build: func(testing.TB, *verifierFixture) string { return "e30=.e30.e30" }, want: reasonMalformedIDToken},
		{name: "a header that is not JSON is malformed", build: func(testing.TB, *verifierFixture) string {
			return base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".e30.e30"
		}, want: reasonMalformedIDToken},
		{name: "a header that is a JSON array is malformed", build: func(testing.TB, *verifierFixture) string { return "W10.e30.e30" }, want: reasonMalformedIDToken},
		{name: "a header that is JSON null is malformed", build: func(testing.TB, *verifierFixture) string { return "bnVsbA.e30.e30" }, want: reasonMalformedIDToken},
		{name: "a token with a space is malformed", build: func(_ testing.TB, f *verifierFixture) string { return f.token(nil) + " " }, want: reasonMalformedIDToken},
		{name: "a token with a line break is malformed", build: func(_ testing.TB, f *verifierFixture) string { return "\n" + f.token(nil) }, want: reasonMalformedIDToken},
		{name: "a JSON serialization with two dots is malformed", build: func(testing.TB, *verifierFixture) string {
			return `{"payload":"e30","protected":"e30","signature":"x.y.z"}`
		}, want: reasonMalformedIDToken},
		// Well-shaped, with a payload go-oidc cannot parse: refused by the library.
		{name: "a payload that is not valid base64url is rejected", want: reasonIDTokenRejected,
			build: func(_ testing.TB, f *verifierFixture) string {
				parts := strings.Split(f.token(nil), ".")
				return parts[0] + ".A." + parts[2]
			}},
		{name: "a payload that is not JSON is rejected", want: reasonIDTokenRejected,
			build: func(_ testing.TB, f *verifierFixture) string {
				parts := strings.Split(f.token(nil), ".")
				return parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + "." + parts[2]
			}},
		{name: "a payload that is a JSON array is rejected", want: reasonIDTokenRejected,
			build: func(_ testing.TB, f *verifierFixture) string {
				parts := strings.Split(f.token(nil), ".")
				return parts[0] + ".W10." + parts[2]
			}},
		{name: "a token of 17 KiB is malformed", claims: map[string]any{"pad": strings.Repeat("p", 13000)}, want: reasonMalformedIDToken},
		{name: "a 17 KiB segment of garbage is malformed", build: func(testing.TB, *verifierFixture) string { return strings.Repeat("a", 17*1024) + ".e30.e30" }, want: reasonMalformedIDToken},

		// The typ: an OAuth access token (RFC 9068 §4) is not an ID token.
		{name: "typ at+jwt is rejected", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "at+jwt")}, want: reasonIDTokenRejected},
		{name: "typ application/at+jwt is rejected", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "application/at+jwt")}, want: reasonIDTokenRejected},
		{name: "typ AT+JWT is rejected whatever the case", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "AT+JWT")}, want: reasonIDTokenRejected},
		{name: "typ Application/At+Jwt is rejected whatever the case", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "Application/At+Jwt")}, want: reasonIDTokenRejected},
		{name: "typ JWT is accepted", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "JWT")}},
		{name: "typ jwt in lower case is accepted", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "jwt")}},
		{name: "no typ is accepted", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", nil)}},
		{name: "a typ that merely contains at+jwt is accepted", opts: []httpapitest.MintOption{httpapitest.WithHeader("typ", "not-at+jwt")}},

		// iss, aud and azp.
		{name: "another issuer is rejected", claims: map[string]any{"iss": "https://other.example"}, want: reasonIDTokenRejected},
		{name: "the issuer with a trailing slash is rejected", want: reasonIDTokenRejected,
			build: func(_ testing.TB, f *verifierFixture) string {
				return f.token(map[string]any{"iss": f.iss.URL() + "/"})
			}},
		{name: "an audience without the client ID is rejected", claims: map[string]any{"aud": "another-client"}, want: reasonIDTokenRejected},
		{name: "an audience list without the client ID is rejected", claims: map[string]any{"aud": []string{"a", "b"}}, want: reasonIDTokenRejected},
		{name: "no audience is rejected", claims: map[string]any{"aud": nil}, want: reasonIDTokenRejected},
		{name: "several audiences without azp are refused", claims: map[string]any{"aud": []string{"cohivela-test", "other"}}, want: reasonAZPMismatch},
		{name: "several audiences with another azp are refused", claims: map[string]any{"aud": []string{"cohivela-test", "other"}, "azp": "other"}, want: reasonAZPMismatch},
		{name: "a wrong azp on a single audience is refused", claims: map[string]any{"azp": "other"}, want: reasonAZPMismatch},
		{name: "an empty azp is refused", claims: map[string]any{"azp": ""}, want: reasonAZPMismatch},
		{name: "a null azp is refused", claims: map[string]any{"azp": json.RawMessage("null")}, want: reasonAZPMismatch},
		{name: "an azp that is not a string is refused", claims: map[string]any{"azp": 7}, want: reasonAZPMismatch},
		{name: "several audiences with the client ID as azp are accepted", claims: map[string]any{"aud": []string{"other", "cohivela-test"}, "azp": "cohivela-test"}},
		{name: "a single audience in a list is accepted without azp", claims: map[string]any{"aud": []string{"cohivela-test"}}},
		{name: "azp equal to the client ID is accepted", claims: map[string]any{"azp": "cohivela-test"}},

		// exp, iat and the lifetime.
		{name: "an expired token is expired", claims: map[string]any{"iat": at(-2 * time.Hour), "exp": at(-time.Second)}, want: reasonExpired},
		{name: "a token that expires now is expired", claims: map[string]any{"exp": at(0)}, want: reasonExpired},
		{name: "a token without exp is expired", claims: map[string]any{"exp": nil}, want: reasonExpired},
		{name: "a token that expires in a second is accepted", claims: map[string]any{"exp": at(time.Second)}},
		{name: "nbf 5 minutes ahead is accepted", claims: map[string]any{"nbf": at(5 * time.Minute)}},
		{name: "nbf 5 minutes and a second ahead is rejected", claims: map[string]any{"nbf": at(5*time.Minute + time.Second)}, want: reasonIDTokenRejected},
		{name: "nbf in the past is accepted", claims: map[string]any{"nbf": at(-time.Hour)}},
		{name: "iat 61 seconds ahead is refused", claims: map[string]any{"iat": at(61 * time.Second)}, want: reasonIATInvalid},
		{name: "iat 60 seconds ahead is accepted", claims: map[string]any{"iat": at(60 * time.Second)}},
		{name: "iat a day ahead is refused", claims: map[string]any{"iat": at(24 * time.Hour), "exp": at(25 * time.Hour)}, want: reasonIATInvalid},
		{name: "a token without iat is refused", claims: map[string]any{"iat": nil}, want: reasonIATInvalid},
		{name: "an iat that is a string is refused", claims: map[string]any{"iat": fmt.Sprint(epoch.Unix())}, want: reasonIATInvalid},
		{name: "a null iat is rejected", claims: map[string]any{"iat": json.RawMessage("null")}, want: reasonIDTokenRejected},
		{name: "a lifetime of 24 hours and a second is refused", claims: map[string]any{"iat": at(0), "exp": at(24*time.Hour + time.Second)}, want: reasonLifetimeTooLong},
		{name: "a lifetime of exactly 24 hours is accepted", claims: map[string]any{"iat": at(0), "exp": at(24 * time.Hour)}},
		{name: "an old iat makes the lifetime too long", claims: map[string]any{"iat": at(-25 * time.Hour), "exp": at(time.Hour)}, want: reasonLifetimeTooLong},

		// sub.
		{name: "a missing sub is refused", claims: map[string]any{"sub": nil}, want: reasonSubjectInvalid},
		{name: "an empty sub is refused", claims: map[string]any{"sub": ""}, want: reasonSubjectInvalid},
		{name: "a sub of 256 characters is refused", claims: map[string]any{"sub": longSubject(256, "a")}, want: reasonSubjectInvalid},
		{name: "a sub of 256 multi-byte characters is refused", claims: map[string]any{"sub": longSubject(256, "é")}, want: reasonSubjectInvalid},
		{name: "a sub with a NUL is refused", claims: map[string]any{"sub": "a\x00b"}, want: reasonSubjectInvalid},
		{name: "a sub that is a number is rejected", claims: map[string]any{"sub": 5}, want: reasonIDTokenRejected},
		{name: "a sub of 255 characters is accepted", claims: map[string]any{"sub": longSubject(255, "a")}},
		{name: "a sub of 255 multi-byte characters is accepted", claims: map[string]any{"sub": longSubject(255, "é")}},
		{name: "a sub of one character is accepted", claims: map[string]any{"sub": "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			var raw string
			if tt.build != nil {
				raw = tt.build(t, f)
			} else {
				raw = f.token(tt.claims, tt.opts...)
			}
			got, err := f.verify(raw)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Verify = %v, want the token accepted", err)
				}
				if got.Issuer != f.iss.URL() || got.Subject == "" {
					t.Errorf("result = %+v, want the issuer and a subject", got)
				}
				return
			}
			if got.Issuer != "" || got.Subject != "" || !got.AuthTime.IsZero() {
				t.Errorf("a refused token returned %+v, want the zero value", got)
			}
			wantReason(t, err, tt.want, raw)
		})
	}
}

// tokenOfLength mints an ES256 token of exactly size bytes, by growing a padding
// claim. The base64 of the payload skips some lengths (one in four), so a header
// member of up to three bytes more moves the token to a length that is in reach.
func (f *verifierFixture) tokenOfLength(size int) string {
	f.t.Helper()
	for fill := range 4 {
		opts := []httpapitest.MintOption{httpapitest.WithAlg(httpapitest.ES256)}
		if fill > 0 {
			opts = append(opts, httpapitest.WithHeader("x", strings.Repeat("h", fill)))
		}
		for pad := size * 2 / 3; ; pad++ { // starts below the padding that fills the size: about 3/4 of it
			raw := f.token(map[string]any{"pad": strings.Repeat("p", pad)}, opts...)
			if len(raw) == size {
				return raw
			}
			if len(raw) > size {
				break
			}
		}
	}
	f.t.Fatalf("no token of exactly %d bytes found", size)
	return ""
}

func TestVerifyAcceptsATokenOfExactlySixteenKiBAndRefusesOneByteMore(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	exact := f.tokenOfLength(maxIDTokenBytes)
	if len(exact) != maxIDTokenBytes {
		t.Fatalf("the test token has %d bytes, want exactly %d", len(exact), maxIDTokenBytes)
	}
	f.mustVerify(exact)
	over := f.tokenOfLength(maxIDTokenBytes + 1)
	_, err := f.verify(over)
	wantReason(t, err, reasonMalformedIDToken, over)
}

func TestVerifyTokenSizeLimitIsSixteenKiB(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	// The padding claim grows the token by one or two bytes per byte of padding
	// (base64), so find the largest token within the limit and the first one over it.
	var within, over string
	for pad := 11000; ; pad++ {
		raw := f.token(map[string]any{"pad": strings.Repeat("p", pad)}, httpapitest.WithAlg(httpapitest.ES256))
		if len(raw) > maxIDTokenBytes {
			over = raw
			break
		}
		within = raw
	}
	if len(within) < maxIDTokenBytes-2 {
		t.Fatalf("the largest token within the limit has %d bytes, want within 2 of %d", len(within), maxIDTokenBytes)
	}
	f.mustVerify(within)
	_, err := f.verify(over)
	wantReason(t, err, reasonMalformedIDToken, over)
}

func TestVerifyRefusesAnAlgorithmTypOrShapeBeforeContactingTheIssuer(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	der, _ := rsaPublicKey(t, f.iss)
	steps := []struct {
		want     string
		raw      string
		wantHits int // discovery hits after the token
	}{
		{reasonAlgNotAllowed, hs256Token(t, f.iss, f.iss.Claims(f.clk.Now(), nil), der), 0},
		{reasonMalformedIDToken, "two.segments", 0},
		{reasonIDTokenRejected, f.token(nil, httpapitest.WithHeader("typ", "at+jwt")), 0},
		{reasonIssuerUnavailable, f.token(nil), 1}, // a well-formed token does go to the issuer
	}
	for _, s := range steps {
		_, err := f.verify(s.raw)
		wantReason(t, err, s.want, s.raw)
		if got := f.iss.DiscoveryHits(); got != s.wantHits {
			t.Errorf("after the %s token, discovery hits = %d, want %d", s.want, got, s.wantHits)
		}
	}
}

func TestVerifyWrongIssuerWithAKnownKeyMakesNoJWKSRequest(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.mustVerify(f.token(nil)) // the keys are now cached
	hits := f.iss.JWKSHits()
	_, err := f.verify(f.token(map[string]any{"iss": "https://other.example"}))
	wantReason(t, err, reasonIDTokenRejected)
	if got := f.iss.JWKSHits(); got != hits {
		t.Errorf("JWKS hits = %d, want %d: the key was cached", got, hits)
	}
}

func TestVerifyBoundsTheJWKSRequestsOfAnUnknownKeyFlood(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.ready()
	mint := func(round int) []string {
		tokens := make([]string, 100)
		for i := range tokens {
			// ES256 signs fast; the key ID is what the flood varies.
			tokens[i] = f.token(nil, httpapitest.WithAlg(httpapitest.ES256), httpapitest.WithKID(fmt.Sprintf("random-%d-%d", round, i)))
		}
		return tokens
	}
	flood := func(round int) {
		t.Helper()
		for i, err := range f.verifyAll(mint(round)) {
			if idTokenFailureReason(err) != reasonIDTokenRejected {
				t.Errorf("round %d, token %d: error %v, want reason %q", round, i, err, reasonIDTokenRejected)
			}
		}
	}

	flood(1)
	if got := f.iss.JWKSHits(); got != 1 {
		t.Fatalf("after 100 unknown-key tokens, JWKS hits = %d, want 1: only the first may fetch", got)
	}
	f.mustVerify(f.token(nil)) // the one fetch cached the real keys
	f.clk.advance(60*time.Second - time.Millisecond)
	flood(2)
	if got := f.iss.JWKSHits(); got != 1 {
		t.Errorf("just under a minute later, JWKS hits = %d, want 1", got)
	}
	f.clk.advance(time.Second + time.Millisecond) // 61 s after the first fetch
	flood(3)
	if got := f.iss.JWKSHits(); got != 2 {
		t.Errorf("a minute after the first fetch, JWKS hits = %d, want 2: one more", got)
	}
}

func TestVerifyAcceptsNewKeysOnceTheJWKSGateReopens(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	oldToken := f.token(nil)
	f.mustVerify(oldToken) // fetches the keys at t0
	f.iss.Rotate()
	newToken := f.token(nil)

	if _, err := f.verify(newToken); idTokenFailureReason(err) != reasonIDTokenRejected {
		t.Errorf("a token of the new key right after the rotation: error %v, want reason %q: the keys were fetched a moment ago", err, reasonIDTokenRejected)
	}
	f.mustVerify(oldToken) // still cached: the library keeps its keys until it has fetched again
	f.clk.advance(jwksMinInterval - time.Millisecond)
	if _, err := f.verify(newToken); idTokenFailureReason(err) != reasonIDTokenRejected {
		t.Errorf("a token of the new key just under a minute later: error %v, want reason %q", err, reasonIDTokenRejected)
	}
	f.clk.advance(time.Millisecond)
	newToken = f.token(nil) // the clock moved; mint again so that it is fresh
	f.mustVerify(newToken)
	if _, err := f.verify(oldToken); idTokenFailureReason(err) == "" {
		t.Error("a token of the old key was accepted after the keys were fetched again")
	}
	if got := f.iss.JWKSHits(); got != 2 {
		t.Errorf("JWKS hits = %d, want 2: the first fetch and the one after the gate reopened", got)
	}
}

func TestVerifyRefusesWhileTheJWKSIsDown(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.Override(httpapitest.JWKSPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down "+oidcCanary, http.StatusInternalServerError)
	}))
	raw := f.token(nil)
	_, err := f.verify(raw)
	wantReason(t, err, reasonIDTokenRejected, raw, oidcCanary, f.iss.URL())
	f.iss.Override(httpapitest.JWKSPath, nil)
	f.clk.advance(jwksMinInterval - time.Millisecond)
	if _, err := f.verify(raw); idTokenFailureReason(err) != reasonIDTokenRejected {
		t.Errorf("just under a minute after the failed fetch: error %v, want reason %q", err, reasonIDTokenRejected)
	}
	f.clk.advance(time.Millisecond)
	f.mustVerify(f.token(nil))
	if got := f.iss.JWKSHits(); got != 2 {
		t.Errorf("JWKS hits = %d, want 2: the failed attempt took the slot of its minute", got)
	}
}

func TestDiscoverRefusesAnUnusableDocument(t *testing.T) {
	t.Parallel()
	body := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(s)) })
	}
	tests := []struct {
		name     string
		document func(doc map[string]any) // changes the discovery document
		override http.Handler             // replaces the discovery handler
		want     string                   // the rule
	}{
		{name: "an issuer that differs", document: func(d map[string]any) { d["issuer"] = "https://other.example" }, want: "issuer_mismatch"},
		{name: "an issuer with a trailing slash the configuration lacks", document: func(d map[string]any) { d["issuer"] = fmt.Sprint(d["issuer"]) + "/" }, want: "issuer_mismatch"},
		{name: "no issuer", document: func(d map[string]any) { delete(d, "issuer") }, want: "issuer_mismatch"},
		{name: "an issuer member spelled Issuer is not the issuer", document: func(d map[string]any) { d["Issuer"] = d["issuer"]; delete(d, "issuer") }, want: "issuer_mismatch"},
		{name: "a jwks_uri member spelled JWKS_URI is not the jwks_uri", document: func(d map[string]any) { d["JWKS_URI"] = d["jwks_uri"]; delete(d, "jwks_uri") }, want: "jwks_uri_invalid"},
		{name: "an algorithm member spelled in capitals is not the list", document: func(d map[string]any) {
			d["ID_TOKEN_SIGNING_ALG_VALUES_SUPPORTED"] = d["id_token_signing_alg_values_supported"]
			delete(d, "id_token_signing_alg_values_supported")
		}, want: "no_allowed_algorithm"},
		{name: "no algorithm member", document: func(d map[string]any) { delete(d, "id_token_signing_alg_values_supported") }, want: "no_allowed_algorithm"},
		{name: "an empty algorithm list", document: func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []string{} }, want: "no_allowed_algorithm"},
		{name: "only algorithms Cohivela does not accept", document: func(d map[string]any) {
			d["id_token_signing_alg_values_supported"] = []string{"none", "HS256", "RS384", "RS512", "EdDSA", "ES512"}
		}, want: "no_allowed_algorithm"},
		{name: "a jwks_uri that is http", document: func(d map[string]any) { d["jwks_uri"] = "http://keys.example.net/jwks?token=" + oidcCanary }, want: "jwks_uri_invalid"},
		{name: "no jwks_uri", document: func(d map[string]any) { delete(d, "jwks_uri") }, want: "jwks_uri_invalid"},
		{name: "a jwks_uri with user information", document: func(d map[string]any) { d["jwks_uri"] = "https://user:" + oidcCanary + "@keys.example.net/jwks" }, want: "jwks_uri_invalid"},
		{name: "a jwks_uri that is not a URL", document: func(d map[string]any) { d["jwks_uri"] = "::" + oidcCanary }, want: "jwks_uri_invalid"},
		{name: "a jwks_uri with a scheme of its own", document: func(d map[string]any) { d["jwks_uri"] = "ftp://keys.example.net/jwks" }, want: "jwks_uri_invalid"},
		{name: "an answer that is not JSON", override: body("<html>" + oidcCanary + "</html>"), want: "malformed_document"},
		{name: "a document that is a JSON array", override: body("[]"), want: "malformed_document"},
		{name: "a document whose issuer is a number", override: body(`{"issuer": 5}`), want: "malformed_document"},
		{name: "a document of more than 1 MiB", override: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", egressMaxBody+1)))
		}), want: "body_too_large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			if tt.document != nil {
				f.iss.SetDiscovery(tt.document)
			}
			if tt.override != nil {
				f.iss.Override(httpapitest.DiscoveryPath, tt.override)
			}
			err := f.discover()
			if !errors.Is(err, errIssuerUnusable) || errors.Is(err, errIssuerUnreachable) {
				t.Fatalf("Discover = %v, want an unusable document and not an unreachable issuer", err)
			}
			if got := discoveryRule(err); got != tt.want {
				t.Errorf("rule = %q, want %q", got, tt.want)
			}
			assertNoLeak(t, err, oidcCanary, f.iss.URL(), "keys.example.net")
			if f.iss.JWKSHits() != 0 {
				t.Errorf("JWKS hits = %d, want 0: no key is fetched from an unusable document", f.iss.JWKSHits())
			}
			// Nothing was allowed or built: a lazy retry, once its ten seconds have
			// passed, finds the same document and refuses the token as unavailable.
			f.clk.advance(discoveryMinInterval)
			_, err = f.verify(f.token(nil))
			wantReason(t, err, reasonIssuerUnavailable, oidcCanary, f.iss.URL())
			if !errors.Is(err, errIssuerUnusable) {
				t.Errorf("Verify error %v does not keep the unusable cause", err)
			}
		})
	}
}

// roundTripFunc is an http.RoundTripper made of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDiscoverReportsAnUnreachableIssuer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		override http.HandlerFunc
		want     string
		cause    error // a cause errors.Is must find
	}{
		{name: "an error status", override: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusInternalServerError) }, want: "http_status"},
		{name: "a not found", override: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, want: "http_status"},
		{name: "a redirect", override: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpapitest.JWKSPath, http.StatusFound)
		}, want: "request_failed", cause: errEgressRedirect},
		{name: "a dropped connection", override: func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }, want: "request_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			f.iss.Override(httpapitest.DiscoveryPath, tt.override)
			err := f.discover()
			if !errors.Is(err, errIssuerUnreachable) || errors.Is(err, errIssuerUnusable) {
				t.Fatalf("Discover = %v, want an unreachable issuer and not an unusable document", err)
			}
			if got := discoveryRule(err); got != tt.want {
				t.Errorf("rule = %q, want %q", got, tt.want)
			}
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Errorf("Discover = %v, want it to keep the cause %v", err, tt.cause)
			}
			assertNoLeak(t, err, f.iss.URL(), "127.0.0.1")
		})
	}

	t.Run("a transport that cannot connect", func(t *testing.T) {
		t.Parallel()
		clk := newManualClock()
		down := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused " + oidcCanary)
		})
		v := newOIDCVerifier(t.Context(), "https://issuer.example.com", "cohivela-test", clk, down, nil)
		err := v.Discover(oidcCtx(t))
		if !errors.Is(err, errIssuerUnreachable) || discoveryRule(err) != "request_failed" {
			t.Fatalf("Discover = %v, want an unreachable issuer, rule request_failed", err)
		}
		assertNoLeak(t, err, oidcCanary, "issuer.example.com")
	})
}

func TestVerifyRetriesDiscoveryAtMostOnceEveryTenSeconds(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	steps := []struct {
		name     string
		advance  time.Duration
		heal     bool // the issuer works from this step on
		wantHits int
		wantOK   bool
	}{
		{"the first token tries discovery and the issuer is down", 0, false, 1, false},
		{"another token at once makes no request", 0, false, 1, false},
		{"nine seconds later still no request", 9 * time.Second, false, 1, false},
		{"just under ten seconds after the attempt: no request, though the issuer is back", 999 * time.Millisecond, true, 1, false},
		{"ten seconds after the attempt discovery runs and succeeds", time.Millisecond, false, 2, true},
		{"later tokens never fetch the document again", time.Hour, false, 2, true},
		{"nor a day later", 24 * time.Hour, false, 2, true},
	}
	for _, s := range steps {
		f.clk.advance(s.advance)
		if s.heal {
			f.iss.Override(httpapitest.DiscoveryPath, nil)
		}
		_, err := f.verify(f.token(nil))
		if s.wantOK {
			if err != nil {
				t.Fatalf("%s: Verify = %v, want the token accepted", s.name, err)
			}
		} else {
			if idTokenFailureReason(err) != reasonIssuerUnavailable || !errors.Is(err, errIssuerUnreachable) {
				t.Fatalf("%s: Verify = %v, want %q caused by an unreachable issuer", s.name, err, reasonIssuerUnavailable)
			}
			assertNoLeak(t, err, f.iss.URL())
		}
		if got := f.iss.DiscoveryHits(); got != s.wantHits {
			t.Fatalf("%s: discovery hits = %d, want %d", s.name, got, s.wantHits)
		}
	}
}

// The ten seconds between lazy attempts are counted from the end of the last one,
// not from its start: an attempt that takes five seconds leaves the retry at the
// fifteenth second.
func TestVerifyCountsTheRetryIntervalFromTheEndOfTheAttempt(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.clk.advance(5 * time.Second) // the attempt takes five seconds
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	wantUnavailable := func(step string) {
		t.Helper()
		if _, err := f.verify(f.token(nil)); idTokenFailureReason(err) != reasonIssuerUnavailable {
			t.Fatalf("%s: Verify = %v, want %q", step, err, reasonIssuerUnavailable)
		}
	}
	wantHits := func(step string, want int) {
		t.Helper()
		if got := f.iss.DiscoveryHits(); got != want {
			t.Fatalf("%s: discovery hits = %d, want %d", step, got, want)
		}
	}

	wantUnavailable("the first token, whose attempt takes five seconds")
	wantHits("after the first attempt", 1)
	f.clk.advance(9 * time.Second) // 14 s after the attempt started, 9 s after it ended
	wantUnavailable("a token 9 seconds after the attempt ended")
	wantHits("9 seconds after the attempt ended", 1)

	f.iss.Override(httpapitest.DiscoveryPath, nil) // the issuer is back
	f.clk.advance(time.Second)                     // 10 s after it ended
	f.mustVerify(f.token(nil))
	wantHits("10 seconds after the attempt ended", 2)
}

func TestVerifyTreatsAnUnusableDocumentAsUnavailableOnALazyRetry(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = "https://other.example" })
	_, err := f.verify(f.token(nil))
	wantReason(t, err, reasonIssuerUnavailable)
	if !errors.Is(err, errIssuerUnusable) {
		t.Errorf("Verify = %v, want the unusable document kept as the cause", err)
	}
	f.iss.SetDiscovery(nil) // the operator fixed the provider
	f.clk.advance(discoveryMinInterval)
	f.mustVerify(f.token(nil))
	if got := f.iss.DiscoveryHits(); got != 2 {
		t.Errorf("discovery hits = %d, want 2", got)
	}
}

func TestVerifyDoesNotQueueBehindADiscoveryInFlight(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	// Cleanups run last-in first-out, so this unblocks the handler before the
	// issuer's server waits for it to finish.
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	f.iss.SetDiscovery(func(map[string]any) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	first := f.token(nil)
	others := []string{f.token(nil, httpapitest.WithAlg(httpapitest.PS256)), f.token(nil, httpapitest.WithAlg(httpapitest.ES256))}

	done := make(chan error, 1)
	go func() { _, err := f.verify(first); done <- err }()
	select {
	case <-entered:
	case <-time.After(oidcTestBound):
		t.Fatal("the first token never reached the issuer")
	}
	for _, raw := range others {
		_, err := f.verify(raw) // returns at once: it must not wait for the attempt
		wantReason(t, err, reasonIssuerUnavailable, raw)
	}
	if got := f.iss.DiscoveryHits(); got != 1 {
		t.Errorf("discovery hits = %d while one attempt is in flight, want 1", got)
	}
	once.Do(func() { close(release) })
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the token that made the attempt: Verify = %v, want it accepted", err)
		}
	case <-time.After(oidcTestBound):
		t.Fatal("the first token never finished")
	}
}

func TestVerifyDiscoversOnceWhenManyTokensArriveAtOnce(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	tokens := make([]string, 24)
	for i := range tokens {
		tokens[i] = f.token(nil, httpapitest.WithAlg(httpapitest.ES256))
	}
	accepted := 0
	for i, err := range f.verifyAll(tokens) {
		switch reason := idTokenFailureReason(err); {
		case err == nil:
			accepted++
		// The others are told the issuer is unavailable while the attempt runs. A
		// token that arrives as the keys are first fetched can also lose the race
		// with that fetch, and the one JWKS request of its minute is spent.
		case reason == reasonIssuerUnavailable, reason == reasonIDTokenRejected:
		default:
			t.Errorf("token %d: error %v, want it accepted or refused as unavailable", i, err)
		}
	}
	if accepted == 0 {
		t.Error("no token was accepted, want at least the one that made the attempt")
	}
	if got := f.iss.DiscoveryHits(); got != 1 {
		t.Errorf("discovery hits = %d, want 1: one attempt at a time, and none after it succeeded", got)
	}
}

func TestVerifyIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.ready()
	f.mustVerify(f.token(nil)) // the keys are cached, so no request races with another
	var tokens []string
	for i := range 48 {
		alg := []string{httpapitest.RS256, httpapitest.PS256, httpapitest.ES256}[i%3]
		tokens = append(tokens, f.token(map[string]any{"sub": fmt.Sprint("user-", i)}, httpapitest.WithAlg(alg)))
	}
	for i, err := range f.verifyAll(tokens) {
		if err != nil {
			t.Errorf("token %d: Verify = %v, want it accepted", i, err)
		}
	}
	if f.iss.DiscoveryHits() != 1 || f.iss.JWKSHits() != 1 {
		t.Errorf("hits = discovery %d, jwks %d, want 1 and 1", f.iss.DiscoveryHits(), f.iss.JWKSHits())
	}
}

func TestDiscoverTriesAgainWheneverItIsCalledAndKeepsTheFirstSuccess(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	for range 2 { // no ten-second spacing: serve asks when it starts
		if err := f.discover(); !errors.Is(err, errIssuerUnreachable) {
			t.Fatalf("Discover = %v, want an unreachable issuer", err)
		}
	}
	if got := f.iss.DiscoveryHits(); got != 2 {
		t.Errorf("discovery hits = %d, want 2", got)
	}
	f.iss.Override(httpapitest.DiscoveryPath, nil)
	f.ready()

	// Read once per process: a later change of the document, or a dead
	// issuer, changes nothing.
	f.iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = "https://other.example" })
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	f.ready()
	f.mustVerify(f.token(nil))
	f.clk.advance(time.Hour)
	f.mustVerify(f.token(nil))
	if got := f.iss.DiscoveryHits(); got != 3 {
		t.Errorf("discovery hits = %d, want 3: two failures and one success, never refetched", got)
	}
}

// The members of a discovery document are found by their exact names: a second
// member that differs only in case never decides which issuer the document names,
// whatever its place in the text.
func TestDiscoverReadsTheMembersByTheirExactNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body func(issuer string) string
		want string // the rule, or "" when the document is usable
	}{
		{"the exact member comes first and names another issuer", func(iss string) string {
			return `{"issuer":"https://other.example","Issuer":"` + iss + `","jwks_uri":"` + iss + httpapitest.JWKSPath + `","id_token_signing_alg_values_supported":["RS256"]}`
		}, "issuer_mismatch"},
		{"the exact member comes last and names another issuer", func(iss string) string {
			return `{"ISSUER":"` + iss + `","issuer":"https://other.example","jwks_uri":"` + iss + httpapitest.JWKSPath + `","id_token_signing_alg_values_supported":["RS256"]}`
		}, "issuer_mismatch"},
		{"the exact member names the issuer and another spelling does not", func(iss string) string {
			return `{"Issuer":"https://other.example","issuer":"` + iss + `","jwks_uri":"` + iss + httpapitest.JWKSPath + `","id_token_signing_alg_values_supported":["RS256"]}`
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			body := tt.body(f.iss.URL())
			f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			err := f.discover()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Discover = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, errIssuerUnusable) || discoveryRule(err) != tt.want {
				t.Errorf("Discover = %v (rule %q), want an unusable document, rule %q", err, discoveryRule(err), tt.want)
			}
		})
	}
}

// silentDiscovery makes the issuer accept the request for the discovery document
// and never answer it. entered receives a value when a request has arrived.
func silentDiscovery(t testing.TB, f *verifierFixture) <-chan struct{} {
	t.Helper()
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	// Cleanups run last-in first-out: this frees the handler before the issuer's
	// server waits for it to finish.
	t.Cleanup(func() { close(release) })
	f.iss.Override(httpapitest.DiscoveryPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	return entered
}

// discoverWithinBound runs Discover and fails the test when it has not returned
// within oidcTestBound, whatever the context says.
func discoverWithinBound(t testing.TB, v *oidcVerifier, ctx context.Context) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- v.Discover(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(oidcTestBound):
		t.Fatal("Discover did not return after its context ended")
		return nil
	}
}

// deadlineContext is a context whose deadline passes when the test says so, after
// the fake issuer has received the request. It ends like one that
// context.WithTimeout ended: Done is closed and Err is context.DeadlineExceeded.
// A timer cannot do that without a race. The TLS handshake with the fake issuer
// can take longer than any deadline short enough to keep the test fast, and under
// load the request then never reaches the issuer. Deadline reports a date far
// ahead, so nothing derived from the context ends by itself before pass.
type deadlineContext struct {
	context.Context // Background: no values, and no cancellation of its own
	done            chan struct{}
	once            sync.Once
}

func newDeadlineContext() *deadlineContext {
	return &deadlineContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *deadlineContext) Deadline() (time.Time, bool) {
	return time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), true
}

func (c *deadlineContext) Done() <-chan struct{} { return c.done }

func (c *deadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// pass lets the deadline pass; calling it again does nothing.
func (c *deadlineContext) pass() { c.once.Do(func() { close(c.done) }) }

// The start-up read ends with the context serve gives it, so Ctrl-C or SIGTERM and
// the start timeout stop it: it does not run on a context cut off from them.
func TestDiscoverEndsWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		start    func(t *testing.T, entered <-chan struct{}) (context.Context, func()) // the context, and what ends it
		wantErr  error
		wantHits int
	}{
		{"cancelled while the issuer is silent", func(t *testing.T, entered <-chan struct{}) (context.Context, func()) {
			ctx, cancel := context.WithCancel(oidcCtx(t))
			return ctx, func() { <-entered; cancel() }
		}, context.Canceled, 1},
		{"a deadline passes while the issuer is silent", func(t *testing.T, entered <-chan struct{}) (context.Context, func()) {
			ctx := newDeadlineContext()
			return ctx, func() { <-entered; ctx.pass() }
		}, context.DeadlineExceeded, 1},
		{"already cancelled", func(t *testing.T, _ <-chan struct{}) (context.Context, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, func() {}
		}, context.Canceled, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newVerifierFixture(t)
			entered := silentDiscovery(t, f)
			ctx, end := tt.start(t, entered)
			go end()
			err := discoverWithinBound(t, f.v, ctx)
			if !errors.Is(err, errIssuerUnreachable) || !errors.Is(err, tt.wantErr) || discoveryRule(err) != "request_failed" {
				t.Fatalf("Discover = %v (rule %q), want an unreachable issuer, rule request_failed, caused by %v", err, discoveryRule(err), tt.wantErr)
			}
			assertNoLeak(t, err, f.iss.URL(), "127.0.0.1")
			if got := f.iss.DiscoveryHits(); got != tt.wantHits {
				t.Errorf("discovery hits = %d, want %d", got, tt.wantHits)
			}
			// The attempt that ended counts like any other and poisons nothing: once
			// the issuer answers, a lazy retry after its spacing succeeds.
			f.iss.Override(httpapitest.DiscoveryPath, nil)
			f.clk.advance(discoveryMinInterval)
			if err := f.v.Available(oidcCtx(t)); err != nil {
				t.Errorf("Available after the ended attempt = %v, want nil", err)
			}
		})
	}
}

// cancelOnDiscovery returns a transport that cancels cancel when the request
// for the discovery document is about to be sent, so the request that made the
// lazy attempt ends in the middle of it.
func cancelOnDiscovery(base http.RoundTripper, cancel context.CancelFunc) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == httpapitest.DiscoveryPath {
			cancel()
		}
		return base.RoundTrip(req)
	})
}

// A lazy attempt belongs to the process: the request that made it ending, right
// after it started, neither fails it nor leaves it undone.
func TestLazyDiscoveryIgnoresTheEndOfTheRequestThatMadeIt(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (v *oidcVerifier, iss *httpapitest.Issuer, clk *manualClock, requestCtx context.Context) {
		iss, clk = httpapitest.NewIssuer(t), newManualClock()
		requestCtx, cancel := context.WithCancel(oidcCtx(t))
		v = newOIDCVerifier(t.Context(), iss.URL(), iss.ClientID, clk, cancelOnDiscovery(iss.Transport(), cancel), nil)
		return v, iss, clk, requestCtx
	}

	t.Run("Available succeeds although its request context ended during the attempt", func(t *testing.T) {
		t.Parallel()
		v, iss, _, requestCtx := setup(t)
		if err := v.Available(requestCtx); err != nil {
			t.Fatalf("Available = %v, want nil: the attempt does not belong to the request", err)
		}
		if requestCtx.Err() == nil {
			t.Fatal("the request context did not end: the test proves nothing")
		}
		if err := v.Available(oidcCtx(t)); err != nil || iss.DiscoveryHits() != 1 {
			t.Errorf("Available afterwards = %v, discovery hits = %d, want nil and 1: no second attempt", err, iss.DiscoveryHits())
		}
	})

	t.Run("Verify reports the end of its request, not an unavailable issuer, and the next token is verified", func(t *testing.T) {
		t.Parallel()
		v, iss, clk, requestCtx := setup(t)
		raw := iss.Mint(iss.Claims(clk.Now(), nil))
		// Discovery succeeded, so the request's own end is what the caller sees: the
		// context's error, with no token reason (and not "issuer unavailable"). A key
		// set that answered before the request was looked at would accept the token.
		_, err := v.Verify(requestCtx, raw)
		if err != nil && (!errors.Is(err, context.Canceled) || idTokenFailureReason(err) != "") {
			t.Fatalf("Verify = %v (reason %q), want the context's error and no token reason: discovery itself succeeded", err, idTokenFailureReason(err))
		}
		if _, err := v.Verify(oidcCtx(t), raw); err != nil {
			t.Errorf("Verify of the next request = %v, want the token accepted", err)
		}
		if iss.DiscoveryHits() != 1 {
			t.Errorf("discovery hits = %d, want 1", iss.DiscoveryHits())
		}
	})
}

type (
	oidcProcessKey struct{} // a value of the context the verifier is built with
	oidcRequestKey struct{} // a value of a request's context
)

// spyTransport records what the context of each request it carries holds.
type spyTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	sent []sentRequest
}

type sentRequest struct {
	path    string
	process any // the oidcProcessKey value of the request's context
	request any // the oidcRequestKey value of the request's context
}

func (s *spyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.sent = append(s.sent, sentRequest{req.URL.Path, req.Context().Value(oidcProcessKey{}), req.Context().Value(oidcRequestKey{})})
	s.mu.Unlock()
	return s.base.RoundTrip(req)
}

func (s *spyTransport) requests() []sentRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

// The verifier keeps the context it was built with and nothing of a request's:
// the key set uses one context for every later fetch of the keys, so a request's
// values kept there would outlive the request.
func TestVerifierRetainsNoRequestContext(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// firstWithRequestCtx runs the first operation with a context that holds the
		// request's value; the second operation uses a plain one.
		first func(v *oidcVerifier, ctx context.Context, raw string) error
		// wantDocument is the request value the discovery request must carry.
		wantDocument any
	}{
		{"a lazy attempt made by Verify", func(v *oidcVerifier, ctx context.Context, raw string) error {
			_, err := v.Verify(ctx, raw)
			return err
		}, nil},
		{"a lazy attempt made by Available", func(v *oidcVerifier, ctx context.Context, _ string) error { return v.Available(ctx) }, nil},
		// The start-up read runs on the caller's own context, unchanged.
		{"the start-up read", func(v *oidcVerifier, ctx context.Context, _ string) error { return v.Discover(ctx) }, "request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss, clk := httpapitest.NewIssuer(t), newManualClock()
			spy := &spyTransport{base: iss.Transport()}
			processCtx := context.WithValue(t.Context(), oidcProcessKey{}, "process")
			v := newOIDCVerifier(processCtx, iss.URL(), iss.ClientID, clk, spy, nil)
			requestCtx := context.WithValue(oidcCtx(t), oidcRequestKey{}, "request")

			if err := tt.first(v, requestCtx, iss.Mint(iss.Claims(clk.Now(), nil))); err != nil {
				t.Fatalf("first operation = %v, want nil", err)
			}
			// Fetch the keys, then again after the gate reopens for a key it lacks:
			// each fetch is a request of the key set's own context.
			if _, err := v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), nil))); err != nil {
				t.Fatalf("Verify = %v, want the token accepted", err)
			}
			clk.advance(jwksMinInterval)
			_, err := v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), nil), httpapitest.WithKID("no-such-key")))
			wantReason(t, err, reasonIDTokenRejected)

			documents, keyFetches := 0, 0
			for _, r := range spy.requests() {
				switch r.path {
				case httpapitest.DiscoveryPath:
					documents++
					if r.request != tt.wantDocument {
						t.Errorf("the discovery request carried request value %v, want %v", r.request, tt.wantDocument)
					}
					if tt.wantDocument == nil && r.process != "process" {
						t.Errorf("the lazy discovery request carried process value %v, want the verifier's own context", r.process)
					}
				case httpapitest.JWKSPath:
					keyFetches++
					if r.request != nil || r.process != "process" {
						t.Errorf("a key set request carried request value %v and process value %v, want none and the process's", r.request, r.process)
					}
				}
			}
			if documents != 1 || keyFetches != 2 {
				t.Errorf("requests = %d discovery, %d key set, want 1 and 2", documents, keyFetches)
			}
		})
	}
}

// The signal that ends the process lets in-flight requests finish (§9.7), and one
// of them may need the issuer: the verifier does not end with the context it was
// built with.
func TestVerifierOutlivesTheCancellationOfTheContextItWasBuiltWith(t *testing.T) {
	t.Parallel()
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	processCtx, stop := context.WithCancel(t.Context())
	v := newOIDCVerifier(processCtx, iss.URL(), iss.ClientID, clk, iss.Transport(), nil)
	stop()
	if _, err := v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), nil))); err != nil {
		t.Fatalf("Verify after the process context ended = %v, want the token accepted", err)
	}
}

func TestVerifyReturnsTheContextErrorWhenTheRequestEnds(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.ready()
	raw := f.token(nil, httpapitest.WithKID("no-such-key")) // needs a JWKS fetch to be judged
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.v.Verify(ctx, raw)
	if !errors.Is(err, context.Canceled) || idTokenFailureReason(err) != "" {
		t.Errorf("Verify = %v (reason %q), want the context's error and no token reason", err, idTokenFailureReason(err))
	}
}

func TestDiscoverUsesOnlyTheAlgorithmsTheDocumentListsAndWeAccept(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.iss.SetDiscovery(func(doc map[string]any) {
		doc["id_token_signing_alg_values_supported"] = []string{"none", "HS256", "RS256", "RS384", "RS256"}
	})
	f.ready()
	f.mustVerify(f.token(nil, httpapitest.WithAlg(httpapitest.RS256)))
	for _, alg := range []string{httpapitest.PS256, httpapitest.ES256} {
		_, err := f.verify(f.token(nil, httpapitest.WithAlg(alg)))
		wantReason(t, err, reasonAlgNotAllowed)
	}
}

func TestDiscoverBuildsTheURLFromAnIssuerWithATrailingSlash(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	clk := newManualClock()
	slashed := iss.URL() + "/"
	iss.SetDiscovery(func(doc map[string]any) { doc["issuer"] = slashed })
	v := newOIDCVerifier(t.Context(), slashed, iss.ClientID, clk, iss.Transport(), nil)
	raw := iss.Mint(iss.Claims(clk.Now(), map[string]any{"iss": slashed}))
	got, err := v.Verify(oidcCtx(t), raw)
	if err != nil || got.Issuer != slashed {
		t.Fatalf("Verify = %+v, %v, want the token accepted with the issuer %q", got, err, slashed)
	}
	if iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d, want 1: the URL must have one slash before .well-known", iss.DiscoveryHits())
	}
	// The same issuer without the slash is another issuer.
	_, err = v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), nil)))
	wantReason(t, err, reasonIDTokenRejected)
}

// rewriteHost sends every request to host, whatever URL it names, so that a
// test can give the fake issuer a name it does not have.
type rewriteHost struct {
	base http.RoundTripper
	host string
}

func (r rewriteHost) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Host = r.host
	return r.base.RoundTrip(clone)
}

func TestVerifyRefusesTheSchemelessGoogleIssuer(t *testing.T) {
	t.Parallel()
	const google = "https://accounts.google.com"
	iss := httpapitest.NewIssuer(t)
	clk := newManualClock()
	iss.SetDiscovery(func(doc map[string]any) {
		doc["issuer"] = google
		doc["jwks_uri"] = google + httpapitest.JWKSPath
	})
	base := rewriteHost{base: iss.Transport(), host: strings.TrimPrefix(iss.URL(), "https://")}
	v := newOIDCVerifier(t.Context(), google, iss.ClientID, clk, base, nil)

	if got, err := v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), map[string]any{"iss": google}))); err != nil || got.Issuer != google {
		t.Fatalf("Verify of the exact issuer = %+v, %v, want it accepted", got, err)
	}
	// go-oidc alone would accept this one, for Google's issuer only.
	_, err := v.Verify(oidcCtx(t), iss.Mint(iss.Claims(clk.Now(), map[string]any{"iss": "accounts.google.com"})))
	wantReason(t, err, reasonIDTokenRejected)
}

func TestVerifyErrorsNeverRepeatTheTokenOrItsClaims(t *testing.T) {
	t.Parallel()
	f := newVerifierFixture(t)
	f.ready()
	canaryIss := "https://" + oidcCanary + ".example"
	cases := map[string]struct {
		claims map[string]any
		opts   []httpapitest.MintOption
	}{
		"another issuer":      {claims: map[string]any{"iss": canaryIss, "sub": oidcCanary}},
		"another audience":    {claims: map[string]any{"aud": oidcCanary, "sub": oidcCanary}},
		"several audiences":   {claims: map[string]any{"aud": []string{oidcCanary, "cohivela-test"}, "sub": oidcCanary}},
		"a wrong azp":         {claims: map[string]any{"azp": oidcCanary, "sub": oidcCanary}},
		"a long subject":      {claims: map[string]any{"sub": oidcCanary + strings.Repeat("x", 300)}},
		"an expired token":    {claims: map[string]any{"sub": oidcCanary, "exp": f.clk.Now().Add(-time.Hour).Unix(), "iat": f.clk.Now().Add(-2 * time.Hour).Unix()}},
		"a future iat":        {claims: map[string]any{"sub": oidcCanary, "iat": f.clk.Now().Add(time.Hour).Unix()}},
		"a long lifetime":     {claims: map[string]any{"sub": oidcCanary, "exp": f.clk.Now().Add(48 * time.Hour).Unix()}},
		"an unknown key":      {claims: map[string]any{"sub": oidcCanary}, opts: []httpapitest.MintOption{httpapitest.WithKID(oidcCanary)}},
		"an unlisted key":     {claims: map[string]any{"sub": oidcCanary}, opts: []httpapitest.MintOption{httpapitest.WithUnlistedKey()}},
		"an algorithm":        {claims: map[string]any{"sub": oidcCanary}, opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", oidcCanary)}},
		"a custom header":     {claims: map[string]any{"sub": oidcCanary}, opts: []httpapitest.MintOption{httpapitest.WithHeader("x-note", oidcCanary), httpapitest.WithSignature([]byte(oidcCanary))}},
		"an auth_time string": {claims: map[string]any{"sub": oidcCanary, "auth_time": oidcCanary}},
	}
	for name, c := range cases {
		raw := f.token(c.claims, c.opts...)
		_, err := f.verify(raw)
		if err == nil {
			t.Errorf("%s: Verify accepted the token", name)
			continue
		}
		reason := idTokenFailureReason(err)
		if !slices.Contains(oidcReasons(), reason) {
			t.Errorf("%s: reason = %q (error %v), want one of the fixed words", name, reason, err)
		}
		secrets := append([]string{raw, oidcCanary, canaryIss}, strings.Split(raw, ".")...)
		assertNoLeak(t, err, secrets...)
	}
	for _, raw := range []string{oidcCanary + ".b.c", strings.Repeat(oidcCanary, 2000)} {
		_, err := f.verify(raw)
		wantReason(t, err, reasonMalformedIDToken, raw, oidcCanary)
	}
}

func TestIDTokenFailureReasonIsEmptyForOtherErrors(t *testing.T) {
	t.Parallel()
	for _, err := range []error{nil, errors.New("other"), context.Canceled, fmt.Errorf("wrapped: %w", context.DeadlineExceeded)} {
		if got := idTokenFailureReason(err); got != "" {
			t.Errorf("idTokenFailureReason(%v) = %q, want empty", err, got)
		}
	}
	wrapped := fmt.Errorf("authenticate: %w", refuse(reasonExpired, nil))
	if got := idTokenFailureReason(wrapped); got != reasonExpired {
		t.Errorf("reason of a wrapped refusal = %q, want %q", got, reasonExpired)
	}
}
