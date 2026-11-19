package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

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
	// the spacing of the lazy retries allows (§9.3). The attempt belongs to the
	// process, so it does not end with ctx, the request's.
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

// reasonRecentLoginRequired is the failure_reason of a person whose ID token
// verified but whose login is not recent enough for a step-up route (§9.3,
// §9.7). It is also the rule of that one 401's body (ruleRecentLoginRequired).
const reasonRecentLoginRequired = "recent_login_required"

// authTimeSkew is how far in the future an auth_time may be: the same 60
// seconds of clock skew that iat is allowed (§9.3).
const authTimeSkew = maxIDTokenIATSkew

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
// the path before next runs (§9.4). Every failure, including an unknown slug, is
// the same 401, except the limits of §9.7, a failure of the database or the
// server (unavailable, internal) and the 503 issuer_unavailable; the internal
// reason of a 401 goes only to the log. A request that authenticates is charged
// to its principal's limiter; only when that admits it does it get its
// pre-authentication token back, so a principal over its limit also spends its
// address's tokens and cannot drive authentication work without bound.
//
// Before authentication succeeds a failure keeps its own mapping only when it is
// a refusal of the credential, an outage or the end of the request (§9.4; see
// preAuthError).
//
// A route that is not noStepUp then asks for a recent login (requireStepUp),
// after all of that, so a failure to authenticate never shows the step-up rule.
// The ID token's auth_time is read here and goes no further: next gets the actor
// only (§9.4).
func (a *api) authed(need stepUpNeed, next workspaceHandler) http.Handler {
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
		var authTime time.Time // the zero time: none, or an agent token
		var err error
		switch kindOfCredential(raw) {
		case credentialAgentToken:
			actor, err = a.authenticateAgentToken(r, rec, raw)
		case credentialIDToken:
			actor, authTime, err = a.authenticateIDToken(r, rec, raw)
		default:
			rec.reason = reasonMalformedCredential
			err = errAuthenticationFailed()
		}
		if err != nil {
			fail(w, r, preAuthError(err))
			return
		}
		rec.workspace, rec.actor, rec.actorKind = actor.WorkspaceID, actor.PrincipalID, actor.Kind
		if !a.perPrincipal.take(actor.PrincipalID.String()) {
			fail(w, r, errRateLimited())
			return
		}
		a.perClient.refund(rec.clientKey)
		if need != noStepUp {
			if err = a.requireStepUp(rec, actor, authTime); err != nil {
				fail(w, r, err)
				return
			}
		}
		next(w, r, actor)
	})
}

// requireStepUp is the check of a step-up route (§9.3, §9.4): the services and
// their kind checks stay as they are, and this runs before any of them. Only a
// person can take a step-up operation, so any other kind is forbidden, and
// before auth_time is looked at. A person whose auth_time is missing (the zero
// time), older than the window or too far in the future gets errRecentLogin,
// which names no case: the log's reason is the same for all three.
func (a *api) requireStepUp(rec *record, actor tenancy.Actor, authTime time.Time) error {
	if err := tenancy.RequireKind("httpapi.requireStepUp", actor, tenancy.KindHuman); err != nil {
		return err
	}
	if !recentLogin(authTime, a.clock.Now(), a.stepUpMaxAge) {
		rec.reason = reasonRecentLoginRequired
		return errRecentLogin
	}
	return nil
}

// recentLogin reports whether a login at authTime is recent at now: present, not
// more than authTimeSkew ahead of now, and no older than maxAge. An age of
// exactly maxAge, and an auth_time exactly authTimeSkew ahead, pass.
func recentLogin(authTime, now time.Time, maxAge time.Duration) bool {
	// No auth_time claim. The age rule would refuse the zero time as well, because
	// Time.Sub saturates, but a missing claim is refused for what it is and not by
	// that side effect.
	if authTime.IsZero() {
		return false
	}
	return !authTime.After(now.Add(authTimeSkew)) && now.Sub(authTime) <= maxAge
}

// authInternalError marks an error that came up while a credential was being
// authenticated and is neither a refusal of the credential nor an outage. It
// is answered as internal (response), and its cause stays reachable, so the log
// line can carry the SQLSTATE and the type of the cause and nothing else. Its own
// text names no cause.
type authInternalError struct{ cause error }

func (authInternalError) Error() string { return "internal error while authenticating a credential" }

func (e authInternalError) Unwrap() error { return e.cause }

// preAuthError is the mapping of §9.4 before authentication succeeds: there the
// client may see only 401, the limits, unavailable and internal, because the
// caller may be a stranger. An error that is Unauthenticated (a refusal of the
// credential) or Unavailable (a database or an issuer that cannot serve), and an
// error that is not an errs.Error (the end of the request's own context, which
// response maps to the 503 deadline, or a bug, which it maps to 500) keep their
// mapping. Any other kind, such as the Forbidden of a grant that refuses the
// lookup of the credential (42501), the Invalid of a check constraint or a
// Conflict, is a bug or a broken deployment: its kind and details would tell the
// stranger about the database, so it becomes an authInternalError.
func preAuthError(err error) error {
	e, ok := errors.AsType[*errs.Error](err)
	if !ok || e.Kind == errs.Unauthenticated || e.Kind == errs.Unavailable {
		return err
	}
	return authInternalError{cause: err}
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
//
// It also returns the token's auth_time, which only a step-up route needs: the
// zero time when the token has none, and for every error.
func (a *api) authenticateIDToken(r *http.Request, rec *record, raw string) (tenancy.Actor, time.Time, error) {
	if a.verifier == nil { // no issuer configured: serve never runs like this
		rec.reason = reasonUnsupportedCredential
		return tenancy.Actor{}, time.Time{}, errAuthenticationFailed()
	}
	ctx := r.Context()
	if err := a.verifier.Available(ctx); err != nil {
		return tenancy.Actor{}, time.Time{}, a.issuerUnavailable(rec, err)
	}
	token, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		switch reason := idTokenFailureReason(err); reason {
		case "":
			// Not a refusal of the token: the request's own context ended, or a
			// bug. fail maps the first to a 503 deadline and the second to a 500;
			// neither shows or logs the text of err.
			return tenancy.Actor{}, time.Time{}, err
		case reasonIssuerUnavailable:
			return tenancy.Actor{}, time.Time{}, a.issuerUnavailable(rec, err)
		default:
			rec.reason = reason
			return tenancy.Actor{}, time.Time{}, errAuthenticationFailed()
		}
	}
	actor, err := a.svc.Tenancy.AuthenticateIdentity(ctx, r.PathValue("ws"), token.Issuer, token.Subject)
	if err != nil {
		rec.reason = tenancy.FailureReason(err)
		return tenancy.Actor{}, time.Time{}, err
	}
	return actor, token.AuthTime, nil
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
