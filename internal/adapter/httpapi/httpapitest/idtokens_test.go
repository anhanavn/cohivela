package httpapitest_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

// tableInstant is the instant the table of ID tokens is built for in these
// tests; the tests that look at claims never verify a token, so it is only a
// fixed date (GO-TIME-01).
var tableInstant = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// tableWords is the eight words of 09 §9.3 a refused token carries, written
// here independently of the package's own constants.
func tableWords() []string {
	return []string{
		"malformed_id_token", "alg_not_allowed", "expired", "id_token_rejected",
		"azp_mismatch", "iat_invalid", "lifetime_too_long", "subject_invalid",
	}
}

// jsonValue is what v becomes in a token's payload once it is decoded.
func jsonValue(t testing.TB, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode %v: %v", v, err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

func TestIDTokenCasesHaveUniqueNames(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	cases := httpapitest.IDTokenCases(tableInstant, nil)
	if len(cases) == 0 {
		t.Fatal("the table has no case")
	}
	for _, c := range cases {
		if c.Name == "" {
			t.Errorf("a case has no name: %+v", c)
		}
		if seen[c.Name] {
			t.Errorf("the name %q is used twice", c.Name)
		}
		seen[c.Name] = true
	}
}

func TestIDTokenCasesUseTheWordsOfTheTableOnly(t *testing.T) {
	t.Parallel()
	words, cases := tableWords(), httpapitest.IDTokenCases(tableInstant, nil)
	used, accepted := map[string]bool{}, 0
	for _, c := range cases {
		if c.Want == "" {
			accepted++
			continue
		}
		used[c.Want] = true
		if !slices.Contains(words, c.Want) {
			t.Errorf("case %q has the word %q, which is not one of the eight of 09 §9.3", c.Name, c.Want)
		}
		if !c.AuthTime.IsZero() {
			t.Errorf("case %q is refused and has the auth_time %v, want none", c.Name, c.AuthTime)
		}
	}
	for _, w := range words {
		if !used[w] {
			t.Errorf("no case has the word %q", w)
		}
	}
	if accepted == 0 {
		t.Error("no case is accepted")
	}
}

func TestIDTokenCasesAcceptAnAuthTimeThatIsTheInstantUnlessTheyStateOne(t *testing.T) {
	t.Parallel()
	for _, c := range httpapitest.IDTokenCases(tableInstant, nil) {
		if c.Want != "" {
			continue
		}
		if _, own := c.Claims["auth_time"]; own {
			continue
		}
		if !c.AuthTime.Equal(tableInstant) || c.AuthTime.Location() != time.UTC {
			t.Errorf("case %q has the auth_time %v, want %v in UTC", c.Name, c.AuthTime, tableInstant)
		}
	}
}

func TestIDTokenCasesBuildEveryToken(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	extra := map[string]any{"nonce": "nonce-of-the-test"}
	base, cases := httpapitest.IDTokenCases(tableInstant, nil), httpapitest.IDTokenCases(tableInstant, extra)
	if len(base) != len(cases) {
		t.Fatalf("the table has %d cases with extra claims and %d without", len(cases), len(base))
	}
	var longestAccepted, shortestOver int
	for i, c := range cases {
		token := c.Token(t, iss)
		if c.Want == "" {
			longestAccepted = max(longestAccepted, len(token))
		} else if len(token) > 16*1024 && (shortestOver == 0 || len(token) < shortestOver) {
			shortestOver = len(token)
		}
		if c.Build != nil {
			continue
		}
		// A token made from claims carries the claims of its case, the claims
		// the case removes are absent, and the extra claims are in it.
		_, payload, _, _, err := parts(token)
		if err != nil {
			t.Errorf("case %q: the token %q cannot be read: %v", c.Name, token, err)
			continue
		}
		if payload["nonce"] != "nonce-of-the-test" {
			t.Errorf("case %q: nonce = %v, want the extra claim", c.Name, payload["nonce"])
		}
		for k, v := range base[i].Claims {
			got, present := payload[k]
			if v == nil {
				if present {
					t.Errorf("case %q: claim %q = %v, want it removed", c.Name, k, got)
				}
				continue
			}
			if !reflect.DeepEqual(got, jsonValue(t, v)) {
				t.Errorf("case %q: claim %q = %v, want %v", c.Name, k, got, v)
			}
		}
	}
	// The limit of 16 KiB: the longest accepted token has exactly that many
	// bytes and the shortest refused token over it has one more.
	if longestAccepted != 16*1024 || shortestOver != 16*1024+1 {
		t.Errorf("the longest accepted token has %d bytes and the shortest refused one over the limit %d, want %d and %d",
			longestAccepted, shortestOver, 16*1024, 16*1024+1)
	}
}

func TestIDTokenCasesAreRelativeToTheInstant(t *testing.T) {
	t.Parallel()
	const shift = time.Hour
	first, later := httpapitest.IDTokenCases(tableInstant, nil), httpapitest.IDTokenCases(tableInstant.Add(shift), nil)
	if len(first) != len(later) {
		t.Fatalf("the table has %d cases at one instant and %d at another", len(first), len(later))
	}
	moved := 0
	for i, c := range first {
		l := later[i]
		if c.Name != l.Name || c.Want != l.Want {
			t.Errorf("case %d is %q (%q) at one instant and %q (%q) at another", i, c.Name, c.Want, l.Name, l.Want)
		}
		for _, claim := range []string{"iat", "exp", "nbf"} {
			a, aok := c.Claims[claim].(int64)
			b, bok := l.Claims[claim].(int64)
			if !aok && !bok {
				continue
			}
			if !aok || !bok || b-a != int64(shift/time.Second) {
				t.Errorf("case %q: %s = %v and %v, want the second shifted by %v", c.Name, claim, c.Claims[claim], l.Claims[claim], shift)
				continue
			}
			moved++
		}
		if d := l.AuthTime.Sub(c.AuthTime); d != 0 && d != shift {
			t.Errorf("case %q: the auth_time moved by %v, want 0 or %v", c.Name, d, shift)
		}
	}
	if moved == 0 {
		t.Error("no claim of any case moves with the instant")
	}
}

func TestIDTokenCasesAddExtraClaimsWithoutOverridingTheirOwn(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	extra := map[string]any{"nonce": "n-1", "sub": "extra-subject"}
	base, cases := httpapitest.IDTokenCases(tableInstant, nil), httpapitest.IDTokenCases(tableInstant, extra)
	if extra["nonce"] != "n-1" || len(extra) != 2 {
		t.Fatalf("the caller's extra claims were changed: %v", extra)
	}
	buildCases, ownSub := 0, 0
	for i, c := range cases {
		// A case's own claim wins over the extra one, a removal included.
		wantSub, own := base[i].Claims["sub"]
		if !own {
			wantSub = "extra-subject"
		} else {
			ownSub++
		}
		if gotSub, present := c.Claims["sub"]; !present || !reflect.DeepEqual(gotSub, wantSub) {
			t.Errorf("case %q: sub = %v (present: %v), want %v", c.Name, gotSub, present, wantSub)
		}
		if c.Claims["nonce"] != "n-1" {
			t.Errorf("case %q: nonce = %v, want the extra claim", c.Name, c.Claims["nonce"])
		}
		if c.Build == nil {
			continue
		}
		// A Build gets the complete claims, extra claims included, and its own map.
		buildCases++
		var got map[string]any
		c.Build = func(_ testing.TB, _ *httpapitest.Issuer, claims map[string]any) string {
			got = maps.Clone(claims)
			return ""
		}
		c.Token(t, iss)
		if got["nonce"] != "n-1" || got["iss"] != iss.URL() || got["aud"] != iss.ClientID {
			t.Errorf("case %q: Build got the claims %v, want the extra and the issuer's own", c.Name, got)
		}
	}
	if buildCases == 0 || ownSub == 0 {
		t.Errorf("the table has %d cases with a Build and %d that set sub, want some of each", buildCases, ownSub)
	}
}

func TestIssuerRSAPublicKeyIsTheOneItsJWKSPublishesAndCountsNoHit(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	der, modulus := iss.RSAPublicKey()
	if iss.JWKSHits() != 0 {
		t.Errorf("JWKS hits = %d after RSAPublicKey, want 0: it makes no request", iss.JWKSHits())
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatalf("parse the DER encoding: %v", err)
	}
	pub, ok := parsed.(*rsa.PublicKey)
	if !ok {
		t.Fatalf("the DER encoding holds a %T, want an RSA public key", parsed)
	}
	checked := 0
	for _, k := range fetchJWKS(t, iss) {
		if k.Kty != "RSA" {
			continue
		}
		want, err := rsaKey(k)
		if err != nil {
			t.Fatal(err)
		}
		if pub.N.Cmp(want.N) != 0 || pub.E != want.E {
			t.Errorf("the key %s of the JWKS differs from RSAPublicKey", k.Kid)
		}
		raw, err := decodeSegment(k.N)
		if err != nil || !bytes.Equal(raw, modulus) {
			t.Errorf("the modulus of %s is %x (%v), want %x", k.Kid, raw, err, modulus)
		}
		checked++
	}
	if checked == 0 {
		t.Error("the JWKS has no RSA key")
	}
}

func TestIssuerHS256TokenIsAnHMACOverTheSegmentsUnderTheSecret(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	claims := iss.Claims(tableInstant, map[string]any{"sub": "subject-of-the-test"})
	token := iss.HS256Token(claims, []byte("secret-of-the-test"))
	header, payload, input, sig, err := parts(token)
	if err != nil {
		t.Fatalf("read the token: %v", err)
	}
	if header["alg"] != "HS256" {
		t.Errorf("alg = %v, want HS256", header["alg"])
	}
	if payload["sub"] != "subject-of-the-test" || payload["iss"] != iss.URL() {
		t.Errorf("payload = %v, want the claims given", payload)
	}
	mac := hmac.New(sha256.New, []byte("secret-of-the-test"))
	mac.Write([]byte(input))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		t.Error("the signature is not HMAC-SHA256 of header.payload under the secret")
	}
	if other := iss.HS256Token(claims, []byte("another-secret")); strings.HasSuffix(other, token[strings.LastIndex(token, ".")+1:]) {
		t.Error("two secrets gave the same signature")
	}
}
