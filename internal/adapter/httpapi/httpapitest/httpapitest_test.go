package httpapitest_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
)

const callTimeout = 5 * time.Second

// fetch sends one request through rt with a deadline and returns the status,
// the headers and the body.
func fetch(t testing.TB, rt http.RoundTripper, method, url string) (int, http.Header, []byte) {
	t.Helper()
	status, header, body, err := tryFetch(rt, method, url)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, header, body
}

func tryFetch(rt http.RoundTripper, method, url string) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := (&http.Client{Transport: rt, Timeout: callTimeout}).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body, err
}

// jwk is how this test reads a key of the served JWKS, written independently
// of the package's own encoding.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func fetchJWKS(t testing.TB, iss *httpapitest.Issuer) []jwk {
	t.Helper()
	status, _, body := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.JWKSPath)
	if status != http.StatusOK {
		t.Fatalf("JWKS status = %d, want 200", status)
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode JWKS: %v", err)
	}
	return doc.Keys
}

func fetchDiscovery(t testing.TB, iss *httpapitest.Issuer) map[string]any {
	t.Helper()
	status, header, body := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.DiscoveryPath)
	if status != http.StatusOK {
		t.Fatalf("discovery status = %d, want 200", status)
	}
	if ct := header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("discovery Content-Type = %q, want application/json", ct)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode discovery: %v", err)
	}
	return doc
}

func decodeSegment(seg string) ([]byte, error) {
	if strings.ContainsAny(seg, "=+/") {
		return nil, fmt.Errorf("segment %q is not base64url without padding", seg)
	}
	return base64.RawURLEncoding.DecodeString(seg)
}

// parts splits a compact JWS and decodes its header and payload.
func parts(token string) (header, payload map[string]any, signingInput string, sig []byte, err error) {
	segs := strings.Split(token, ".")
	if len(segs) != 3 {
		return nil, nil, "", nil, fmt.Errorf("token has %d segments, want 3", len(segs))
	}
	for i, dst := range []*map[string]any{&header, &payload} {
		raw, err := decodeSegment(segs[i])
		if err != nil {
			return nil, nil, "", nil, err
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return nil, nil, "", nil, err
		}
	}
	if sig, err = decodeSegment(segs[2]); err != nil {
		return nil, nil, "", nil, err
	}
	return header, payload, segs[0] + "." + segs[1], sig, nil
}

// verify checks token against keys the way a verifier does, with the standard
// library only: find the key by kid, require the key's alg to match the
// header's, rebuild the public key and verify the signature over
// header.payload.
func verify(keys []jwk, token string) error {
	header, _, input, sig, err := parts(token)
	if err != nil {
		return err
	}
	kid, _ := header["kid"].(string)
	alg, _ := header["alg"].(string)
	i := slices.IndexFunc(keys, func(k jwk) bool { return k.Kid == kid })
	if i < 0 {
		return fmt.Errorf("no key with kid %q", kid)
	}
	k := keys[i]
	if k.Alg != alg {
		return fmt.Errorf("key alg %q, token alg %q", k.Alg, alg)
	}
	digest := sha256.Sum256([]byte(input))
	switch alg {
	case "RS256", "PS256":
		pub, err := rsaKey(k)
		if err != nil {
			return err
		}
		if alg == "RS256" {
			return rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig)
		}
		return rsa.VerifyPSS(pub, crypto.SHA256, digest[:], sig, &rsa.PSSOptions{SaltLength: sha256.Size})
	case "ES256":
		pub, err := ecKey(k)
		if err != nil {
			return err
		}
		if len(sig) != 64 {
			return fmt.Errorf("ES256 signature is %d bytes, want 64", len(sig))
		}
		if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			return errors.New("ES256 signature does not verify")
		}
		return nil
	}
	return fmt.Errorf("unsupported alg %q", alg)
}

func rsaKey(k jwk) (*rsa.PublicKey, error) {
	if k.Kty != "RSA" {
		return nil, fmt.Errorf("kty %q, want RSA", k.Kty)
	}
	n, err := decodeSegment(k.N)
	if err != nil {
		return nil, err
	}
	e, err := decodeSegment(k.E)
	if err != nil {
		return nil, err
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}

func ecKey(k jwk) (*ecdsa.PublicKey, error) {
	if k.Kty != "EC" || k.Crv != "P-256" {
		return nil, fmt.Errorf("kty %q crv %q, want EC P-256", k.Kty, k.Crv)
	}
	x, err := decodeSegment(k.X)
	if err != nil {
		return nil, err
	}
	y, err := decodeSegment(k.Y)
	if err != nil {
		return nil, err
	}
	if len(x) != 32 || len(y) != 32 {
		return nil, fmt.Errorf("coordinates are %d and %d bytes, want 32", len(x), len(y))
	}
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
}

func kids(keys []jwk) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Kid
	}
	return out
}

var algs = []string{httpapitest.RS256, httpapitest.PS256, httpapitest.ES256}

var now = time.Date(2026, 11, 17, 9, 30, 0, 0, time.UTC)

func TestIssuerServesTheDiscoveryDocument(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	if !strings.HasPrefix(iss.URL(), "https://127.0.0.1:") {
		t.Errorf("URL = %q, want https://127.0.0.1:<port>", iss.URL())
	}
	doc := fetchDiscovery(t, iss)
	if got := doc["issuer"]; got != iss.URL() {
		t.Errorf("issuer = %v, want %q", got, iss.URL())
	}
	if got, want := doc["jwks_uri"], iss.URL()+"/jwks"; got != want {
		t.Errorf("jwks_uri = %v, want %q", got, want)
	}
	if got, want := fmt.Sprint(doc["id_token_signing_alg_values_supported"]), "[RS256 PS256 ES256]"; got != want {
		t.Errorf("id_token_signing_alg_values_supported = %s, want %s", got, want)
	}
	if iss.DiscoveryHits() != 1 || iss.JWKSHits() != 0 {
		t.Errorf("hits = discovery %d, jwks %d, want 1 and 0", iss.DiscoveryHits(), iss.JWKSHits())
	}
}

func TestIssuerSetDiscoveryChangesTheDocumentUntilReset(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	iss.SetDiscovery(func(doc map[string]any) {
		doc["issuer"] = "https://other.example"
		delete(doc, "jwks_uri")
		doc["id_token_signing_alg_values_supported"] = []string{"HS256"}
		doc["extra"] = true
	})
	doc := fetchDiscovery(t, iss)
	if doc["issuer"] != "https://other.example" || doc["extra"] != true {
		t.Errorf("document = %v, want the changed issuer and the extra field", doc)
	}
	if _, ok := doc["jwks_uri"]; ok {
		t.Errorf("jwks_uri is still present in %v", doc)
	}
	if got := fmt.Sprint(doc["id_token_signing_alg_values_supported"]); got != "[HS256]" {
		t.Errorf("algorithms = %s, want [HS256]", got)
	}
	iss.SetDiscovery(nil)
	if doc := fetchDiscovery(t, iss); doc["issuer"] != iss.URL() {
		t.Errorf("after SetDiscovery(nil) issuer = %v, want %q", doc["issuer"], iss.URL())
	}
}

func TestIssuerServesTheJWKS(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	keys := fetchJWKS(t, iss)
	if len(keys) != 3 {
		t.Fatalf("JWKS has %d keys, want 3", len(keys))
	}
	if got := kids(keys); got[0] == got[1] || got[0] == got[2] || got[1] == got[2] {
		t.Errorf("kids %v are not distinct", got)
	}
	for i, alg := range algs {
		k := keys[i]
		if k.Alg != alg || k.Use != "sig" || k.Kid == "" || k.Kid != iss.KeyID(alg) {
			t.Errorf("key %d = %+v, want alg %s, use sig and kid %q", i, k, alg, iss.KeyID(alg))
		}
	}
	rs, err := rsaKey(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	if rs.N.BitLen() != 2048 || rs.E != 65537 || keys[0].E != "AQAB" {
		t.Errorf("RSA key has %d bits and exponent %d (%q), want 2048 and 65537 (AQAB)", rs.N.BitLen(), rs.E, keys[0].E)
	}
	if keys[0].N != keys[1].N {
		t.Error("the RS256 and PS256 keys differ; they share one RSA key")
	}
	if _, err := ecKey(keys[2]); err != nil {
		t.Errorf("EC key: %v", err)
	}
}

func TestIssuerJWKSHoldsPublicKeysOnly(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	_, _, body := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.JWKSPath)
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	// Members of a private or symmetric JWK (RFC 7518 §6.2.2, §6.3.2, §6.4).
	for _, k := range doc.Keys {
		for _, private := range []string{"d", "p", "q", "dp", "dq", "qi", "oth", "k"} {
			if _, ok := k[private]; ok {
				t.Errorf("key %v has the private member %q", k["kid"], private)
			}
		}
	}
}

func TestIssuerTokensVerifyAgainstTheServedJWKS(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	keys := fetchJWKS(t, iss)
	for _, alg := range algs {
		t.Run(alg, func(t *testing.T) {
			t.Parallel()
			claims := iss.Claims(now, map[string]any{"nonce": "n-0S6_WzA2Mj"})
			token := iss.Mint(claims, httpapitest.WithAlg(alg))
			if err := verify(keys, token); err != nil {
				t.Fatalf("verify %s token: %v", alg, err)
			}
			header, payload, _, sig, err := parts(token)
			if err != nil {
				t.Fatal(err)
			}
			if header["alg"] != alg || header["typ"] != "JWT" || header["kid"] != iss.KeyID(alg) {
				t.Errorf("header = %v, want alg %s, typ JWT, kid %q", header, alg, iss.KeyID(alg))
			}
			if payload["iss"] != iss.URL() || payload["nonce"] != "n-0S6_WzA2Mj" {
				t.Errorf("payload = %v, want the claims given", payload)
			}
			if alg == httpapitest.ES256 && len(sig) != 64 {
				t.Errorf("ES256 signature is %d bytes, want 64 (r||s)", len(sig))
			}

			// A changed payload must fail, or verify proves nothing.
			segs := strings.Split(token, ".")
			segs[1] = base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"someone-else"}`))
			if err := verify(keys, strings.Join(segs, ".")); err == nil {
				t.Error("a token with a changed payload verified")
			}
		})
	}
}

func TestIssuerMintsRS256ByDefault(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	header, _, _, _, err := parts(iss.Mint(nil))
	if err != nil {
		t.Fatal(err)
	}
	if header["alg"] != "RS256" || header["kid"] != iss.KeyID(httpapitest.RS256) {
		t.Errorf("header = %v, want RS256 and its kid", header)
	}
}

func TestIssuerMintOptionsBreakTokensOnPurpose(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	keys := fetchJWKS(t, iss)
	claims := iss.Claims(now, nil)
	const garbage = "garbage-signature"
	tests := []struct {
		name       string
		token      string
		wantHeader map[string]any // fields that must be present with these values
		wantAbsent []string       // header fields that must be absent
		wantSig    func([]byte) bool
	}{
		{
			name:       "unknown kid is not in the JWKS",
			token:      iss.Mint(claims, httpapitest.WithKID("unknown-key")),
			wantHeader: map[string]any{"kid": "unknown-key", "alg": "RS256"},
		},
		{
			name:       "missing kid is a header without kid",
			token:      iss.Mint(claims, httpapitest.WithHeader("kid", nil)),
			wantAbsent: []string{"kid"},
		},
		{
			name:       "unlisted RS256 key under the listed kid",
			token:      iss.Mint(claims, httpapitest.WithUnlistedKey()),
			wantHeader: map[string]any{"kid": iss.KeyID(httpapitest.RS256)},
		},
		{
			name:       "unlisted PS256 key under the listed kid",
			token:      iss.Mint(claims, httpapitest.WithAlg(httpapitest.PS256), httpapitest.WithUnlistedKey()),
			wantHeader: map[string]any{"kid": iss.KeyID(httpapitest.PS256)},
		},
		{
			name:       "unlisted ES256 key under the listed kid",
			token:      iss.Mint(claims, httpapitest.WithAlg(httpapitest.ES256), httpapitest.WithUnlistedKey()),
			wantHeader: map[string]any{"kid": iss.KeyID(httpapitest.ES256)},
		},
		{
			name:       "alg none with an empty signature",
			token:      iss.Mint(claims, httpapitest.WithHeader("alg", "none"), httpapitest.WithSignature(nil)),
			wantHeader: map[string]any{"alg": "none"},
			wantSig:    func(sig []byte) bool { return len(sig) == 0 },
		},
		{
			name:       "alg HS256 with a garbage signature",
			token:      iss.Mint(claims, httpapitest.WithHeader("alg", "HS256"), httpapitest.WithSignature([]byte(garbage))),
			wantHeader: map[string]any{"alg": "HS256"},
			wantSig:    func(sig []byte) bool { return string(sig) == garbage },
		},
		{
			name:       "header alg that differs from the key",
			token:      iss.Mint(claims, httpapitest.WithHeader("alg", "PS256")),
			wantHeader: map[string]any{"alg": "PS256", "kid": iss.KeyID(httpapitest.RS256)},
		},
		{
			name:       "garbage signature on an otherwise valid token",
			token:      iss.Mint(claims, httpapitest.WithSignature([]byte(garbage))),
			wantHeader: map[string]any{"alg": "RS256"},
			wantSig:    func(sig []byte) bool { return string(sig) == garbage },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := verify(keys, tt.token); err == nil {
				t.Error("the broken token verified")
			}
			header, _, _, sig, err := parts(tt.token)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range tt.wantHeader {
				if header[name] != want {
					t.Errorf("header %s = %v, want %v", name, header[name], want)
				}
			}
			for _, name := range tt.wantAbsent {
				if _, ok := header[name]; ok {
					t.Errorf("header has %s, want it absent", name)
				}
			}
			if tt.wantSig != nil && !tt.wantSig(sig) {
				t.Errorf("signature = %q, not the one the option set", sig)
			}
		})
	}
}

func TestIssuerMintWithHeaderAddsAFieldAndStaysValid(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	token := iss.Mint(iss.Claims(now, nil), httpapitest.WithHeader("x-test", "canary"), httpapitest.WithHeader("typ", "at+jwt"))
	if err := verify(fetchJWKS(t, iss), token); err != nil {
		t.Errorf("token with extra header fields: %v", err)
	}
	header, _, _, _, err := parts(token)
	if err != nil {
		t.Fatal(err)
	}
	if header["x-test"] != "canary" || header["typ"] != "at+jwt" || header["alg"] != "RS256" {
		t.Errorf("header = %v, want x-test and typ set and alg RS256 kept", header)
	}
}

func TestIssuerSignsRS256AndPS256InTheirOwnForms(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	keys := fetchJWKS(t, iss)
	claims := iss.Claims(now, nil)
	// verify checks PSS with a salt as long as the hash, so the PS256 token
	// fails if it was signed with another salt length.
	if err := verify(keys, iss.Mint(claims, httpapitest.WithAlg(httpapitest.PS256))); err != nil {
		t.Errorf("PS256 token: %v", err)
	}
	// The same key, kid and header alg, signed in the other form, must fail:
	// the two forms are not interchangeable.
	pkcs1AsPSS := iss.Mint(claims, httpapitest.WithAlg(httpapitest.RS256),
		httpapitest.WithKID(iss.KeyID(httpapitest.PS256)), httpapitest.WithHeader("alg", "PS256"))
	if err := verify(keys, pkcs1AsPSS); err == nil {
		t.Error("a PKCS#1 v1.5 signature verified as PS256")
	}
	pssAsPKCS1 := iss.Mint(claims, httpapitest.WithAlg(httpapitest.PS256),
		httpapitest.WithKID(iss.KeyID(httpapitest.RS256)), httpapitest.WithHeader("alg", "RS256"))
	if err := verify(keys, pssAsPKCS1); err == nil {
		t.Error("a PSS signature verified as RS256")
	}
}

func TestIssuerClaimsFillsDefaultsFromTheGivenTime(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	if iss.ClientID != "cohivela-test" {
		t.Errorf("ClientID = %q, want cohivela-test", iss.ClientID)
	}
	got := iss.Claims(now, nil)
	want := map[string]any{
		"iss": iss.URL(), "aud": "cohivela-test", "sub": "test-subject",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "auth_time": now.Unix(),
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Claims = %v, want %v", got, want)
	}

	iss.ClientID = "another-client"
	got = iss.Claims(now.Add(time.Minute), map[string]any{
		"sub": "person-2", "aud": []string{"a", "b"}, "iat": nil, "azp": "another-client",
	})
	if got["sub"] != "person-2" || got["aud"].([]string)[1] != "b" || got["azp"] != "another-client" {
		t.Errorf("overrides not applied: %v", got)
	}
	if _, ok := got["iat"]; ok {
		t.Errorf("a nil override left iat in %v", got)
	}
	if got["exp"] != now.Add(time.Minute+time.Hour).Unix() || got["auth_time"] != now.Add(time.Minute).Unix() {
		t.Errorf("times do not follow the given now: %v", got)
	}
	if got := iss.Claims(now, nil)["aud"]; got != "another-client" {
		t.Errorf("aud = %v, want the changed ClientID", got)
	}
}

func TestIssuerCountsHitsPerPath(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	if iss.DiscoveryHits() != 0 || iss.JWKSHits() != 0 {
		t.Fatalf("a new issuer counts %d and %d hits, want 0 and 0", iss.DiscoveryHits(), iss.JWKSHits())
	}
	fetchDiscovery(t, iss)
	fetchDiscovery(t, iss)
	fetchJWKS(t, iss)
	fetchJWKS(t, iss)
	fetchJWKS(t, iss)
	if iss.DiscoveryHits() != 2 || iss.JWKSHits() != 3 {
		t.Errorf("hits = discovery %d, jwks %d, want 2 and 3", iss.DiscoveryHits(), iss.JWKSHits())
	}
}

func TestIssuerCountsHitsFromConcurrentCallers(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	const callers, perCaller = 8, 5
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			for range perCaller {
				if _, _, _, err := tryFetch(iss.Transport(), http.MethodGet, iss.URL()+httpapitest.JWKSPath); err != nil {
					t.Errorf("fetch JWKS: %v", err)
				}
				if _, _, _, err := tryFetch(iss.Transport(), http.MethodGet, iss.URL()+httpapitest.DiscoveryPath); err != nil {
					t.Errorf("fetch discovery: %v", err)
				}
			}
		})
	}
	wg.Wait()
	if iss.JWKSHits() != callers*perCaller || iss.DiscoveryHits() != callers*perCaller {
		t.Errorf("hits = jwks %d, discovery %d, want %d each", iss.JWKSHits(), iss.DiscoveryHits(), callers*perCaller)
	}
}

func TestIssuerRotateReplacesTheKeys(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	before := fetchJWKS(t, iss)
	oldTokens := make(map[string]string)
	for _, alg := range algs {
		oldTokens[alg] = iss.Mint(iss.Claims(now, nil), httpapitest.WithAlg(alg))
		if err := verify(before, oldTokens[alg]); err != nil {
			t.Fatalf("%s token before Rotate: %v", alg, err)
		}
	}

	iss.Rotate()
	after := fetchJWKS(t, iss)
	if len(after) != 3 {
		t.Fatalf("JWKS has %d keys after Rotate, want 3", len(after))
	}
	for i, alg := range algs {
		if after[i].Kid == before[i].Kid || iss.KeyID(alg) != after[i].Kid {
			t.Errorf("%s kid = %q after Rotate (was %q, KeyID %q), want a new one", alg, after[i].Kid, before[i].Kid, iss.KeyID(alg))
		}
		if after[i].N == before[i].N && after[i].X == before[i].X {
			t.Errorf("%s key material did not change", alg)
		}
		if err := verify(after, oldTokens[alg]); err == nil {
			t.Errorf("%s token from before Rotate verifies against the new JWKS", alg)
		}
		fresh := iss.Mint(iss.Claims(now, nil), httpapitest.WithAlg(alg))
		if err := verify(after, fresh); err != nil {
			t.Errorf("%s token after Rotate: %v", alg, err)
		}
		if err := verify(before, fresh); err == nil {
			t.Errorf("%s token after Rotate verifies against the old JWKS", alg)
		}
	}
}

func TestIssuerOverrideReplacesAHandlerAndStillCounts(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	iss.Override(httpapitest.JWKSPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	if status, _, _ := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.JWKSPath); status != http.StatusServiceUnavailable {
		t.Errorf("overridden JWKS status = %d, want 503", status)
	}
	if status, _, _ := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+httpapitest.DiscoveryPath); status != http.StatusOK {
		t.Errorf("discovery status = %d, want 200: only the JWKS was overridden", status)
	}
	if iss.JWKSHits() != 1 {
		t.Errorf("JWKSHits = %d, want 1 for an overridden path", iss.JWKSHits())
	}
	iss.Override(httpapitest.JWKSPath, nil)
	if keys := fetchJWKS(t, iss); len(keys) != 3 {
		t.Errorf("after Override(nil) the JWKS has %d keys, want 3", len(keys))
	}
}

func TestIssuerAnswersOnlyGETOnItsTwoPaths(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	for _, path := range []string{httpapitest.DiscoveryPath, httpapitest.JWKSPath} {
		status, header, _ := fetch(t, iss.Transport(), http.MethodPost, iss.URL()+path)
		if status != http.StatusMethodNotAllowed || header.Get("Allow") != http.MethodGet {
			t.Errorf("POST %s = %d (Allow %q), want 405 (GET)", path, status, header.Get("Allow"))
		}
	}
	if iss.DiscoveryHits() != 1 || iss.JWKSHits() != 1 {
		t.Errorf("hits = discovery %d, jwks %d, want 1 and 1: a refused method still arrived", iss.DiscoveryHits(), iss.JWKSHits())
	}
	if status, _, _ := fetch(t, iss.Transport(), http.MethodGet, iss.URL()+"/other"); status != http.StatusNotFound {
		t.Errorf("GET /other = %d, want 404", status)
	}
}

func TestIssuerCertificateIsTrustedOnlyThroughItsTransport(t *testing.T) {
	t.Parallel()
	iss := httpapitest.NewIssuer(t)
	if _, _, _, err := tryFetch(iss.Transport(), http.MethodGet, iss.URL()+httpapitest.JWKSPath); err != nil {
		t.Errorf("through Transport: %v", err)
	}
	hits := iss.JWKSHits()
	// The default transport trusts the system roots, which do not include the
	// test certificate, so the handshake must fail before a request is sent.
	if _, _, _, err := tryFetch(http.DefaultTransport, http.MethodGet, iss.URL()+httpapitest.JWKSPath); err == nil {
		t.Error("the default transport trusted the fake issuer's certificate")
	}
	if iss.JWKSHits() != hits {
		t.Errorf("JWKSHits = %d, want %d: a failed handshake sends no request", iss.JWKSHits(), hits)
	}
}

func TestIssuerKeysAreNotSharedBetweenIssuers(t *testing.T) {
	t.Parallel()
	a, b := httpapitest.NewIssuer(t), httpapitest.NewIssuer(t)
	token := a.Mint(a.Claims(now, nil))
	if err := verify(fetchJWKS(t, b), token); err == nil {
		t.Errorf("a token of one issuer verified against another's JWKS (kids %v and %v)", a.KeyID(httpapitest.RS256), b.KeyID(httpapitest.RS256))
	}
	if fetchJWKS(t, a)[0].N == fetchJWKS(t, b)[0].N {
		t.Error("two issuers share an RSA key")
	}
}
