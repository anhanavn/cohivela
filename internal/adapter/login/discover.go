package login

// Step 1 of the login (09 §9.6, Login): the discovery document of the issuer,
// read once per login and checked as the design says. It is read with the
// request rules of 09 §9.3 (https, no redirect, 1 MiB, 10 seconds); its members
// are found by their exact names, as the server reads them, because decoding
// into a struct would take any spelling and let a second, differently cased
// member decide what the document says.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

const (
	discoveryPath = "/.well-known/openid-configuration"
	// maxEndpointChars is the longest endpoint URL the login prints or contacts.
	maxEndpointChars = 2048
	// challengeS256 is the PKCE method the login uses (RFC 7636).
	challengeS256 = "S256"
)

// authParams are the parameters the login puts in the authorization URL. The
// query of the authorization endpoint may not name one of them: the URL would
// repeat it, and 09 §9.6 allows nothing more than these eight.
var authParams = []string{
	"response_type", "client_id", "redirect_uri", "scope", "state", "nonce", "code_challenge", "code_challenge_method",
}

// provider is the part of a usable discovery document that the login needs.
type provider struct {
	issuer                string
	authorizationEndpoint string // printed for the person's browser, never contacted
	tokenEndpoint         string
	jwksURI               string
	revocationEndpoint    string // "" when the document names none
	algs                  []string
	// issParameter is authorization_response_iss_parameter_supported: the
	// answer of the provider must then carry iss (RFC 9207).
	issParameter bool
}

// issuerError is an `invalid` error about the discovery document: the issuer
// setting is the variable that has to change.
func issuerError(rule string, cause error) error {
	return errs.E(errs.Invalid, opRun, map[string]string{"variable": config.EnvOIDCIssuer, "rule": rule}, cause)
}

// unreachable is the error of a request that got no usable answer. A context
// that has ended is that context's error, so a Ctrl-C is never an unreachable
// issuer.
func unreachable(ctx context.Context) error {
	if err := ctxError(ctx, opRun); err != nil {
		return err
	}
	return ruleError(errs.Unavailable, opRun, RuleIssuerUnreachable, nil)
}

// fetch GETs rawURL and returns the body of a 200 answer. Every other outcome
// is an error that is never printed: it may repeat the URL.
func fetch(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errBuildRequest // dropped: a *url.Error repeats the URL
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errAnswerStatus
	}
	return io.ReadAll(resp.Body) // the egress has read it already
}

// discover fetches and checks the discovery document of issuer, and allows the
// hosts of its token endpoint and key set on e. The errors are those of the
// table of 09 §9.6, Login errors: `invalid` for a document that was fetched
// and cannot be used, `unavailable` for an issuer that could not be reached.
func discover(ctx context.Context, client *http.Client, e *egress, issuer string) (provider, error) {
	body, err := fetch(ctx, client, strings.TrimSuffix(issuer, "/")+discoveryPath)
	switch {
	case errors.Is(err, errAnswerTooLarge):
		return provider{}, issuerError(RuleBodyTooLarge, errAnswerTooLarge)
	case err != nil:
		return provider{}, unreachable(ctx)
	}
	doc, err := parseDocument(body)
	if err != nil {
		return provider{}, issuerError(RuleMalformedDocument, nil)
	}
	p, err := doc.provider(issuer)
	if err != nil {
		return provider{}, err
	}
	e.allow(p.tokenEndpoint)
	e.allow(p.jwksURI)
	return p, nil
}

// document is what the discovery document says, each member found by its exact
// name and read as the type the design gives it. A member that is absent is the
// zero value; one of another type makes the document malformed.
type document struct {
	issuer                string
	authorizationEndpoint string
	tokenEndpoint         string
	jwksURI               string
	revocationEndpoint    string
	hasRevocation         bool
	algs                  []string
	challengeMethods      []string
	hasChallengeMethods   bool
	issParameter          bool
}

func parseDocument(body []byte) (document, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil || members == nil {
		return document{}, errors.New("the document is not a JSON object")
	}
	var (
		doc document
		bad bool
	)
	str := func(name string, dst *string) bool {
		raw, ok := members[name]
		if ok && !jsonString(raw, dst) {
			bad = true
		}
		return ok
	}
	list := func(name string, dst *[]string) bool {
		raw, ok := members[name]
		if ok && !jsonStrings(raw, dst) {
			bad = true
		}
		return ok
	}
	str("issuer", &doc.issuer)
	str("authorization_endpoint", &doc.authorizationEndpoint)
	str("token_endpoint", &doc.tokenEndpoint)
	str("jwks_uri", &doc.jwksURI)
	doc.hasRevocation = str("revocation_endpoint", &doc.revocationEndpoint)
	list("id_token_signing_alg_values_supported", &doc.algs)
	doc.hasChallengeMethods = list("code_challenge_methods_supported", &doc.challengeMethods)
	if raw, ok := members["authorization_response_iss_parameter_supported"]; ok {
		// A value that is not a boolean is refused, never read as false: that
		// would turn the check of iss off.
		switch string(raw) {
		case "true":
			doc.issParameter = true
		case "false":
		default:
			bad = true
		}
	}
	if bad {
		return document{}, errors.New("a member of the document has the wrong type")
	}
	return doc, nil
}

// jsonString reads raw as a JSON string. null is not one.
func jsonString(raw json.RawMessage, dst *string) bool {
	return len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, dst) == nil
}

// jsonStrings reads raw as a JSON array of strings. null is not one.
func jsonStrings(raw json.RawMessage, dst *[]string) bool {
	return len(raw) > 0 && raw[0] == '[' && json.Unmarshal(raw, dst) == nil
}

// provider applies the checks of step 1, in the order of the design: the
// issuer, the algorithms, the endpoints, then the PKCE method.
func (d document) provider(issuer string) (provider, error) {
	if d.issuer != issuer {
		return provider{}, issuerError(RuleIssuerMismatch, nil)
	}
	var algs []string
	for _, alg := range []string{oidc.RS256, oidc.PS256, oidc.ES256} {
		if slices.Contains(d.algs, alg) {
			algs = append(algs, alg)
		}
	}
	if len(algs) == 0 {
		return provider{}, issuerError(RuleNoAllowedAlgorithm, nil)
	}
	endpoints := []string{d.authorizationEndpoint, d.tokenEndpoint, d.jwksURI}
	if d.hasRevocation {
		endpoints = append(endpoints, d.revocationEndpoint)
	}
	for _, raw := range endpoints {
		if _, ok := httpsEndpoint(raw); !ok {
			return provider{}, issuerError(RuleEndpointInvalid, nil)
		}
	}
	if !authorizationQueryIsFree(d.authorizationEndpoint) {
		return provider{}, issuerError(RuleEndpointInvalid, nil)
	}
	if d.hasChallengeMethods && !slices.Contains(d.challengeMethods, challengeS256) {
		return provider{}, issuerError(RuleS256Unsupported, nil)
	}
	return provider{
		issuer:                d.issuer,
		authorizationEndpoint: d.authorizationEndpoint,
		tokenEndpoint:         d.tokenEndpoint,
		jwksURI:               d.jwksURI,
		revocationEndpoint:    d.revocationEndpoint,
		algs:                  algs,
		issParameter:          d.issParameter,
	}, nil
}

// httpsEndpoint reports whether raw is an https URL of at most 2,048 printable
// ASCII characters with a host, without user information or fragment (09 §9.6,
// Login, step 1).
func httpsEndpoint(raw string) (*url.URL, bool) {
	if !visible(raw, maxEndpointChars) {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.Hostname() == "" || u.User != nil ||
		strings.Contains(raw, "#") { // an empty fragment parses as none
		return nil, false
	}
	return u, true
}

// authorizationQueryIsFree reports whether the query of the authorization
// endpoint, which the login keeps, can be read and names none of the
// parameters the login adds.
func authorizationQueryIsFree(endpoint string) bool {
	return !authorizationQueryNames(endpoint, authParams)
}

// authorizationQueryNames reports whether the query of the authorization
// endpoint cannot be read or names one of names.
func authorizationQueryNames(endpoint string, names []string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return true
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(names, q.Has)
}
