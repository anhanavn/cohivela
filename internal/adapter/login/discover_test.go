package login

import (
	"strings"
	"testing"
)

func TestHTTPSEndpointAppliesTheRulesOfStep1(t *testing.T) {
	t.Parallel()
	const prefix = "https://issuer.example/"
	tests := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"a plain endpoint", "https://issuer.example/token", true},
		{"a port and a query", "https://issuer.example:8443/auth?tenant=a", true},
		{"an IPv6 host", "https://[::1]:8443/token", true},
		{"the scheme in upper case", "HTTPS://issuer.example/token", true},
		{"2048 characters", prefix + strings.Repeat("a", 2048-len(prefix)), true},
		{"2049 characters", prefix + strings.Repeat("a", 2049-len(prefix)), false},
		{"http", "http://issuer.example/token", false},
		{"no scheme", "issuer.example/token", false},
		{"no host", "https:///token", false},
		{"an opaque URL", "https:issuer.example", false},
		{"user information", "https://u:p@issuer.example/token", false},
		{"a fragment", "https://issuer.example/token#x", false},
		{"an empty fragment", "https://issuer.example/token#", false},
		{"a space", "https://issuer.example/to ken", false},
		{"a tab", "https://issuer.example/to\tken", false},
		{"a line break", "https://issuer.example/to\nken", false},
		{"DEL", "https://issuer.example/to\x7fken", false},
		{"a character outside ASCII", "https://issuer.example/tóken", false},
		{"a port that is not a number", "https://issuer.example:port/token", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, ok := httpsEndpoint(tt.raw); ok != tt.ok {
				t.Errorf("httpsEndpoint(%q) = %t, want %t", tt.raw, ok, tt.ok)
			}
		})
	}
}

func TestAuthorizationQueryIsFreeOfTheParametersTheLoginAdds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		endpoint string
		want     bool
	}{
		{"https://i.example/auth", true},
		{"https://i.example/auth?tenant=a&hint=b", true},
		{"https://i.example/auth?", true},
		{"https://i.example/auth?State=x", true}, // names are exact: the provider sees another parameter
		{"https://i.example/auth?state=x", false},
		{"https://i.example/auth?a=1&nonce=x", false},
		{"https://i.example/auth?scope=openid", false},
		{"https://i.example/auth?code_challenge_method=plain", false},
		{"https://i.example/auth?response_type=token", false},
		{"https://i.example/auth?client_id=x", false},
		{"https://i.example/auth?redirect_uri=x", false},
		{"https://i.example/auth?code_challenge=x", false},
		{"https://i.example/auth?a=%zz", false},
		{"https://i.example/auth?a=1;b=2", false},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			t.Parallel()
			if got := authorizationQueryIsFree(tt.endpoint); got != tt.want {
				t.Errorf("authorizationQueryIsFree(%q) = %t, want %t", tt.endpoint, got, tt.want)
			}
		})
	}
}

func TestParseDocumentFindsMembersByTheirExactNames(t *testing.T) {
	t.Parallel()
	doc, err := parseDocument([]byte(`{"issuer":"a","Issuer":"b","ISSUER":"c","token_endpoint":"t","TOKEN_ENDPOINT":"u",` +
		`"id_token_signing_alg_values_supported":["RS256"],"code_challenge_methods_supported":["S256"],` +
		`"authorization_response_iss_parameter_supported":true,"revocation_endpoint":"r"}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.issuer != "a" || doc.tokenEndpoint != "t" || doc.revocationEndpoint != "r" || !doc.hasRevocation ||
		!doc.hasChallengeMethods || !doc.issParameter || len(doc.algs) != 1 {
		t.Errorf("document = %+v, want the members spelled exactly", doc)
	}
	if doc.authorizationEndpoint != "" || doc.jwksURI != "" || doc.hasRevocation && doc.revocationEndpoint == "" {
		t.Errorf("document = %+v, want absent members left empty", doc)
	}
}
