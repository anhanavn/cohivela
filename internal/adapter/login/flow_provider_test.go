package login

// The login against a provider that misbehaves: a discovery document that
// cannot be used, a token endpoint or a key set that gives no usable answer, an
// ID token that is refused. Every refusal ends the login with a fixed word, with
// nothing stored and none of the provider's text repeated.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// attempt plays a whole login against a provider that lets it get as far as
// the browser: the URL is printed, requested at the issuer, and the callback is
// called. It returns the outcome and the callback URL, which is never nil: a
// login that ends before it prints a URL fails the test here, saying how it
// ended, so that no test goes on with a URL it does not have. A test of a login
// that must end before the URL uses endsBeforeTheURL.
func (f *fixture) attempt() (outcome, *url.URL) {
	f.t.Helper()
	ctx := boundedContext(f.t)
	ch := f.start(ctx)
	select {
	case o := <-ch:
		f.t.Fatalf("the login ended before the browser answered it: %v", o.err)
	case <-f.prompt.ready:
	case <-ctx.Done():
		f.t.Fatal("the login neither printed a URL nor ended")
	}
	cb := f.browse(ctx, nil)
	f.call(ctx, http.MethodGet, cb, "")
	return f.wait(ch), cb
}

// endsBeforeTheURL runs a login that must end without printing a URL, because
// the discovery document cannot be used or the issuer cannot be reached, and
// returns how it ended. A login that prints a URL waits for a browser that
// nobody plays and ends with the context, which the prompt then shows.
func (f *fixture) endsBeforeTheURL() outcome {
	f.t.Helper()
	o := f.wait(f.start(boundedContext(f.t)))
	if shown := f.prompt.String(); shown != "" {
		f.t.Errorf("the login printed %d bytes, want nothing: it must end before the URL", len(shown))
	}
	return o
}

// requireNothingStored checks that a refused login stored nothing.
func requireNothingStored(t testing.TB, f *fixture) {
	t.Helper()
	if n := len(f.store.logins()); n != 0 {
		t.Errorf("the store was given %d logins, want none for a login that was refused", n)
	}
}

func discoveryEdit(f func(doc map[string]any)) func(*fixture) {
	return func(fx *fixture) { fx.iss.SetDiscovery(f) }
}

func TestRunRefusesADiscoveryDocumentItCannotUse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		edit func(f *fixture)
		rule string
	}{
		{"another issuer", discoveryEdit(func(d map[string]any) { d["issuer"] = "https://other.example" }), RuleIssuerMismatch},
		{"an issuer in upper case", func(f *fixture) {
			f.iss.SetDiscovery(func(d map[string]any) { d["issuer"] = strings.ToUpper(f.iss.URL()) })
		}, RuleIssuerMismatch},
		{"an issuer with a final slash", func(f *fixture) {
			f.iss.SetDiscovery(func(d map[string]any) { d["issuer"] = f.iss.URL() + "/" })
		}, RuleIssuerMismatch},
		{"no issuer", discoveryEdit(func(d map[string]any) { delete(d, "issuer") }), RuleIssuerMismatch},
		{"an issuer spelled Issuer", func(f *fixture) {
			f.iss.SetDiscovery(func(d map[string]any) { delete(d, "issuer"); d["Issuer"] = f.iss.URL() })
		}, RuleIssuerMismatch},
		{"an issuer that is a number", discoveryEdit(func(d map[string]any) { d["issuer"] = 7 }), RuleMalformedDocument},
		{"no algorithms listed", discoveryEdit(func(d map[string]any) { delete(d, "id_token_signing_alg_values_supported") }), RuleNoAllowedAlgorithm},
		{"an empty list of algorithms", discoveryEdit(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []string{} }), RuleNoAllowedAlgorithm},
		{"only algorithms Cohivela does not accept", discoveryEdit(func(d map[string]any) {
			d["id_token_signing_alg_values_supported"] = []string{"none", "HS256", "RS384", "ES384", "EdDSA", "rs256"}
		}), RuleNoAllowedAlgorithm},
		{"the algorithms under another spelling", discoveryEdit(func(d map[string]any) {
			d["ID_TOKEN_SIGNING_ALG_VALUES_SUPPORTED"] = d["id_token_signing_alg_values_supported"]
			delete(d, "id_token_signing_alg_values_supported")
		}), RuleNoAllowedAlgorithm},
		{"algorithms that are a string", discoveryEdit(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = "RS256" }), RuleMalformedDocument},
		{"algorithms with a number among them", discoveryEdit(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []any{"RS256", 256} }), RuleMalformedDocument},
		{"a null list of algorithms", discoveryEdit(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = nil }), RuleMalformedDocument},
		{"a token endpoint that is a number", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = 7 }), RuleMalformedDocument},
		{"a key set that is null", discoveryEdit(func(d map[string]any) { d["jwks_uri"] = nil }), RuleMalformedDocument},
		{"an authorization endpoint that is an object", discoveryEdit(func(d map[string]any) { d["authorization_endpoint"] = map[string]any{} }), RuleMalformedDocument},
		{"a revocation endpoint that is a number", discoveryEdit(func(d map[string]any) { d["revocation_endpoint"] = 7 }), RuleMalformedDocument},
		{"challenge methods that are a string", discoveryEdit(func(d map[string]any) { d["code_challenge_methods_supported"] = "S256" }), RuleMalformedDocument},
		{"an iss flag that is a string", discoveryEdit(func(d map[string]any) { d["authorization_response_iss_parameter_supported"] = "true" }), RuleMalformedDocument},
		{"an iss flag that is a number", discoveryEdit(func(d map[string]any) { d["authorization_response_iss_parameter_supported"] = 1 }), RuleMalformedDocument},
		{"an iss flag that is null", discoveryEdit(func(d map[string]any) { d["authorization_response_iss_parameter_supported"] = nil }), RuleMalformedDocument},
		{"no token endpoint", discoveryEdit(func(d map[string]any) { delete(d, "token_endpoint") }), RuleEndpointInvalid},
		{"a token endpoint spelled Token_Endpoint", discoveryEdit(func(d map[string]any) { d["Token_Endpoint"] = d["token_endpoint"]; delete(d, "token_endpoint") }), RuleEndpointInvalid},
		{"no key set", discoveryEdit(func(d map[string]any) { delete(d, "jwks_uri") }), RuleEndpointInvalid},
		{"no authorization endpoint", discoveryEdit(func(d map[string]any) { delete(d, "authorization_endpoint") }), RuleEndpointInvalid},
		{"an http authorization endpoint", discoveryEdit(httpapitest.HTTPEndpoint("authorization_endpoint")), RuleEndpointInvalid},
		{"an http token endpoint", discoveryEdit(httpapitest.HTTPEndpoint("token_endpoint")), RuleEndpointInvalid},
		{"an http key set", discoveryEdit(httpapitest.HTTPEndpoint("jwks_uri")), RuleEndpointInvalid},
		{"an http revocation endpoint", discoveryEdit(httpapitest.HTTPEndpoint("revocation_endpoint")), RuleEndpointInvalid},
		{"an empty revocation endpoint", discoveryEdit(func(d map[string]any) { d["revocation_endpoint"] = "" }), RuleEndpointInvalid},
		{"a token endpoint with user information", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://user:pw@127.0.0.1:1/token" }), RuleEndpointInvalid},
		{"a token endpoint with a fragment", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://127.0.0.1:1/token#f" }), RuleEndpointInvalid},
		{"a token endpoint with an empty fragment", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://127.0.0.1:1/token#" }), RuleEndpointInvalid},
		{"a token endpoint without a host", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https:///token" }), RuleEndpointInvalid},
		{"a relative token endpoint", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "/token" }), RuleEndpointInvalid},
		{"a token endpoint with a space", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://127.0.0.1:1/to ken" }), RuleEndpointInvalid},
		{"a token endpoint outside ASCII", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://127.0.0.1:1/tóken" }), RuleEndpointInvalid},
		{"a token endpoint with a line break", discoveryEdit(func(d map[string]any) { d["token_endpoint"] = "https://127.0.0.1:1/to\nken" }), RuleEndpointInvalid},
		{"an authorization endpoint with a line break", discoveryEdit(func(d map[string]any) { d["authorization_endpoint"] = "https://127.0.0.1:1/auth\r\nX: y" }), RuleEndpointInvalid},
		{"a token endpoint of 2049 characters", discoveryEdit(func(d map[string]any) {
			d["token_endpoint"] = "https://127.0.0.1:1/" + strings.Repeat("a", 2049-len("https://127.0.0.1:1/"))
		}), RuleEndpointInvalid},
		{"an authorization endpoint that already has a state", discoveryEdit(func(d map[string]any) { d["authorization_endpoint"] = "https://127.0.0.1:1/a?state=x" }), RuleEndpointInvalid},
		{"an authorization endpoint that already has a redirect_uri", discoveryEdit(func(d map[string]any) { d["authorization_endpoint"] = "https://127.0.0.1:1/a?x=1&redirect_uri=y" }), RuleEndpointInvalid},
		{"an authorization endpoint with a query that cannot be read", discoveryEdit(func(d map[string]any) { d["authorization_endpoint"] = "https://127.0.0.1:1/a?x=%zz" }), RuleEndpointInvalid},
		{"challenge methods without S256", discoveryEdit(httpapitest.PlainChallengeOnly), RuleS256Unsupported},
		{"an empty list of challenge methods", discoveryEdit(func(d map[string]any) { d["code_challenge_methods_supported"] = []string{} }), RuleS256Unsupported},
		{"s256 in lower case", discoveryEdit(func(d map[string]any) { d["code_challenge_methods_supported"] = []string{"s256"} }), RuleS256Unsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is "+tt.rule, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.edit(f)
			o := f.endsBeforeTheURL()
			wantError(t, o.err, errs.Invalid, tt.rule)
			if e, _ := errors.AsType[*errs.Error](o.err); e.Detail["variable"] != "COHIVELA_OIDC_ISSUER" {
				t.Errorf("variable = %q, want COHIVELA_OIDC_ISSUER", e.Detail["variable"])
			}
			requireNoUse(t, f)
		})
	}
}

// requireNoUse checks that a login that stopped at the discovery document
// printed nothing and asked the provider for nothing more.
func requireNoUse(t testing.TB, f *fixture) {
	t.Helper()
	if f.prompt.String() != "" {
		t.Errorf("the prompt holds %q, want nothing: no URL for a document that cannot be used", f.prompt.String())
	}
	if f.iss.DiscoveryHits() != 1 || f.iss.AuthorizeHits() != 0 || f.iss.TokenHits() != 0 || f.iss.JWKSHits() != 0 {
		t.Errorf("hits = discovery %d, authorize %d, token %d, jwks %d, want 1, 0, 0, 0",
			f.iss.DiscoveryHits(), f.iss.AuthorizeHits(), f.iss.TokenHits(), f.iss.JWKSHits())
	}
	requireNothingStored(t, f)
}

func TestRunDoesNotRepeatTheDiscoveryDocumentInItsErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.SetDiscovery(func(d map[string]any) {
		d["issuer"] = "https://" + canaryRequest + ".example"
		d["token_endpoint"] = "https://" + canaryDescription + ".example/token"
	})
	o := f.endsBeforeTheURL()
	wantError(t, o.err, errs.Invalid, RuleIssuerMismatch)
	requireNoSecret(t, o.err, []string{f.prompt.String()}, canaryRequest, canaryDescription, f.iss.URL(), "127.0.0.1")
}

func TestRunAcceptsTheDocumentsTheDesignAllows(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		edit  func(f *fixture)
		fault *httpapitest.IDTokenFault
	}{
		{name: "challenge methods that are absent", edit: discoveryEdit(httpapitest.NoChallengeMethods)},
		{name: "challenge methods that include S256 among others", edit: discoveryEdit(func(d map[string]any) { d["code_challenge_methods_supported"] = []string{"plain", "S256"} })},
		{name: "no revocation endpoint", edit: discoveryEdit(func(d map[string]any) { delete(d, "revocation_endpoint") })},
		{name: "an iss flag that is false", edit: discoveryEdit(func(d map[string]any) { d["authorization_response_iss_parameter_supported"] = false })},
		{name: "members the login does not read", edit: discoveryEdit(func(d map[string]any) { d["userinfo_endpoint"] = 7; d["claims_supported"] = "x" })},
		{name: "an authorization endpoint of exactly 2048 characters", edit: func(f *fixture) {
			f.iss.SetDiscovery(func(d map[string]any) {
				prefix := f.iss.URL() + httpapitest.AuthorizePath + "?pad="
				d["authorization_endpoint"] = prefix + strings.Repeat("a", 2048-len(prefix))
			})
		}},
		{name: "only the algorithm of the token", edit: discoveryEdit(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []string{"ES256", "none"} }),
			fault: &httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithAlg(httpapitest.ES256)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is accepted", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.edit(f)
			if tt.fault != nil {
				f.iss.SetIDTokenFault(httpapitest.GrantCode, tt.fault)
			}
			if o, _ := f.attempt(); o.err != nil {
				t.Fatalf("Run = %v, want a login", o.err)
			}
		})
	}
}

// discoveryBytes is a usable discovery document of the issuer with a padding
// member of pad characters.
func discoveryBytes(t testing.TB, f *fixture, pad int) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"issuer": f.iss.URL(), "jwks_uri": f.iss.URL() + httpapitest.JWKSPath,
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"authorization_endpoint":                f.iss.URL() + httpapitest.AuthorizePath,
		"token_endpoint":                        f.iss.URL() + httpapitest.TokenPath,
		"code_challenge_methods_supported":      []string{"S256"},
		"pad":                                   strings.Repeat("p", pad),
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sizedDiscovery is a usable discovery document of exactly size bytes.
func sizedDiscovery(t testing.TB, f *fixture, size int) []byte {
	t.Helper()
	doc := discoveryBytes(t, f, size-len(discoveryBytes(t, f, 0)))
	if len(doc) != size {
		t.Fatalf("the document has %d bytes, want %d", len(doc), size)
	}
	return doc
}

func bytesAnswer(status int, contentType string, body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

func TestRunReadsADiscoveryDocumentOfAtMostOneMebibyte(t *testing.T) {
	t.Parallel()
	t.Run("exactly 1 MiB is read", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.iss.Override(httpapitest.DiscoveryPath, bytesAnswer(200, "application/json", sizedDiscovery(t, f, 1<<20)))
		if o, _ := f.attempt(); o.err != nil {
			t.Fatalf("Run = %v, want a login", o.err)
		}
	})
	t.Run("1 MiB and a byte is body_too_large", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.iss.Override(httpapitest.DiscoveryPath, bytesAnswer(200, "application/json", sizedDiscovery(t, f, 1<<20+1)))
		o := f.endsBeforeTheURL()
		wantError(t, o.err, errs.Invalid, RuleBodyTooLarge)
		requireNoUse(t, f)
	})
	t.Run("a long answer that is not a document is body_too_large", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.iss.Override(httpapitest.DiscoveryPath, httpapitest.OversizeBody(2<<20))
		o := f.endsBeforeTheURL()
		wantError(t, o.err, errs.Invalid, RuleBodyTooLarge)
		requireNoUse(t, f)
	})
}

func TestRunRefusesAnAnswerThatIsNotADocument(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"an empty body": "", "text": "not json", "an array": "[]", "null": "null", "a string": `"x"`,
		"an object with trailing text": `{"issuer":"x"} trailing`,
	} {
		t.Run(name+" is malformed_document", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.Override(httpapitest.DiscoveryPath, bytesAnswer(200, "application/json", []byte(body)))
			o := f.endsBeforeTheURL()
			wantError(t, o.err, errs.Invalid, RuleMalformedDocument)
			requireNoUse(t, f)
		})
	}
}

func TestRunReportsAnIssuerThatCannotBeReached(t *testing.T) {
	t.Parallel()
	redirect := func(f *fixture) http.Handler {
		return http.RedirectHandler(f.iss.URL()+httpapitest.RevokePath, http.StatusFound)
	}
	tests := []struct {
		name    string
		path    string
		handler func(f *fixture) http.Handler
		// noCode is true when the login stops before the code is sent.
		wantToken int
	}{
		{name: "a discovery document answered 500", path: httpapitest.DiscoveryPath, handler: func(*fixture) http.Handler { return httpapitest.OAuthError(500, "server_error", canaryDescription) }},
		{name: "a discovery document answered 404", path: httpapitest.DiscoveryPath, handler: func(*fixture) http.Handler { return http.NotFoundHandler() }},
		{name: "a discovery document answered 204", path: httpapitest.DiscoveryPath, handler: func(*fixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		}},
		{name: "a discovery document that redirects", path: httpapitest.DiscoveryPath, handler: redirect},
		{name: "a discovery document whose connection is closed without an answer", path: httpapitest.DiscoveryPath, handler: func(*fixture) http.Handler { return dropConnection() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.Override(tt.path, tt.handler(f))
			o := f.endsBeforeTheURL()
			wantError(t, o.err, errs.Unavailable, RuleIssuerUnreachable)
			requireNoSecret(t, o.err, []string{f.prompt.String()}, canaryDescription, f.iss.URL(), "127.0.0.1")
			requireNoUse(t, f)
			if f.iss.RevokeHits() != 0 {
				t.Errorf("revocation hits = %d, want 0: a redirect is not followed", f.iss.RevokeHits())
			}
		})
	}
}

func TestRunRequestsTheDocumentOfAnIssuerWithAFinalSlashWithoutDoublingIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.cfg.Issuer += "/"
	o := f.endsBeforeTheURL()
	// The document names the issuer without the slash, so it is a mismatch, but
	// the request must have reached the document's path.
	wantError(t, o.err, errs.Invalid, RuleIssuerMismatch)
	if f.iss.DiscoveryHits() != 1 {
		t.Errorf("discovery hits = %d, want 1: the path is the issuer without its final slash, then the well-known path", f.iss.DiscoveryHits())
	}
}

// answerOf is a token answer of the login's token endpoint with tokens that are
// canaries and an ID token of the issuer that is valid for the login, padded
// with trailing spaces to at least size bytes when size is not 0.
func answerOf(t testing.TB, f *fixture, size int, edit func(m map[string]any)) []byte {
	t.Helper()
	m := map[string]any{
		"access_token":  canaryProviderAccess,
		"token_type":    "Bearer",
		"refresh_token": canaryProviderRefresh,
		"id_token":      f.iss.Mint(f.iss.Claims(epoch, map[string]any{"nonce": wantNonce})),
	}
	if edit != nil {
		edit(m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if pad := size - len(b); pad > 0 {
		b = append(b, strings.Repeat(" ", pad)...)
	}
	return b
}

const (
	canaryProviderAccess  = "canary-access-token-5e07"
	canaryProviderRefresh = "canary-refresh-token-b3d1"
)

func TestRunRefusesAnOAuthErrorOfTheTokenEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler http.Handler
	}{
		{"invalid_grant", httpapitest.OAuthError(400, "invalid_grant", canaryDescription)},
		{"invalid_client", httpapitest.OAuthError(401, "invalid_client", canaryDescription)},
		{"invalid_request without a description", httpapitest.OAuthError(400, "invalid_request", "")},
		{"server_error with a 500", httpapitest.OAuthError(500, "server_error", canaryDescription)},
		{"temporarily_unavailable with a 503", httpapitest.OAuthError(503, "temporarily_unavailable", canaryDescription)},
		{"an error in an answer with status 200", bytesAnswer(200, "application/json", []byte(`{"error":"invalid_grant","error_description":"`+canaryDescription+`"}`))},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is token_refused", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.Override(httpapitest.TokenPath, tt.handler)
			o, cb := f.attempt()
			wantError(t, o.err, errs.Unauthenticated, RuleTokenRefused)
			if f.iss.TokenHits() != 1 {
				t.Errorf("token hits = %d, want the code sent exactly once", f.iss.TokenHits())
			}
			requireNoSecret(t, o.err, []string{f.prompt.String()}, canaryDescription, "invalid_grant", "invalid_client", "server_error", cb.Query().Get("code"), wantVerifier)
			requireNothingStored(t, f)
			requireCallbackClosed(t, cb)
		})
	}
}

func TestRunReportsATokenEndpointThatGivesNoUsableAnswer(t *testing.T) {
	t.Parallel()
	html := func(status int) http.Handler {
		return bytesAnswer(status, "text/html", []byte("<html><body>"+canaryDescription+" "+canaryProviderAccess+"</body></html>"))
	}
	tests := []struct {
		name    string
		handler func(f *fixture) http.Handler
	}{
		{"HTML with a 500", func(*fixture) http.Handler { return html(500) }},
		{"HTML with a 502", func(*fixture) http.Handler { return html(502) }},
		{"HTML with a 407", func(*fixture) http.Handler { return html(407) }},
		{"JSON without an OAuth error with a 400", func(*fixture) http.Handler { return bytesAnswer(400, "application/json", []byte(`{}`)) }},
		{"an empty 204", func(*fixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		}},
		{"text with a 200", func(*fixture) http.Handler {
			return bytesAnswer(200, "application/json", []byte("not json "+canaryProviderAccess))
		}},
		{"an array with a 200", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`[]`)) }},
		{"a string with a 200", func(*fixture) http.Handler {
			return bytesAnswer(200, "application/json", []byte(`"`+canaryProviderAccess+`"`))
		}},
		{"null with a 200", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`null`)) }},
		{"a number with a 200", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`42`)) }},
		{"an empty body with a 200", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", nil) }},
		{"an object followed by text", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/json", append(answerOf(t, f, 0, nil), []byte(" trailing")...))
		}},
		{"a valid answer in a form encoding", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/x-www-form-urlencoded", []byte("access_token="+canaryProviderAccess+"&token_type=Bearer&id_token=x"))
		}},
		{"a valid answer as plain text form", func(f *fixture) http.Handler {
			return bytesAnswer(200, "text/plain", []byte("access_token="+canaryProviderAccess+"&token_type=Bearer&id_token=x"))
		}},
		{"an answer without an access token", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { delete(m, "access_token") }))
		}},
		{"an answer with an empty access token", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["access_token"] = "" }))
		}},
		{"an answer whose expires_in cannot be read", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["expires_in"] = map[string]any{"a": canaryProviderAccess} }))
		}},
		{"a good answer with status 201", func(f *fixture) http.Handler { return bytesAnswer(201, "application/json", answerOf(t, f, 0, nil)) }},
		{"a good answer with status 202", func(f *fixture) http.Handler { return bytesAnswer(202, "application/json", answerOf(t, f, 0, nil)) }},
		{"a good answer one byte over 1 MiB", func(f *fixture) http.Handler {
			return bytesAnswer(200, "application/json", answerOf(t, f, 1<<20+1, nil))
		}},
		{"a long answer that is no token answer", func(*fixture) http.Handler { return httpapitest.OversizeBody(2 << 20) }},
		{"a redirect", func(f *fixture) http.Handler {
			return http.RedirectHandler(f.iss.URL()+httpapitest.RevokePath, http.StatusFound)
		}},
		{"a 307 redirect that keeps the method", func(f *fixture) http.Handler {
			return http.RedirectHandler(f.iss.URL()+httpapitest.RevokePath, http.StatusTemporaryRedirect)
		}},
		{"a connection closed without an answer", func(*fixture) http.Handler { return dropConnection() }},
		{"an answer that stops half way", func(*fixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", "5000")
				_, _ = w.Write([]byte(`{"access_token":"` + canaryProviderAccess))
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler) // the connection closes with the body short of its length
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is issuer_unreachable", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.Override(httpapitest.TokenPath, tt.handler(f))
			o, cb := f.attempt()
			wantError(t, o.err, errs.Unavailable, RuleIssuerUnreachable)
			if f.iss.TokenHits() != 1 {
				t.Errorf("token hits = %d, want the code sent exactly once", f.iss.TokenHits())
			}
			if f.iss.RevokeHits() != 0 {
				t.Errorf("revocation hits = %d, want 0: a redirect is not followed", f.iss.RevokeHits())
			}
			requireNoSecret(t, o.err, []string{f.prompt.String()}, canaryDescription, canaryProviderAccess, canaryProviderRefresh, cb.Query().Get("code"), wantVerifier)
			requireNothingStored(t, f)
			requireCallbackClosed(t, cb)
		})
	}
}

// dropConnection answers nothing and closes the connection: an issuer that goes
// away in the middle of a request. It ends the request at once, so a test of "no
// answer" needs no timeout. A short timeout would end the other requests of the
// login too, under load, before the stage the test is about.
func dropConnection() http.Handler {
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
}

// deadlineTransport records, for every request, how much time its context has
// left, or that it has no deadline. A request is named by its method and path,
// as requestKey writes them.
type deadlineTransport struct {
	rt http.RoundTripper

	mu   sync.Mutex
	left map[string]time.Duration // time left to the deadline, by request
	none []string                 // the requests that carry no deadline
}

// requestKey names a request. A path starts with a slash, so the two never run
// together into another request's name.
func requestKey(method, path string) string { return method + path }

func (d *deadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := requestKey(req.Method, req.URL.Path)
	d.mu.Lock()
	if dl, ok := req.Context().Deadline(); ok {
		if d.left == nil {
			d.left = make(map[string]time.Duration)
		}
		d.left[key] = time.Until(dl)
	} else {
		d.none = append(d.none, key)
	}
	d.mu.Unlock()
	return d.rt.RoundTrip(req)
}

func (d *deadlineTransport) CloseIdleConnections() { closeIdle(d.rt) }

// TestRunGivesEveryRequestToTheIssuerTheDeadlineOfRequestTimeout checks the
// wiring of Deps.RequestTimeout without waiting for a timeout: the context of
// each request carries a deadline no later than the timeout from now. The
// limit is shorter than the 10 seconds of the test's own context, so that the
// client's deadline is the one a request carries. Time only brings the
// deadline nearer, so a busy machine cannot fail the check; a timeout that is
// not wired in leaves the 10 seconds of the default or of the test's context.
func TestRunGivesEveryRequestToTheIssuerTheDeadlineOfRequestTimeout(t *testing.T) {
	t.Parallel()
	const limit = 8 * time.Second
	f := newFixture(t)
	dt := &deadlineTransport{rt: f.rec}
	f.deps.Transport = dt
	f.deps.RequestTimeout = limit
	if o, _ := f.attempt(); o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
	dt.mu.Lock()
	defer dt.mu.Unlock()
	if len(dt.none) != 0 {
		t.Errorf("the requests %v carry no deadline, want one each", dt.none)
	}
	keys := []string{
		requestKey(http.MethodGet, httpapitest.DiscoveryPath),
		requestKey(http.MethodGet, httpapitest.JWKSPath),
		requestKey(http.MethodPost, httpapitest.TokenPath),
	}
	for _, key := range keys {
		left, found := dt.left[key]
		if found && left <= limit {
			continue
		}
		t.Errorf("request %s: deadline found %t, time left %v, want a deadline of at most %v", key, found, left, limit)
	}
}

// TestRunEndsAnIssuerThatDoesNotAnswerAtItsRequestTimeout runs a discovery that
// never answers with a short timeout. Nothing here depends on how far the
// request got when the timeout ended it: on a busy machine it may end before
// the issuer has seen the request, and the outcome is the same. Without the
// timeout the test's own context would end the wait and the error would be
// RuleCanceled.
func TestRunEndsAnIssuerThatDoesNotAnswerAtItsRequestTimeout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.deps.RequestTimeout = 100 * time.Millisecond
	f.iss.Override(httpapitest.DiscoveryPath, f.iss.Stall())
	o := f.endsBeforeTheURL()
	wantError(t, o.err, errs.Unavailable, RuleIssuerUnreachable)
	if f.iss.AuthorizeHits() != 0 || f.iss.TokenHits() != 0 || f.iss.JWKSHits() != 0 {
		t.Errorf("hits = authorize %d, token %d, jwks %d, want none: the login never got past the discovery document",
			f.iss.AuthorizeHits(), f.iss.TokenHits(), f.iss.JWKSHits())
	}
	requireNothingStored(t, f)
}

func TestRunReadsATokenAnswerOfAtMostOneMebibyte(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 1<<20, nil)))
	o, _ := f.attempt()
	if o.err != nil {
		t.Fatalf("Run = %v, want a login: an answer of exactly 1 MiB is read", o.err)
	}
	if got := f.store.logins(); len(got) != 1 || got[0].RefreshToken != canaryProviderRefresh {
		t.Error("the login of the largest answer was not stored with its refresh token")
	}
}

func TestRunStoresNoRefreshTokenTheProviderDidNotGive(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.Configure(func(b *httpapitest.Behavior) { b.NoRefreshToken = true })
	o := f.complete()
	if o.err != nil {
		t.Fatalf("Run = %v, want a login", o.err)
	}
	if o.res.Refreshable || f.store.logins()[0].RefreshToken != "" {
		t.Error("the login is refreshable though the provider gave no refresh token")
	}
}

func TestRunTreatsAMissingOrNonStringIDTokenAsMalformed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(f *fixture)
	}{
		{"no id_token", func(f *fixture) { f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Omit: true}) }},
		{"an id_token that is a number", func(f *fixture) {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = 5 })))
		}},
		{"an id_token that is null", func(f *fixture) {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = nil })))
		}},
		{"an id_token that is an object", func(f *fixture) {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = map[string]any{"a": 1} })))
		}},
		{"an id_token spelled ID_TOKEN", func(f *fixture) {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["ID_TOKEN"] = m["id_token"]; delete(m, "id_token") })))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is malformed_id_token", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.setup(f)
			o, _ := f.attempt()
			wantError(t, o.err, errs.Unauthenticated, wordMalformedIDToken)
			requireNothingStored(t, f)
		})
	}
}

func TestRunReportsAKeySetThatCannotBeFetchedBeforeTheCodeIsSent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler func(f *fixture) http.Handler
	}{
		{"a 500", func(*fixture) http.Handler { return httpapitest.OAuthError(500, "server_error", canaryDescription) }},
		{"a 404", func(*fixture) http.Handler { return http.NotFoundHandler() }},
		{"a 204", func(*fixture) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		}},
		{"text", func(*fixture) http.Handler {
			return bytesAnswer(200, "application/json", []byte("not json "+canaryDescription))
		}},
		{"an empty body", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", nil) }},
		{"an array", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`[]`)) }},
		{"null", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`null`)) }},
		{"an object without keys", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{}`)) }},
		{"an object whose keys are not a list", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{"keys":{}}`)) }},
		{"an object whose keys are null", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{"keys":null}`)) }},
		{"members spelled KEYS", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{"KEYS":[]}`)) }},
		{"an object followed by text", func(*fixture) http.Handler { return bytesAnswer(200, "application/json", []byte(`{"keys":[]} x`)) }},
		{"more than 1 MiB", func(*fixture) http.Handler { return httpapitest.OversizeBody(2 << 20) }},
		{"a redirect", func(f *fixture) http.Handler {
			return http.RedirectHandler(f.iss.URL()+httpapitest.RevokePath, http.StatusFound)
		}},
		{"a connection closed without an answer", func(*fixture) http.Handler { return dropConnection() }},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is issuer_unreachable", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.Override(httpapitest.JWKSPath, tt.handler(f))
			o, cb := f.attempt()
			wantError(t, o.err, errs.Unavailable, RuleIssuerUnreachable)
			if f.iss.TokenHits() != 0 {
				t.Errorf("token hits = %d, want 0: the key set is fetched first, so the code of a login that cannot be verified is never spent", f.iss.TokenHits())
			}
			if f.iss.RevokeHits() != 0 {
				t.Errorf("revocation hits = %d, want 0: a redirect is not followed", f.iss.RevokeHits())
			}
			requireNoSecret(t, o.err, []string{f.prompt.String()}, canaryDescription, cb.Query().Get("code"))
			requireNothingStored(t, f)
		})
	}
}

// sizedKeySet is the key set of the issuer with a padding member that makes it
// exactly size bytes.
func sizedKeySet(t testing.TB, f *fixture, size int) []byte {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(fetchBody(t, f.iss, httpapitest.JWKSPath), &doc); err != nil {
		t.Fatal(err)
	}
	doc["pad"] = json.RawMessage(`""`)
	empty, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc["pad"] = json.RawMessage(`"` + strings.Repeat("p", size-len(empty)) + `"`)
	body, err := json.Marshal(doc)
	if err != nil || len(body) != size {
		t.Fatalf("the key set has %d bytes (%v), want %d", len(body), err, size)
	}
	return body
}

func TestRunReadsAKeySetOfAtMostOneMebibyte(t *testing.T) {
	t.Parallel()
	t.Run("exactly 1 MiB is read", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.iss.Override(httpapitest.JWKSPath, bytesAnswer(200, "application/json", sizedKeySet(t, f, 1<<20)))
		if o, _ := f.attempt(); o.err != nil {
			t.Errorf("Run = %v, want a login: a key set of exactly 1 MiB is read", o.err)
		}
	})
	t.Run("1 MiB and a byte is issuer_unreachable", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.iss.Override(httpapitest.JWKSPath, bytesAnswer(200, "application/json", sizedKeySet(t, f, 1<<20+1)))
		o, _ := f.attempt()
		wantError(t, o.err, errs.Unavailable, RuleIssuerUnreachable)
		if f.iss.TokenHits() != 0 {
			t.Errorf("token hits = %d, want 0", f.iss.TokenHits())
		}
	})
}

func TestRunRefusesAnIDTokenWhenTheKeySetHasNoKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.iss.Override(httpapitest.JWKSPath, bytesAnswer(200, "application/json", []byte(`{"keys":[]}`)))
	o, _ := f.attempt()
	wantError(t, o.err, errs.Unauthenticated, wordIDTokenRejected)
	if f.iss.JWKSHits() != 1 {
		t.Errorf("JWKS hits = %d, want 1: go-oidc asks again after a failed signature and gets the bytes the login fetched", f.iss.JWKSHits())
	}
}

func TestRunNeverAsksForTheKeySetAgainWhateverTheTokenNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(f *fixture)
	}{
		{"a key ID the key set does not hold", func(f *fixture) {
			f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithKID("no-such-key")}})
		}},
		{"a key ID of a key the issuer rotated in after the key set was fetched", func(f *fixture) {
			f.iss.Override(httpapitest.JWKSPath, bytesAnswer(200, "application/json", fetchBody(t, f.iss, httpapitest.JWKSPath)))
			f.iss.Rotate()
		}},
		{"a key ID that is listed and a signature that is not its key's", func(f *fixture) {
			f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithUnlistedKey()}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" is rejected with one request for the key set", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.setup(f)
			hitsBefore := f.iss.JWKSHits()
			o, _ := f.attempt()
			wantError(t, o.err, errs.Unauthenticated, wordIDTokenRejected)
			if got := f.iss.JWKSHits() - hitsBefore; got != 1 {
				t.Errorf("the login made %d requests for the key set, want 1: step 6 answers from the bytes of step 5", got)
			}
			requireNothingStored(t, f)
		})
	}
}

func TestRunChecksTheNonceAfterTheTokenPassesTheTableOfSection93(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		claims map[string]any
		want   string // the rule; "" is a login
	}{
		{"the nonce the login sent", map[string]any{}, ""},
		{"a wrong nonce", map[string]any{"nonce": "wrong"}, RuleNonceMismatch},
		{"a nonce of another letter case", map[string]any{"nonce": strings.ToLower(wantNonce)}, RuleNonceMismatch},
		{"a nonce with a space after it", map[string]any{"nonce": wantNonce + " "}, RuleNonceMismatch},
		{"a missing nonce", map[string]any{"nonce": nil}, RuleNonceMismatch},
		{"an empty nonce", map[string]any{"nonce": ""}, RuleNonceMismatch},
		{"a null nonce", map[string]any{"nonce": json.RawMessage("null")}, RuleNonceMismatch},
		{"the right nonce under the name NONCE", map[string]any{"nonce": nil, "NONCE": wantNonce}, RuleNonceMismatch},
		{"the right nonce under the name Nonce", map[string]any{"nonce": nil, "Nonce": wantNonce}, RuleNonceMismatch},
		{"a nonce that is a number", map[string]any{"nonce": 5}, wordIDTokenRejected},
		{"a nonce that is a boolean", map[string]any{"nonce": true}, wordIDTokenRejected},
		{"a nonce that is a list", map[string]any{"nonce": []string{wantNonce}}, wordIDTokenRejected},
		{"a nonce that is an object", map[string]any{"nonce": map[string]any{"v": wantNonce}}, wordIDTokenRejected},
		{"a wrong nonce on a token with a wrong azp", map[string]any{"nonce": "wrong", "azp": "other"}, wordAZPMismatch},
		{"a wrong nonce on an expired token", map[string]any{"nonce": "wrong", "exp": epoch.Add(-time.Second).Unix(), "iat": epoch.Add(-time.Hour).Unix()}, wordExpired},
		{"a wrong nonce on a token with an empty subject", map[string]any{"nonce": "wrong", "sub": ""}, wordSubjectInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Claims: tt.claims})
			o, _ := f.attempt()
			if tt.want == "" {
				if o.err != nil {
					t.Fatalf("Run = %v, want a login", o.err)
				}
				return
			}
			wantError(t, o.err, errs.Unauthenticated, tt.want)
			requireNothingStored(t, f)
			requireNoSecret(t, o.err, nil, wantNonce) // the URL on the prompt holds the nonce by design
		})
	}
}

func TestRunAcceptsOnlyAnAlgorithmTheDocumentLists(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		algs []string
		alg  string
		want string
	}{
		{"an RS256 token when the document lists only PS256", []string{"PS256"}, httpapitest.RS256, wordAlgNotAllowed},
		{"a PS256 token when the document lists only ES256", []string{"ES256"}, httpapitest.PS256, wordAlgNotAllowed},
		{"an ES256 token when the document lists only RS256 and ES384", []string{"RS256", "ES384"}, httpapitest.ES256, wordAlgNotAllowed},
		{"a PS256 token when the document lists it", []string{"PS256", "RS256"}, httpapitest.PS256, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.iss.SetDiscovery(func(d map[string]any) { d["id_token_signing_alg_values_supported"] = tt.algs })
			f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Options: []httpapitest.MintOption{httpapitest.WithAlg(tt.alg)}})
			o, _ := f.attempt()
			if tt.want == "" {
				if o.err != nil {
					t.Fatalf("Run = %v, want a login", o.err)
				}
				return
			}
			wantError(t, o.err, errs.Unauthenticated, tt.want)
		})
	}
}

// TestRunEndsAsTheServersVerifierDoes runs every case of the table of ID tokens
// of httpapitest through a whole login: the token comes from the token endpoint
// of the fake issuer, and the login is refused with the case's word as the rule
// and nothing stored, or it is accepted and stored. The server's verifier tests
// run the same table (TEST-E2E-11).
func TestRunEndsAsTheServersVerifierDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range httpapitest.IDTokenCases(epoch, map[string]any{"nonce": wantNonce}) {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			raw := tc.Token(t, f.iss)
			if raw == "" { // a missing id_token is read as the empty token
				f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Omit: true})
			} else {
				f.iss.SetIDTokenFault(httpapitest.GrantCode, &httpapitest.IDTokenFault{Raw: raw})
			}
			o, cb := f.attempt()
			if f.iss.TokenHits() != 1 || f.iss.JWKSHits() != 1 {
				t.Errorf("hits = token %d, jwks %d, want 1 and 1: the key set is fetched once whatever the token", f.iss.TokenHits(), f.iss.JWKSHits())
			}
			requireCallbackClosed(t, cb)
			if tc.Want == "" {
				if o.err != nil {
					t.Fatalf("Run = %v, want the token accepted", o.err)
				}
				saved := f.store.logins()
				if len(saved) != 1 || saved[0].IDToken != raw {
					t.Fatalf("the store was given %d logins, want one with the token of the case", len(saved))
				}
				if want := claimOf(t, raw, "sub"); o.res.Subject != want {
					t.Errorf("subject = %q, want %q", o.res.Subject, want)
				}
				if want := claimOf(t, raw, "exp"); float64(o.res.ExpiresAt.Unix()) != want {
					t.Errorf("expires at %d, want %v", o.res.ExpiresAt.Unix(), want)
				}
				return
			}
			wantError(t, o.err, errs.Unauthenticated, tc.Want)
			requireNothingStored(t, f)
			if raw != "" {
				requireNoSecret(t, o.err, []string{f.prompt.String()}, raw)
			}
		})
	}
}

// TestRunNeverRepeatsASecretOfTheLoginOrOfTheProvider runs failures from every
// stage with a unique canary in each secret the provider or the login holds,
// and checks that no error, no way of printing one and nothing printed holds
// one (TEST-NEG-07).
func TestRunNeverRepeatsASecretOfTheLoginOrOfTheProvider(t *testing.T) {
	t.Parallel()
	const canaryClaim = "canary-claim-value-0a6f"
	badToken := func(f *fixture, claims map[string]any) string {
		claims["nonce"] = wantNonce
		return f.iss.Mint(f.iss.Claims(epoch, claims))
	}
	tests := []struct {
		name  string
		setup func(f *fixture) (secrets []string)
		kind  errs.Kind
		rule  string
	}{
		{"an ID token for another audience", func(f *fixture) []string {
			raw := badToken(f, map[string]any{"aud": canaryClaim, "sub": canaryClaim})
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = raw })))
			return []string{raw, canaryClaim}
		}, errs.Unauthenticated, wordIDTokenRejected},
		{"an ID token with a wrong nonce", func(f *fixture) []string {
			raw := badToken(f, map[string]any{"sub": canaryClaim})
			raw = f.iss.Mint(f.iss.Claims(epoch, map[string]any{"nonce": canaryClaim, "sub": canaryClaim + "-subject"}))
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = raw })))
			return []string{raw, canaryClaim}
		}, errs.Unauthenticated, RuleNonceMismatch},
		{"an ID token that is garbage", func(f *fixture) []string {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "application/json", answerOf(t, f, 0, func(m map[string]any) { m["id_token"] = "a." + canaryClaim + ".c" })))
			return []string{canaryClaim}
		}, errs.Unauthenticated, wordMalformedIDToken},
		{"a token answer that is not JSON", func(f *fixture) []string {
			f.iss.Override(httpapitest.TokenPath, bytesAnswer(200, "text/plain", []byte(canaryProviderAccess+" "+canaryProviderRefresh+" "+canaryClaim)))
			return []string{canaryProviderAccess, canaryProviderRefresh, canaryClaim}
		}, errs.Unavailable, RuleIssuerUnreachable},
		{"an OAuth error with a description", func(f *fixture) []string {
			f.iss.Override(httpapitest.TokenPath, httpapitest.OAuthError(400, "invalid_grant", canaryClaim))
			return []string{canaryClaim}
		}, errs.Unauthenticated, RuleTokenRefused},
		{"a key set that is not JSON", func(f *fixture) []string {
			f.iss.Override(httpapitest.JWKSPath, bytesAnswer(200, "application/json", []byte("{"+canaryClaim)))
			return []string{canaryClaim}
		}, errs.Unavailable, RuleIssuerUnreachable},
		{"a discovery document of another issuer", func(f *fixture) []string {
			f.iss.SetDiscovery(func(d map[string]any) { d["issuer"] = "https://" + canaryClaim + ".example" })
			return []string{canaryClaim}
		}, errs.Invalid, RuleIssuerMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			secrets := tt.setup(f)
			var o outcome
			if tt.kind == errs.Invalid {
				o = f.endsBeforeTheURL() // a discovery document that cannot be used ends the login before any URL
			} else {
				var cb *url.URL
				o, cb = f.attempt()
				secrets = append(secrets, cb.Query().Get("code"), wantVerifier)
			}
			wantError(t, o.err, tt.kind, tt.rule)
			requireNoSecret(t, o.err, []string{f.prompt.String(), fmt.Sprintf("%v", o.res)}, secrets...)
			requireNothingStored(t, f)
		})
	}
}
