package httpapitest

import (
	"io"
	"net/http"
	"strings"
)

// Ready-made faults for Issuer.Override (handlers) and Issuer.SetDiscovery
// (edits of the discovery document). None of them needs a real sleep.

// OAuthError returns a handler that answers every request with the OAuth
// error document of RFC 6749 §5.2: the status, {"error": code} and, when
// description is not empty, an error_description. A test uses it to force
// invalid_grant, server_error or temporarily_unavailable at the token
// endpoint, and puts a canary in description to assert that the code under
// test never prints it.
func OAuthError(status int, code, description string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeOAuthError(w, status, code, description)
	})
}

// OversizeBody returns a handler that answers 200 with a JSON object of at
// least n bytes, so a test can check a response size limit. It stops writing
// when the client goes away.
func OversizeBody(n int) http.Handler {
	const chunk = 4096
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"padding":"`); err != nil {
			return
		}
		filler := strings.Repeat("a", chunk)
		for written := 0; written < n; written += chunk {
			if _, err := io.WriteString(w, filler); err != nil {
				return
			}
		}
		_, _ = io.WriteString(w, `"}`)
	})
}

// Stall returns a handler that never answers: it returns when the request's
// context ends (the client gave up or timed out) or when the issuer is closed
// at the end of the test, so the answer is as slow as the caller lets it be
// and nothing sleeps.
func (i *Issuer) Stall() http.Handler {
	return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-i.closed:
		}
	})
}

// HTTPEndpoint returns a discovery edit that changes the scheme of member
// (authorization_endpoint, token_endpoint, jwks_uri or revocation_endpoint)
// from https to http. The URL then points at a TLS port, so a client that
// obeys the rule never connects to it.
func HTTPEndpoint(member string) func(doc map[string]any) {
	return func(doc map[string]any) {
		if v, ok := doc[member].(string); ok {
			doc[member] = "http://" + strings.TrimPrefix(v, "https://")
		}
	}
}

// PlainChallengeOnly is a discovery edit: code_challenge_methods_supported
// lists "plain" and not S256.
func PlainChallengeOnly(doc map[string]any) {
	doc["code_challenge_methods_supported"] = []string{"plain"}
}

// NoChallengeMethods is a discovery edit that removes
// code_challenge_methods_supported, as many providers' documents lack it.
func NoChallengeMethods(doc map[string]any) {
	delete(doc, "code_challenge_methods_supported")
}
