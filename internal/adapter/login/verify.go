package login

// Steps 5 and 6 of the login (09 §9.6, Login): the ID token of the token answer
// is checked as the table of 09 §9.3 says, steps 1 to 12 in that order and with
// the same words, against the key set the login fetched itself.
//
// adapter/login does not import adapter/httpapi (08 §8.6), so these checks are
// written again here, and the table of ID tokens in adapter/httpapi/httpapitest
// runs against both verifiers so that they cannot drift apart unnoticed
// (TEST-E2E-11). Steps 1 to 4 and 7 to 12 are Cohivela's own code; steps 5 and
// 6 are go-oidc's, whose key set answers from the bytes the login fetched and
// never from the network.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/text"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Limits of an ID token (09 §9.3, Verification).
const (
	maxIDTokenBytes    = 16 << 10 // the whole compact token
	maxIDTokenIATSkew  = 60 * time.Second
	maxIDTokenLifetime = 24 * time.Hour
	// maxNumericDate is 9999-12-31T23:59:59Z in Unix seconds: a claim beyond it
	// is no date a provider issues, and the bound keeps the conversion to
	// time.Time exact.
	maxNumericDate = 253402300799
)

// The words of a refused ID token: the `failure_reason` words of 09 §9.3, which
// are also the `rule` of the error a login ends with.
const (
	wordMalformedIDToken = "malformed_id_token"
	wordAlgNotAllowed    = "alg_not_allowed"
	wordExpired          = "expired"
	wordIDTokenRejected  = "id_token_rejected"
	wordAZPMismatch      = "azp_mismatch"
	wordIATInvalid       = "iat_invalid"
	wordLifetimeTooLong  = "lifetime_too_long"
	wordSubjectInvalid   = "subject_invalid"
)

// idTokenError is the error of a refused ID token. It carries one fixed word
// and no cause: the text of a library error can repeat claim values and URLs,
// and the token is a credential (GO-SEC-01).
type idTokenError struct{ word string }

func (e *idTokenError) Error() string { return "id token refused: " + e.word }

func refuse(word string) error { return &idTokenError{word: word} }

// verifiedToken is what a verified ID token says. T11 and T12 compare these.
type verifiedToken struct {
	iss      string
	sub      string
	aud      []string
	azp      string    // "" when the token has none
	exp      time.Time // UTC
	iat      time.Time // UTC
	authTime time.Time // UTC; the zero time when the token has no auth_time
	nonce    string    // the nonce claim, read by its exact name
	hasNonce bool      // the nonce claim is there and is a string
}

// verifier verifies the ID tokens of one issuer for one client.
type verifier struct {
	issuer   string
	clientID string
	clock    clock.Clock
	algs     []string // the algorithms Cohivela accepts that the document lists
	oidc     *oidc.IDTokenVerifier
}

// newVerifier returns a verifier whose key set is keySet, the body of jwks_uri
// as the login fetched it: go-oidc's remote key set asks for it again after a
// failed signature, and gets these bytes, never the network. oidc.StaticKeySet
// is never used here: it ignores the key ID, so a token naming a key the issuer
// does not publish would pass.
//
// ctx configures go-oidc's requests, which only the answer below receives; its
// cancellation is ignored by the library.
func newVerifier(ctx context.Context, p provider, clientID string, clk clock.Clock, keySet []byte) (*verifier, error) {
	u, err := url.Parse(p.jwksURI)
	if err != nil {
		return nil, errBuildRequest
	}
	c := &http.Client{Transport: keySetAnswer{url: u.String(), body: keySet}}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, c), p.jwksURI)
	return &verifier{
		issuer: p.issuer, clientID: clientID, clock: clk, algs: p.algs,
		oidc: oidc.NewVerifier(p.issuer, keys, &oidc.Config{
			ClientID:             clientID,
			SupportedSigningAlgs: p.algs,
			Now:                  clk.Now,
		}),
	}, nil
}

// keySetAnswer is the transport go-oidc's key set uses: it answers a GET of
// the key set's URL with the bytes the login fetched, and refuses everything
// else, so no request of the verifier reaches the network.
type keySetAnswer struct {
	url  string
	body []byte
}

var errKeySetOnly = errors.New("only the key set the login fetched is answered")

func (k keySetAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close() // a RoundTripper closes the body on every path
	}
	if req.Method != http.MethodGet || req.URL == nil || req.URL.String() != k.url {
		return nil, errKeySetOnly
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          readerBody(k.body),
		ContentLength: int64(len(k.body)),
		Request:       req,
	}, nil
}

// verify checks raw as steps 1 to 12 of 09 §9.3 say. Every refusal is an
// *idTokenError with its word; an end of ctx is that context's error. The nonce
// is not checked here (a renewal has none to compare): Run does it after
// step 12.
func (v *verifier) verify(ctx context.Context, raw string) (verifiedToken, error) {
	alg, err := checkHeader(raw) // steps 1 to 3
	if err != nil {
		return verifiedToken{}, err
	}
	if !slices.Contains(v.algs, alg) { // step 4: the document may list fewer than Cohivela accepts
		return verifiedToken{}, refuse(wordAlgNotAllowed)
	}
	tok, err := v.oidc.Verify(ctx, raw) // steps 5 and 6
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return verifiedToken{}, fmt.Errorf("verify id token: %w", cerr)
		}
		if _, ok := errors.AsType[*oidc.TokenExpiredError](err); ok {
			return verifiedToken{}, refuse(wordExpired)
		}
		return verifiedToken{}, refuse(wordIDTokenRejected)
	}
	return v.checkClaims(tok, v.clock.Now())
}

// checkClaims makes steps 7 to 12: iss exactly equal (go-oidc also takes
// "accounts.google.com" for Google's issuer), exp strictly in the future, azp,
// iat, the lifetime, sub and auth_time. The claims it reads itself it reads by
// their exact names: encoding/json into a struct would match "AZP" or "Sub" too.
func (v *verifier) checkClaims(tok *oidc.IDToken, now time.Time) (verifiedToken, error) {
	var claims map[string]json.RawMessage
	if err := tok.Claims(&claims); err != nil {
		return verifiedToken{}, refuse(wordIDTokenRejected)
	}
	if tok.Issuer != v.issuer { // step 7
		return verifiedToken{}, refuse(wordIDTokenRejected)
	}
	if !tok.Expiry.After(now) { // go-oidc lets exp == now pass
		return verifiedToken{}, refuse(wordExpired)
	}
	azp, ok := authorizedParty(claims["azp"], len(tok.Audience), v.clientID) // step 8
	if !ok {
		return verifiedToken{}, refuse(wordAZPMismatch)
	}
	iat, ok := numericDate(claims["iat"]) // step 9
	if !ok || iat.After(now.Add(maxIDTokenIATSkew)) {
		return verifiedToken{}, refuse(wordIATInvalid)
	}
	if tok.Expiry.Sub(iat) > maxIDTokenLifetime { // step 10
		return verifiedToken{}, refuse(wordLifetimeTooLong)
	}
	var sub string // step 11
	if err := json.Unmarshal(claims["sub"], &sub); err != nil || text.Chars(sub, tenancy.MaxSubjectChars) != "" {
		return verifiedToken{}, refuse(wordSubjectInvalid)
	}
	out := verifiedToken{iss: v.issuer, sub: sub, aud: slices.Clone(tok.Audience), azp: azp, exp: tok.Expiry.UTC(), iat: iat}
	if raw, present := claims["auth_time"]; present { // step 12
		authTime, ok := numericDate(raw)
		if !ok { // a claim that is there but unusable: refuse, never treat as absent
			return verifiedToken{}, refuse(wordIDTokenRejected)
		}
		out.authTime = authTime
	}
	var nonce string
	if raw := claims["nonce"]; len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &nonce) == nil {
		out.nonce, out.hasNonce = nonce, true
	}
	return out, nil
}

// authorizedParty applies the azp rule of 09 §9.3: when the claim is present it
// is the client ID, and it is present whenever the audience has more than one
// value. It returns the azp, "" when there is none. An azp that is not a JSON
// string, or is null, is present and wrong.
func authorizedParty(azp json.RawMessage, audiences int, clientID string) (string, bool) {
	if azp == nil {
		return "", audiences <= 1
	}
	var s string
	if json.Unmarshal(azp, &s) != nil || s != clientID {
		return "", false
	}
	return s, true
}

// numericDate reads a JSON number of seconds since the epoch (RFC 7519 §2) as a
// UTC time, dropping the fraction. A missing claim, a string (which
// encoding/json would still read into a json.Number), null or a date outside
// 1970 to 9999 is not ok.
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

// checkHeader makes steps 1 to 3 of 09 §9.3. It checks that raw has the shape of
// a compact JWS (at most 16 KiB, exactly three base64url segments, a JOSE header
// that is a JSON object with a string alg), that the alg is one of RS256, PS256
// and ES256 (so none and the HMAC algorithms never reach go-oidc), and that
// the typ is not that of an OAuth access token (RFC 9068 §4). It returns the alg.
// The alphabet check also keeps a JSON serialization (which go-jose would parse)
// and whitespace (which it would strip) out.
func checkHeader(raw string) (string, error) {
	if len(raw) > maxIDTokenBytes || strings.Count(raw, ".") != 2 || !compactAlphabet(raw) {
		return "", refuse(wordMalformedIDToken)
	}
	segment, _, _ := strings.Cut(raw, ".")
	headerJSON, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return "", refuse(wordMalformedIDToken)
	}
	// A map, so that the members are "alg" and "typ" exactly, as go-jose reads
	// them, and not any spelling that encoding/json would match.
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return "", refuse(wordMalformedIDToken)
	}
	rawAlg, ok := header["alg"]
	var alg string
	if !ok || json.Unmarshal(rawAlg, &alg) != nil {
		return "", refuse(wordMalformedIDToken)
	}
	switch alg {
	case oidc.RS256, oidc.PS256, oidc.ES256:
	default:
		return "", refuse(wordAlgNotAllowed)
	}
	// The media type may be written with or without "application/", in any case
	// (RFC 7515 §4.1.9). A typ that is not a string is not an access token's.
	var typ string
	if json.Unmarshal(header["typ"], &typ) == nil {
		switch strings.ToLower(typ) {
		case "at+jwt", "application/at+jwt":
			return "", refuse(wordIDTokenRejected)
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

// readerBody is the body of a canned answer.
func readerBody(b []byte) io.ReadCloser { return io.NopCloser(bytes.NewReader(b)) }
