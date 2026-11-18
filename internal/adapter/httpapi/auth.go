package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// workspaceHandler serves a route under /v1/workspaces/{ws} for an
// authenticated actor.
type workspaceHandler func(w http.ResponseWriter, r *http.Request, actor tenancy.Actor)

// idTokenVerifier is what authentication needs of the OIDC verifier: the
// discovery state, the verification of a token, and the one start-up discovery.
// oidcVerifier is the only implementation; tests substitute their own to drive
// each outcome.
type idTokenVerifier interface {
	// Available returns nil when discovery has succeeded, trying it first when
	// the spacing of the lazy retries allows (§9.3).
	Available(ctx context.Context) error
	// Verify checks a raw ID token without touching the database. A refusal is
	// an error that idTokenFailureReason reads.
	Verify(ctx context.Context, raw string) (VerifiedIDToken, error)
	// Discover reads the discovery document now, at start (§9.3).
	Discover(ctx context.Context) error
}

// The failure_reason of a credential that is neither an agent token nor
// shaped like an ID token, and of an ID token presented to a server that has no
// issuer configured (§9.7).
const (
	reasonMalformedCredential   = "malformed_credential"
	reasonUnsupportedCredential = "unsupported_credential"
)

// agentTokenPrefix starts every agent token (§9.3), which no ID token can: a
// compact JWS starts with the base64url of a JSON object.
const agentTokenPrefix = "chv_"

// credentialKind is what the shape of a bearer credential says it is (§9.4).
type credentialKind int

const (
	credentialUnknown credentialKind = iota
	credentialAgentToken
	credentialIDToken
)

// kindOfCredential tells credentials apart by shape alone, before any work: a
// "chv_" prefix is an agent token; exactly three dot-separated segments in at
// most 16 KiB is an ID token; anything else is neither.
func kindOfCredential(raw string) credentialKind {
	switch {
	case strings.HasPrefix(raw, agentTokenPrefix):
		return credentialAgentToken
	case len(raw) <= maxIDTokenBytes && strings.Count(raw, ".") == 2:
		return credentialIDToken
	default:
		return credentialUnknown
	}
}

// authed authenticates the bearer credential within the workspace named in
// the path before next runs (§9.4). Every failure, including an unknown slug,
// is the same 401; the internal reason goes only to the log. A request that
// authenticates is charged to its principal's limiter; only when that admits
// it does it get its pre-authentication token back, so a principal over its
// limit also spends its address's tokens and cannot drive authentication work
// without bound.
func (a *api) authed(next workspaceHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recordOf(r.Context())
		rec.route = r.Pattern
		raw, ok := bearer(r)
		if !ok {
			rec.reason = "no_bearer_credential"
			fail(w, r, errAuthenticationFailed())
			return
		}
		var actor tenancy.Actor
		var err error
		switch kindOfCredential(raw) {
		case credentialAgentToken:
			actor, err = a.authenticateAgentToken(r, rec, raw)
		case credentialIDToken:
			actor, err = a.authenticateIDToken(r, rec, raw)
		default:
			rec.reason = reasonMalformedCredential
			err = errAuthenticationFailed()
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		rec.workspace, rec.actor, rec.actorKind = actor.WorkspaceID, actor.PrincipalID, actor.Kind
		if !a.perPrincipal.take(actor.PrincipalID.String()) {
			fail(w, r, errRateLimited())
			return
		}
		a.perClient.refund(rec.clientKey)
		next(w, r, actor)
	})
}

// errAuthenticationFailed is the error of every 401. It carries no reason and no
// cause: the reason goes to the request record, and the body is one fixed
// document whatever went wrong (§9.4).
func errAuthenticationFailed() error {
	return errs.E(errs.Unauthenticated, "httpapi.authenticate", nil, nil)
}

// authenticateAgentToken resolves a chv_ token within the workspace of the path
// through tenancy, which finds the token and its holder in the workspace's
// transaction.
func (a *api) authenticateAgentToken(r *http.Request, rec *record, raw string) (tenancy.Actor, error) {
	if id, _, ok := tenancy.ParseToken(raw); ok {
		rec.tokenID = id
	}
	actor, err := a.svc.Tenancy.AuthenticateToken(r.Context(), r.PathValue("ws"), raw)
	if err != nil {
		rec.reason = tenancy.FailureReason(err)
		return tenancy.Actor{}, err
	}
	return actor, nil
}

// authenticateIDToken resolves an OIDC ID token to the human it is linked to in
// the workspace of the path, in this order (§9.4):
//
//  1. Discovery must have succeeded, or the answer is the 503 issuer_unavailable.
//     It comes before the slug is read, so it is the same for every slug, known
//     or not, and cannot be used to list workspaces.
//  2. The token is verified, with no database access and so no network call
//     inside a transaction. A token that fails costs the database nothing.
//  3. tenancy matches the issuer and subject of the verified token to an active
//     identity of the workspace; another workspace's identity, an unlinked
//     subject and a disabled human are all the same refusal.
func (a *api) authenticateIDToken(r *http.Request, rec *record, raw string) (tenancy.Actor, error) {
	if a.verifier == nil { // no issuer configured: serve never runs like this
		rec.reason = reasonUnsupportedCredential
		return tenancy.Actor{}, errAuthenticationFailed()
	}
	ctx := r.Context()
	if err := a.verifier.Available(ctx); err != nil {
		return tenancy.Actor{}, a.issuerUnavailable(rec, err)
	}
	token, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		switch reason := idTokenFailureReason(err); reason {
		case "":
			// Not a refusal of the token: the request's own context ended, or a
			// bug. fail maps the first to a 503 deadline and the second to a 500;
			// neither shows or logs the text of err.
			return tenancy.Actor{}, err
		case reasonIssuerUnavailable:
			return tenancy.Actor{}, a.issuerUnavailable(rec, err)
		default:
			rec.reason = reason
			return tenancy.Actor{}, errAuthenticationFailed()
		}
	}
	actor, err := a.svc.Tenancy.AuthenticateIdentity(ctx, r.PathValue("ws"), token.Issuer, token.Subject)
	if err != nil {
		rec.reason = tenancy.FailureReason(err)
		return tenancy.Actor{}, err
	}
	return actor, nil
}

// issuerUnavailable records and returns the 503 for an ID token that arrived
// while discovery has not succeeded. A lazy retry that fetched a document that
// cannot be used is logged here, with its rule word, and keeps being retried: it
// is never fatal after start (§9.3). The retries are spaced, so this line is
// written at most once every ten seconds.
func (a *api) issuerUnavailable(rec *record, err error) error {
	rec.reason = reasonIssuerUnavailable
	if errors.Is(err, errIssuerUnusable) {
		a.log.Error("issuer discovery document unusable", "rule", discoveryRule(err))
	}
	return errIssuerUnavailable()
}

// bearer returns the credential of a single "Authorization: Bearer <credential>"
// header. The scheme is case-insensitive (RFC 9110 §11.1); the credential has
// no spaces.
func bearer(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, cred, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || cred == "" || strings.ContainsAny(cred, " \t") {
		return "", false
	}
	return cred, true
}
