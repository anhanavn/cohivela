package httpapi

import (
	"net/http"
	"strings"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// workspaceHandler serves a route under /v1/workspaces/{ws} for an
// authenticated actor.
type workspaceHandler func(w http.ResponseWriter, r *http.Request, actor tenancy.Actor)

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
			fail(w, r, errs.E(errs.Unauthenticated, "httpapi.authenticate", nil, nil))
			return
		}
		if !strings.HasPrefix(raw, "chv_") {
			// OIDC ID tokens are verified from the next work package on.
			rec.reason = "unsupported_credential"
			fail(w, r, errs.E(errs.Unauthenticated, "httpapi.authenticate", nil, nil))
			return
		}
		if id, _, ok := tenancy.ParseToken(raw); ok {
			rec.tokenID = id
		}
		actor, err := a.svc.Tenancy.AuthenticateToken(r.Context(), r.PathValue("ws"), raw)
		if err != nil {
			rec.reason = tenancy.FailureReason(err)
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
