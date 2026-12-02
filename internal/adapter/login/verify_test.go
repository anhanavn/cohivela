package login

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/clock"
)

// settableClock is a clock a test moves.
type settableClock struct{ t time.Time }

func (c *settableClock) Now() time.Time { return c.t }

// tableWords is every word of the table of 09 §9.3 that a token can ask for,
// written here independently of the constants of verify.go.
func tableWords() []string {
	return []string{
		"malformed_id_token", "alg_not_allowed", "expired", "id_token_rejected",
		"azp_mismatch", "iat_invalid", "lifetime_too_long", "subject_invalid",
	}
}

// newTestVerifier is a verifier of the fake issuer whose key set is the one the
// issuer serves now: the bytes the login would have fetched.
func newTestVerifier(t testing.TB, iss *httpapitest.Issuer, clk clock.Clock, algs ...string) *verifier {
	t.Helper()
	if len(algs) == 0 {
		algs = []string{"RS256", "PS256", "ES256"}
	}
	p := provider{issuer: iss.URL(), jwksURI: iss.URL() + httpapitest.JWKSPath, algs: algs}
	v, err := newVerifier(t.Context(), p, iss.ClientID, clk, fetchBody(t, iss, httpapitest.JWKSPath))
	if err != nil {
		t.Fatalf("newVerifier: %v", err)
	}
	return v
}

func tokenWord(err error) string {
	if e, ok := errors.AsType[*idTokenError](err); ok {
		return e.word
	}
	return ""
}

// TestVerifyRunsTheTableOfIDTokens runs the table of httpapitest against the
// verifier itself, which a login test cannot see into: the claims of an accepted
// token and the nonce, and that go-oidc never reached the network.
func TestVerifyRunsTheTableOfIDTokens(t *testing.T) {
	t.Parallel()
	for _, tc := range httpapitest.IDTokenCases(epoch, map[string]any{"nonce": wantNonce}) {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
			v := newTestVerifier(t, iss, fixedClock{epoch})
			raw := tc.Token(t, iss)
			got, err := v.verify(boundedContext(t), raw)
			if iss.JWKSHits() != 1 {
				t.Errorf("JWKS hits = %d, want 1: the one fetch of the test, and go-oidc's own go to the bytes it was given", iss.JWKSHits())
			}
			if tc.Want == "" {
				if err != nil {
					t.Fatalf("verify = %v, want the token accepted", err)
				}
				if got.iss != iss.URL() || got.sub == "" || len(got.aud) == 0 {
					t.Errorf("result = %+v, want the issuer, a subject and an audience", got)
				}
				if !got.authTime.Equal(tc.AuthTime) || got.authTime.IsZero() != tc.AuthTime.IsZero() || (!got.authTime.IsZero() && got.authTime.Location() != time.UTC) {
					t.Errorf("auth_time = %v, want %v in UTC", got.authTime, tc.AuthTime)
				}
				if !got.hasNonce || got.nonce != wantNonce {
					t.Errorf("nonce = %q (%t), want the one of the table's extra claims", got.nonce, got.hasNonce)
				}
				if got.exp.IsZero() || got.iat.IsZero() || got.exp.Location() != time.UTC || got.iat.Location() != time.UTC {
					t.Errorf("exp %v, iat %v, want both in UTC", got.exp, got.iat)
				}
				return
			}
			if !got.exp.IsZero() || got.sub != "" || got.iss != "" {
				t.Errorf("a refused token returned %+v, want the zero value", got)
			}
			if tokenWord(err) != tc.Want {
				t.Errorf("verify = %v, want the word %q", err, tc.Want)
			}
			if err != nil && errors.Unwrap(err) != nil {
				t.Errorf("the error of a refused token has a cause %v, want only its word", errors.Unwrap(err))
			}
			if err != nil && raw != "" && strings.Contains(err.Error(), raw) {
				t.Error("the error repeats the token")
			}
		})
	}
}

// TestTheTableOfIDTokensHasACaseForEveryWord checks that the table gives each
// word of 09 §9.3 to some case, and gives no word the login does not have.
func TestTheTableOfIDTokensHasACaseForEveryWord(t *testing.T) {
	t.Parallel()
	cases := httpapitest.IDTokenCases(epoch, nil)
	for _, word := range tableWords() {
		if !slices.ContainsFunc(cases, func(c httpapitest.IDTokenCase) bool { return c.Want == word }) {
			t.Errorf("no case of the table of ID tokens has the word %q", word)
		}
	}
	for _, c := range cases {
		if c.Want != "" && !slices.Contains(tableWords(), c.Want) {
			t.Errorf("case %q has the word %q, which the login never gives", c.Name, c.Want)
		}
	}
	for _, word := range []string{wordMalformedIDToken, wordAlgNotAllowed, wordExpired, wordIDTokenRejected, wordAZPMismatch, wordIATInvalid, wordLifetimeTooLong, wordSubjectInvalid} {
		if !slices.Contains(tableWords(), word) {
			t.Errorf("the login has the word %q, which is not in the table of 09 §9.3", word)
		}
	}
}

func TestVerifyReturnsEveryClaimTheLoginNeedsLater(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
	v := newTestVerifier(t, iss, fixedClock{epoch})
	authTime := epoch.Add(-90 * time.Second)
	raw := iss.Mint(iss.Claims(epoch, map[string]any{
		"aud": []string{"other", iss.ClientID}, "azp": iss.ClientID, "sub": "subject-é",
		"iat": epoch.Add(-time.Minute).Unix(), "exp": epoch.Add(2 * time.Hour).Unix(),
		"auth_time": authTime.Unix(), "nonce": "the-nonce",
	}), httpapitest.WithAlg(httpapitest.ES256))
	got, err := v.verify(boundedContext(t), raw)
	if err != nil {
		t.Fatalf("verify = %v, want the token accepted", err)
	}
	if got.iss != iss.URL() || got.sub != "subject-é" || got.azp != iss.ClientID || !slices.Equal(got.aud, []string{"other", iss.ClientID}) {
		t.Errorf("iss %q, sub %q, azp %q, aud %v, want the claims of the token", got.iss, got.sub, got.azp, got.aud)
	}
	if !got.exp.Equal(epoch.Add(2*time.Hour)) || !got.iat.Equal(epoch.Add(-time.Minute)) || !got.authTime.Equal(authTime) {
		t.Errorf("exp %v, iat %v, auth_time %v, want the claims of the token", got.exp, got.iat, got.authTime)
	}
	if !got.nonceIs("the-nonce") || got.nonceIs("another") || got.nonceIs("") {
		t.Error("nonceIs does not compare the nonce of the token with the one sent")
	}
}

func TestVerifyReadsTheNonceByItsExactNameAndOnlyAsAString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		claims map[string]any
		has    bool
		want   string
	}{
		{"nonce", map[string]any{"nonce": "n"}, true, "n"},
		{"an empty nonce", map[string]any{"nonce": ""}, true, ""},
		{"no nonce", map[string]any{"nonce": nil}, false, ""},
		{"NONCE alone", map[string]any{"nonce": nil, "NONCE": "n"}, false, ""},
		{"Nonce alone", map[string]any{"nonce": nil, "Nonce": "n"}, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
			v := newTestVerifier(t, iss, fixedClock{epoch})
			got, err := v.verify(boundedContext(t), iss.Mint(iss.Claims(epoch, tt.claims)))
			if err != nil {
				t.Fatalf("verify = %v, want the token accepted: the nonce is checked after, by the login", err)
			}
			if got.hasNonce != tt.has || got.nonce != tt.want {
				t.Errorf("nonce = %q (%t), want %q (%t)", got.nonce, got.hasNonce, tt.want, tt.has)
			}
			if tt.has && !got.nonceIs(tt.want) || !tt.has && got.nonceIs(tt.want) {
				t.Errorf("nonceIs(%q) = %t, want %t", tt.want, got.nonceIs(tt.want), tt.has)
			}
		})
	}
}

func TestVerifyUsesTheClockItWasGiven(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
	clk := &settableClock{epoch}
	v := newTestVerifier(t, iss, clk)
	raw := iss.Mint(iss.Claims(epoch, nil)) // expires at epoch + 1 h
	if _, err := v.verify(boundedContext(t), raw); err != nil {
		t.Fatalf("verify at the epoch = %v, want accepted", err)
	}
	clk.t = epoch.Add(time.Hour - time.Second)
	if _, err := v.verify(boundedContext(t), raw); err != nil {
		t.Errorf("verify a second before exp = %v, want accepted", err)
	}
	clk.t = epoch.Add(time.Hour) // exp is the current second: expired
	if _, err := v.verify(boundedContext(t), raw); tokenWord(err) != wordExpired {
		t.Errorf("verify at exp = %v, want the word %q", err, wordExpired)
	}
	clk.t = epoch.Add(-61 * time.Second) // the token was issued 61 s ahead of this clock
	if _, err := v.verify(boundedContext(t), raw); tokenWord(err) != wordIATInvalid {
		t.Errorf("verify with the clock 61 s before iat = %v, want the word %q", err, wordIATInvalid)
	}
}

func TestVerifyReturnsTheContextErrorWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
	v := newTestVerifier(t, iss, fixedClock{epoch})
	raw := iss.Mint(iss.Claims(epoch, nil), httpapitest.WithKID("no-such-key")) // needs the key set to be judged
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := v.verify(ctx, raw)
	if !errors.Is(err, context.Canceled) || tokenWord(err) != "" {
		t.Errorf("verify = %v (word %q), want the context's error and no word", err, tokenWord(err))
	}
}

func TestVerifyErrorsNeverRepeatTheTokenOrItsClaims(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
	v := newTestVerifier(t, iss, fixedClock{epoch})
	const canary = "canary-claim-value-6c2d"
	cases := map[string]struct {
		claims map[string]any
		opts   []httpapitest.MintOption
	}{
		"another issuer":    {claims: map[string]any{"iss": "https://" + canary + ".example", "sub": canary}},
		"another audience":  {claims: map[string]any{"aud": canary, "sub": canary}},
		"a wrong azp":       {claims: map[string]any{"azp": canary, "sub": canary}},
		"a long subject":    {claims: map[string]any{"sub": canary + strings.Repeat("x", 300)}},
		"an expired token":  {claims: map[string]any{"sub": canary, "exp": epoch.Add(-time.Hour).Unix(), "iat": epoch.Add(-2 * time.Hour).Unix()}},
		"an unknown key":    {claims: map[string]any{"sub": canary}, opts: []httpapitest.MintOption{httpapitest.WithKID(canary)}},
		"an unlisted key":   {claims: map[string]any{"sub": canary}, opts: []httpapitest.MintOption{httpapitest.WithUnlistedKey()}},
		"an algorithm":      {claims: map[string]any{"sub": canary}, opts: []httpapitest.MintOption{httpapitest.WithHeader("alg", canary)}},
		"an auth_time text": {claims: map[string]any{"sub": canary, "auth_time": canary}},
	}
	for name, c := range cases {
		raw := iss.Mint(iss.Claims(epoch, c.claims), c.opts...)
		_, err := v.verify(boundedContext(t), raw)
		word := tokenWord(err)
		if err == nil || !slices.Contains(tableWords(), word) {
			t.Errorf("%s: verify = %v, want a refusal with one of the fixed words", name, err)
			continue
		}
		if want := "id token refused: " + word; err.Error() != want {
			t.Errorf("%s: error text = %q, want exactly %q", name, err.Error(), want)
		}
		requireNoSecret(t, err, nil, append([]string{raw, canary}, strings.Split(raw, ".")...)...)
	}
	for _, raw := range []string{canary + ".b.c", strings.Repeat(canary, 2000)} {
		_, err := v.verify(boundedContext(t), raw)
		if tokenWord(err) != wordMalformedIDToken {
			t.Errorf("verify = %v, want %q", err, wordMalformedIDToken)
		}
		requireNoSecret(t, err, nil, canary)
	}
}

// TestVerifyNeverUsesAKeySetThatIgnoresTheKeyID is the test of the choice of
// key set: a token that names a key ID the issuer does not publish is signed
// with a key it does publish, so a key set that ignores the ID (go-oidc's
// StaticKeySet) would accept it.
func TestVerifyNeverUsesAKeySetThatIgnoresTheKeyID(t *testing.T) {
	t.Parallel()
	for _, alg := range []string{httpapitest.RS256, httpapitest.PS256, httpapitest.ES256} {
		t.Run(alg, func(t *testing.T) {
			t.Parallel()
			iss := httpapitest.NewIssuer(t, httpapitest.WithClock(fixedClock{epoch}))
			v := newTestVerifier(t, iss, fixedClock{epoch})
			good := iss.Mint(iss.Claims(epoch, nil), httpapitest.WithAlg(alg))
			if _, err := v.verify(boundedContext(t), good); err != nil {
				t.Fatalf("verify of the token with its own key ID = %v, want accepted", err)
			}
			named := iss.Mint(iss.Claims(epoch, nil), httpapitest.WithAlg(alg), httpapitest.WithKID("a-key-the-issuer-never-published"))
			if _, err := v.verify(boundedContext(t), named); tokenWord(err) != wordIDTokenRejected {
				t.Errorf("verify of a token with an unknown key ID = %v, want %q", err, wordIDTokenRejected)
			}
			otherKey := iss.Mint(iss.Claims(epoch, nil), httpapitest.WithAlg(alg), httpapitest.WithKID(otherKeyID(iss, alg)))
			if _, err := v.verify(boundedContext(t), otherKey); tokenWord(err) != wordIDTokenRejected {
				t.Errorf("verify of a token naming another algorithm's key = %v, want %q", err, wordIDTokenRejected)
			}
			if iss.JWKSHits() != 1 {
				t.Errorf("JWKS hits = %d, want 1: a key ID that is not in the key set is never looked for at the network", iss.JWKSHits())
			}
		})
	}
}

// otherKeyID is the key ID of a key of another algorithm than alg.
func otherKeyID(iss *httpapitest.Issuer, alg string) string {
	if alg == httpapitest.ES256 {
		return iss.KeyID(httpapitest.RS256)
	}
	return iss.KeyID(httpapitest.ES256)
}

func TestKeySetAnswerServesOnlyTheKeySetItWasGiven(t *testing.T) {
	t.Parallel()
	const jwksURL = "https://issuer.example/jwks?x=1"
	k := keySetAnswer{url: jwksURL, body: []byte(`{"keys":[]}`)}
	tests := []struct {
		name   string
		method string
		url    string
		ok     bool
	}{
		{"a GET of the key set", http.MethodGet, jwksURL, true},
		{"a GET of the key set again", http.MethodGet, jwksURL, true},
		{"a POST of the key set", http.MethodPost, jwksURL, false},
		{"another path", http.MethodGet, "https://issuer.example/other", false},
		{"another host", http.MethodGet, "https://other.example/jwks?x=1", false},
		{"another query", http.MethodGet, "https://issuer.example/jwks?x=2", false},
		{"no query", http.MethodGet, "https://issuer.example/jwks", false},
		{"http", http.MethodGet, "http://issuer.example/jwks?x=1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), tt.method, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := k.RoundTrip(req)
			if !tt.ok {
				if !errors.Is(err, errKeySetOnly) || resp != nil {
					t.Fatalf("RoundTrip = %v, %v, want errKeySetOnly: nothing else is answered, and nothing reaches the network", resp, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RoundTrip = %v, want the key set", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || string(body) != `{"keys":[]}` {
				t.Errorf("answer = %d %q, want 200 and the bytes of the key set", resp.StatusCode, body)
			}
		})
	}
}

func TestNewVerifierRefusesAKeySetURLItCannotParse(t *testing.T) {
	t.Parallel()
	_, err := newVerifier(t.Context(), provider{issuer: "https://i.example", jwksURI: "https://a b/\x7f"}, "c", fixedClock{epoch}, nil)
	if err == nil {
		t.Fatal("newVerifier accepted a URL that cannot be parsed")
	}
}
