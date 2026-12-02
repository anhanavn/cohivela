package httpapitest

// The table of ID tokens: the only list of the cases of steps 1 to 12 of the
// table in 09 §9.3, each refused token with the word it is refused with and an
// accepted token at each limit (16 KiB, exp, nbf, iat, the lifetime, the
// length of sub). The server's verifier tests and the CLI's login tests run
// every case against their own code, so the two verifiers cannot drift apart
// unnoticed (TEST-E2E-11). A word is a plain string, and the table cannot use
// the constants of adapter/httpapi: that package's tests import this one.

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The words of 09 §9.3 a refused token carries. issuer_unavailable is the
// ninth word of the server and has no token: no case can ask for it.
const (
	malformedIDToken = "malformed_id_token"
	algNotAllowed    = "alg_not_allowed"
	expired          = "expired"
	idTokenRejected  = "id_token_rejected"
	azpMismatch      = "azp_mismatch"
	iatInvalid       = "iat_invalid"
	lifetimeTooLong  = "lifetime_too_long"
	subjectInvalid   = "subject_invalid"
)

// idTokenMaxBytes is the longest ID token a verifier accepts (09 §9.3, step 1).
const idTokenMaxBytes = 16 * 1024

// IDTokenCase is one token of the table and what a verifier must make of it.
type IDTokenCase struct {
	// Name says what the token is and what is expected of it. It is unique in
	// the table.
	Name string
	// Claims change the claims of Issuer.Claims at the instant of the table, as
	// Claims takes overrides: a nil value removes a claim. They include the
	// extra claims given to IDTokenCases, and the case's own claims win over
	// them. A fault of the token endpoint (IDTokenFault) takes them as they are.
	Claims map[string]any
	// Options are given to Issuer.Mint (the algorithm, the header, the
	// signature). A case with a Build does not use them.
	Options []MintOption
	// Build, when it is not nil, returns the raw token instead of
	// Mint(claims, Options...): a token that is not a signed JWS, or one made
	// by hand. It gets the claims of Issuer.Claims with Claims applied, in a
	// map it may change.
	Build func(t testing.TB, iss *Issuer, claims map[string]any) string
	// Want is the failure_reason a verifier must give for the token, one of the
	// eight words of 09 §9.3 (Verification); "" means the token is accepted.
	Want string
	// AuthTime is the auth_time of an accepted token as a verifier reports it,
	// in whole seconds in UTC: the zero time when the token has none. It is the
	// instant of the table for a case that does not set auth_time itself, and
	// the zero time for a refused token. It supposes that the extra claims of
	// IDTokenCases do not name auth_time.
	AuthTime time.Time

	now time.Time
}

// Token returns the raw token of the case as iss issues it. It fails the test
// when the token cannot be built, so call it from the test's goroutine.
func (c IDTokenCase) Token(t testing.TB, iss *Issuer) string {
	t.Helper()
	claims := iss.Claims(c.now, c.Claims)
	if c.Build != nil {
		return c.Build(t, iss, claims)
	}
	return iss.Mint(claims, c.Options...)
}

// IDTokenCases returns the table of ID tokens for the instant now, which must
// be the instant of the verifier's clock: a case such as "a token that expires
// in a second" is relative to it. The tokens are those of an issuer whose
// ClientID is DefaultClientID. extra claims are added to every case, for the
// login's nonce; a claim a case sets itself keeps the case's value, and extra
// must not name a claim the table tests (iss, aud, azp, sub, iat, exp, nbf,
// auth_time). The slice is new at each call, and a caller may change it.
func IDTokenCases(now time.Time, extra map[string]any) []IDTokenCase {
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }
	second := func(unix int64) time.Time { return time.Unix(unix, 0).UTC() }
	raw := func(token string) func(testing.TB, *Issuer, map[string]any) string {
		return func(testing.TB, *Issuer, map[string]any) string { return token }
	}
	// segments mints the plain token and returns what f makes of its three
	// segments.
	segments := func(f func(s []string) string) func(testing.TB, *Issuer, map[string]any) string {
		return func(_ testing.TB, iss *Issuer, claims map[string]any) string {
			return f(strings.Split(iss.Mint(claims), "."))
		}
	}
	confusion := func(secret func(iss *Issuer) []byte) func(testing.TB, *Issuer, map[string]any) string {
		return func(_ testing.TB, iss *Issuer, claims map[string]any) string {
			return iss.HS256Token(claims, secret(iss))
		}
	}
	rsaDER := func(iss *Issuer) []byte { der, _ := iss.RSAPublicKey(); return der }
	rsaN := func(iss *Issuer) []byte { _, n := iss.RSAPublicKey(); return n }
	longSubject := func(n int, r string) string { return strings.Repeat(r, n) }

	cases := []IDTokenCase{
		// The algorithm: each of the three Cohivela accepts, and the ones it does not.
		{Name: "an RS256 token is accepted", Options: []MintOption{WithAlg(RS256)}},
		{Name: "a PS256 token is accepted", Options: []MintOption{WithAlg(PS256)}},
		{Name: "an ES256 token is accepted", Options: []MintOption{WithAlg(ES256)}},
		{Name: "alg none is refused", Options: []MintOption{WithHeader("alg", "none"), WithSignature(nil)}, Want: algNotAllowed},
		{Name: "alg none with a signature is refused", Options: []MintOption{WithHeader("alg", "none"), WithSignature([]byte("sig"))}, Want: algNotAllowed},
		{Name: "HS256 signed with the RSA public key as secret is refused", Want: algNotAllowed, Build: confusion(rsaDER)},
		{Name: "HS256 signed with the RSA modulus as secret is refused", Want: algNotAllowed, Build: confusion(rsaN)},
		{Name: "RS384 is refused", Options: []MintOption{WithHeader("alg", "RS384")}, Want: algNotAllowed},
		{Name: "ES384 is refused", Options: []MintOption{WithHeader("alg", "ES384")}, Want: algNotAllowed},
		{Name: "EdDSA is refused", Options: []MintOption{WithHeader("alg", "EdDSA")}, Want: algNotAllowed},
		{Name: "a lower-case alg is refused", Options: []MintOption{WithHeader("alg", "rs256")}, Want: algNotAllowed},
		{Name: "an alg that is not a string is malformed", Options: []MintOption{WithHeader("alg", 256)}, Want: malformedIDToken},
		{Name: "a header without alg is malformed", Options: []MintOption{WithHeader("alg", nil)}, Want: malformedIDToken},

		// The signature.
		{Name: "an unknown key ID is rejected", Options: []MintOption{WithKID("no-such-key")}, Want: idTokenRejected},
		{Name: "a listed key ID signed by an unlisted RSA key is rejected", Options: []MintOption{WithUnlistedKey()}, Want: idTokenRejected},
		{Name: "a listed key ID signed by an unlisted ES256 key is rejected", Options: []MintOption{WithAlg(ES256), WithUnlistedKey()}, Want: idTokenRejected},
		{Name: "a garbage signature is rejected", Options: []MintOption{WithSignature([]byte("not a signature"))}, Want: idTokenRejected},
		{Name: "an empty signature is rejected", Options: []MintOption{WithSignature(nil)}, Want: idTokenRejected},
		{Name: "an ES256 header on an RSA key ID is rejected", Want: idTokenRejected,
			Build: func(_ testing.TB, iss *Issuer, claims map[string]any) string {
				return iss.Mint(claims, WithAlg(ES256), WithKID(iss.KeyID(RS256)))
			}},

		// The shape.
		{Name: "a token of two segments is malformed", Build: raw("e30.e30"), Want: malformedIDToken},
		{Name: "a token of four segments is malformed", Build: raw("e30.e30.e30.e30"), Want: malformedIDToken},
		{Name: "an empty token is malformed", Build: raw(""), Want: malformedIDToken},
		{Name: "a header that is not base64url is malformed", Build: raw("!!!.e30.e30"), Want: malformedIDToken},
		{Name: "a header with base64 padding is malformed", Build: raw("e30=.e30.e30"), Want: malformedIDToken},
		{Name: "a header that is not JSON is malformed", Build: raw(base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".e30.e30"), Want: malformedIDToken},
		{Name: "a header that is a JSON array is malformed", Build: raw("W10.e30.e30"), Want: malformedIDToken},
		{Name: "a header that is JSON null is malformed", Build: raw("bnVsbA.e30.e30"), Want: malformedIDToken},
		{Name: "a token with a space is malformed", Want: malformedIDToken,
			Build: func(_ testing.TB, iss *Issuer, claims map[string]any) string { return iss.Mint(claims) + " " }},
		{Name: "a token with a line break is malformed", Want: malformedIDToken,
			Build: func(_ testing.TB, iss *Issuer, claims map[string]any) string { return "\n" + iss.Mint(claims) }},
		{Name: "a JSON serialization with two dots is malformed", Build: raw(`{"payload":"e30","protected":"e30","signature":"x.y.z"}`), Want: malformedIDToken},
		// Well-shaped, with a payload go-oidc cannot parse: refused by the library.
		{Name: "a payload that is not valid base64url is rejected", Want: idTokenRejected,
			Build: segments(func(s []string) string { return s[0] + ".A." + s[2] })},
		{Name: "a payload that is not JSON is rejected", Want: idTokenRejected,
			Build: segments(func(s []string) string {
				return s[0] + "." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + "." + s[2]
			})},
		{Name: "a payload that is a JSON array is rejected", Want: idTokenRejected,
			Build: segments(func(s []string) string { return s[0] + ".W10." + s[2] })},
		{Name: "a token of 17 KiB is malformed", Claims: map[string]any{"pad": strings.Repeat("p", 13000)}, Want: malformedIDToken},
		{Name: "a 17 KiB segment of garbage is malformed", Build: raw(strings.Repeat("a", 17*1024) + ".e30.e30"), Want: malformedIDToken},
		{Name: "a token of exactly 16 KiB is accepted",
			Build: func(t testing.TB, iss *Issuer, claims map[string]any) string {
				t.Helper()
				return tokenOfLength(t, iss, claims, idTokenMaxBytes)
			}},
		{Name: "a token of 16 KiB and one byte is malformed", Want: malformedIDToken,
			Build: func(t testing.TB, iss *Issuer, claims map[string]any) string {
				t.Helper()
				return tokenOfLength(t, iss, claims, idTokenMaxBytes+1)
			}},
		{Name: "the largest token a padding claim fits within 16 KiB is accepted",
			Build: func(t testing.TB, iss *Issuer, claims map[string]any) string {
				t.Helper()
				within, _ := paddingEdge(t, iss, claims)
				return within
			}},
		{Name: "the first token a padding claim makes over 16 KiB is malformed", Want: malformedIDToken,
			Build: func(t testing.TB, iss *Issuer, claims map[string]any) string {
				t.Helper()
				_, over := paddingEdge(t, iss, claims)
				return over
			}},

		// The typ: an OAuth access token (RFC 9068 §4) is not an ID token.
		{Name: "typ at+jwt is rejected", Options: []MintOption{WithHeader("typ", "at+jwt")}, Want: idTokenRejected},
		{Name: "typ application/at+jwt is rejected", Options: []MintOption{WithHeader("typ", "application/at+jwt")}, Want: idTokenRejected},
		{Name: "typ AT+JWT is rejected whatever the case", Options: []MintOption{WithHeader("typ", "AT+JWT")}, Want: idTokenRejected},
		{Name: "typ Application/At+Jwt is rejected whatever the case", Options: []MintOption{WithHeader("typ", "Application/At+Jwt")}, Want: idTokenRejected},
		{Name: "typ JWT is accepted", Options: []MintOption{WithHeader("typ", "JWT")}},
		{Name: "typ jwt in lower case is accepted", Options: []MintOption{WithHeader("typ", "jwt")}},
		{Name: "no typ is accepted", Options: []MintOption{WithHeader("typ", nil)}},
		{Name: "a typ that merely contains at+jwt is accepted", Options: []MintOption{WithHeader("typ", "not-at+jwt")}},

		// iss, aud and azp.
		{Name: "another issuer is rejected", Claims: map[string]any{"iss": "https://other.example"}, Want: idTokenRejected},
		{Name: "the issuer with a trailing slash is rejected", Want: idTokenRejected,
			Build: func(_ testing.TB, iss *Issuer, claims map[string]any) string {
				claims["iss"] = iss.URL() + "/"
				return iss.Mint(claims)
			}},
		{Name: "an audience without the client ID is rejected", Claims: map[string]any{"aud": "another-client"}, Want: idTokenRejected},
		{Name: "an audience list without the client ID is rejected", Claims: map[string]any{"aud": []string{"a", "b"}}, Want: idTokenRejected},
		{Name: "no audience is rejected", Claims: map[string]any{"aud": nil}, Want: idTokenRejected},
		{Name: "several audiences without azp are refused", Claims: map[string]any{"aud": []string{DefaultClientID, "other"}}, Want: azpMismatch},
		{Name: "several audiences with another azp are refused", Claims: map[string]any{"aud": []string{DefaultClientID, "other"}, "azp": "other"}, Want: azpMismatch},
		{Name: "a wrong azp on a single audience is refused", Claims: map[string]any{"azp": "other"}, Want: azpMismatch},
		{Name: "an empty azp is refused", Claims: map[string]any{"azp": ""}, Want: azpMismatch},
		{Name: "a null azp is refused", Claims: map[string]any{"azp": json.RawMessage("null")}, Want: azpMismatch},
		{Name: "an azp that is not a string is refused", Claims: map[string]any{"azp": 7}, Want: azpMismatch},
		{Name: "several audiences with the client ID as azp are accepted", Claims: map[string]any{"aud": []string{"other", DefaultClientID}, "azp": DefaultClientID}},
		{Name: "a single audience in a list is accepted without azp", Claims: map[string]any{"aud": []string{DefaultClientID}}},
		{Name: "azp equal to the client ID is accepted", Claims: map[string]any{"azp": DefaultClientID}},

		// exp, nbf, iat and the lifetime.
		{Name: "an expired token is expired", Claims: map[string]any{"iat": at(-2 * time.Hour), "exp": at(-time.Second)}, Want: expired},
		{Name: "a token that expires now is expired", Claims: map[string]any{"exp": at(0)}, Want: expired},
		{Name: "a token without exp is expired", Claims: map[string]any{"exp": nil}, Want: expired},
		{Name: "a token that expires in a second is accepted", Claims: map[string]any{"exp": at(time.Second)}},
		{Name: "nbf 5 minutes ahead is accepted", Claims: map[string]any{"nbf": at(5 * time.Minute)}},
		{Name: "nbf 5 minutes and a second ahead is rejected", Claims: map[string]any{"nbf": at(5*time.Minute + time.Second)}, Want: idTokenRejected},
		{Name: "nbf in the past is accepted", Claims: map[string]any{"nbf": at(-time.Hour)}},
		{Name: "iat 61 seconds ahead is refused", Claims: map[string]any{"iat": at(61 * time.Second)}, Want: iatInvalid},
		{Name: "iat 60 seconds ahead is accepted", Claims: map[string]any{"iat": at(60 * time.Second)}},
		{Name: "iat a day ahead is refused", Claims: map[string]any{"iat": at(24 * time.Hour), "exp": at(25 * time.Hour)}, Want: iatInvalid},
		{Name: "a token without iat is refused", Claims: map[string]any{"iat": nil}, Want: iatInvalid},
		{Name: "an iat that is a string is refused", Claims: map[string]any{"iat": fmt.Sprint(now.Unix())}, Want: iatInvalid},
		{Name: "a null iat is rejected", Claims: map[string]any{"iat": json.RawMessage("null")}, Want: idTokenRejected},
		{Name: "a lifetime of 24 hours and a second is refused", Claims: map[string]any{"iat": at(0), "exp": at(24*time.Hour + time.Second)}, Want: lifetimeTooLong},
		{Name: "a lifetime of exactly 24 hours is accepted", Claims: map[string]any{"iat": at(0), "exp": at(24 * time.Hour)}},
		{Name: "an old iat makes the lifetime too long", Claims: map[string]any{"iat": at(-25 * time.Hour), "exp": at(time.Hour)}, Want: lifetimeTooLong},

		// sub.
		{Name: "a missing sub is refused", Claims: map[string]any{"sub": nil}, Want: subjectInvalid},
		{Name: "an empty sub is refused", Claims: map[string]any{"sub": ""}, Want: subjectInvalid},
		{Name: "a sub of 256 characters is refused", Claims: map[string]any{"sub": longSubject(256, "a")}, Want: subjectInvalid},
		{Name: "a sub of 256 multi-byte characters is refused", Claims: map[string]any{"sub": longSubject(256, "é")}, Want: subjectInvalid},
		{Name: "a sub with a NUL is refused", Claims: map[string]any{"sub": "a\x00b"}, Want: subjectInvalid},
		{Name: "a sub that is a number is rejected", Claims: map[string]any{"sub": 5}, Want: idTokenRejected},
		{Name: "a sub of 255 characters is accepted", Claims: map[string]any{"sub": longSubject(255, "a")}},
		{Name: "a sub of 255 multi-byte characters is accepted", Claims: map[string]any{"sub": longSubject(255, "é")}},
		{Name: "a sub of one character is accepted", Claims: map[string]any{"sub": "x"}},

		// auth_time, when present, is a JSON number (step 12). A missing one
		// is not an error here: it fails a step-up route.
		{Name: "a token without auth_time is accepted and has none", Claims: map[string]any{"auth_time": nil}},
		{Name: "an auth_time of three minutes ago is accepted as sent", Claims: map[string]any{"auth_time": at(-3 * time.Minute)}, AuthTime: second(at(-3 * time.Minute))},
		{Name: "an auth_time of two days ago is accepted for the step-up check to judge", Claims: map[string]any{"auth_time": at(-48 * time.Hour)}, AuthTime: second(at(-48 * time.Hour))},
		{Name: "an auth_time an hour ahead is accepted for the step-up check to judge", Claims: map[string]any{"auth_time": at(time.Hour)}, AuthTime: second(at(time.Hour))},
		{Name: "an auth_time with a fraction of a second is accepted and the fraction dropped", Claims: map[string]any{"auth_time": float64(now.Unix()) + 0.9}, AuthTime: second(now.Unix())},
		{Name: "an auth_time of 0 is accepted, the epoch is a date", Claims: map[string]any{"auth_time": 0}, AuthTime: second(0)},
		{Name: "an auth_time that is a string is rejected, even a numeric one", Claims: map[string]any{"auth_time": fmt.Sprint(now.Unix())}, Want: idTokenRejected},
		{Name: "a null auth_time is rejected, not read as absent", Claims: map[string]any{"auth_time": json.RawMessage("null")}, Want: idTokenRejected},
		{Name: "an auth_time that is a boolean is rejected", Claims: map[string]any{"auth_time": true}, Want: idTokenRejected},
		{Name: "an auth_time that is an object is rejected", Claims: map[string]any{"auth_time": map[string]any{"t": 1}}, Want: idTokenRejected},
		{Name: "a negative auth_time is rejected", Claims: map[string]any{"auth_time": -1}, Want: idTokenRejected},
		{Name: "an auth_time of the last second of year 9999 is accepted", Claims: map[string]any{"auth_time": int64(253402300799)}, AuthTime: second(253402300799)},
		{Name: "an auth_time after year 9999 is rejected", Claims: map[string]any{"auth_time": int64(253402300800)}, Want: idTokenRejected},
	}
	for i := range cases {
		c := &cases[i]
		c.now = now
		if _, own := c.Claims["auth_time"]; c.Want == "" && !own {
			c.AuthTime = second(now.Unix())
		}
		if len(extra) == 0 {
			continue
		}
		merged := make(map[string]any, len(extra)+len(c.Claims))
		for k, v := range extra {
			merged[k] = v
		}
		for k, v := range c.Claims {
			merged[k] = v
		}
		c.Claims = merged
	}
	return cases
}

// tokenOfLength mints an ES256 token of exactly size bytes from claims, by
// growing a padding claim. The base64 of the payload skips some lengths (one
// in four), so a header member of up to three bytes more moves the token to a
// length that is in reach.
func tokenOfLength(t testing.TB, iss *Issuer, claims map[string]any, size int) string {
	t.Helper()
	for fill := range 4 {
		opts := []MintOption{WithAlg(ES256)}
		if fill > 0 {
			opts = append(opts, WithHeader("x", strings.Repeat("h", fill)))
		}
		for pad := padBelow(iss, claims, opts, size); ; pad++ {
			claims["pad"] = strings.Repeat("p", pad)
			token := iss.Mint(claims, opts...)
			if len(token) == size {
				return token
			}
			if len(token) > size {
				break
			}
		}
	}
	t.Fatalf("httpapitest: no token of exactly %d bytes found", size)
	return ""
}

// padBelow is a length of the padding claim a few bytes short of the one that
// makes the token of claims and opts size bytes long: the payload grows by four
// base64 characters for every three bytes of padding.
func padBelow(iss *Issuer, claims map[string]any, opts []MintOption, size int) int {
	claims["pad"] = ""
	return max((size-len(iss.Mint(claims, opts...)))*3/4-4, 0)
}

// paddingEdge grows a padding claim until the ES256 token is over the limit
// of 16 KiB and returns the last token within it and the first one over it.
// The padding grows the token by one or two bytes per byte (base64), so the
// token within the limit is no more than two bytes short of it.
func paddingEdge(t testing.TB, iss *Issuer, claims map[string]any) (within, over string) {
	t.Helper()
	opts := []MintOption{WithAlg(ES256)}
	for pad := padBelow(iss, claims, opts, idTokenMaxBytes); ; pad++ {
		claims["pad"] = strings.Repeat("p", pad)
		token := iss.Mint(claims, opts...)
		if len(token) > idTokenMaxBytes {
			over = token
			break
		}
		within = token
	}
	if len(within) < idTokenMaxBytes-2 {
		t.Fatalf("httpapitest: the largest token within the limit has %d bytes, want within 2 of %d", len(within), idTokenMaxBytes)
	}
	return within, over
}

// HS256Token returns a token of claims signed with HMAC-SHA256 under secret:
// the algorithm-confusion attack when the secret is the issuer's RSA public
// key (RSAPublicKey). The header is the issuer's own, with alg HS256 and the
// kid of the RS256 key.
func (i *Issuer) HS256Token(claims map[string]any, secret []byte) string {
	i.t.Helper()
	unsigned := i.Mint(claims, WithHeader("alg", "HS256"), WithSignature(nil))
	input := strings.TrimSuffix(unsigned, ".") // header.payload
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(input))
	return input + "." + b64(mac.Sum(nil))
}

// RSAPublicKey is the issuer's RSA public key as published in its JWKS: its
// PKIX DER encoding and its modulus bytes, the two things an attacker would
// try as an HMAC secret. It makes no request, so it counts no JWKS hit.
func (i *Issuer) RSAPublicKey() (der, modulus []byte) {
	i.t.Helper()
	i.mu.Lock()
	keys := i.keys
	i.mu.Unlock()
	pub := &keys.rsa.PublicKey
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		i.t.Fatalf("httpapitest: encode the RSA public key: %v", err)
	}
	return der, pub.N.Bytes()
}
