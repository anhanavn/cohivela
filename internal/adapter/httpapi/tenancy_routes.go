package httpapi

import (
	"net/http"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// The routes of principals, identities and tokens (09 §9.4). Each handler reads
// its request in the order of §9.4, calls the one service operation of its row
// and writes the CLI's --json document with status 200, whether the call is the
// first or a replay. A document that carries idempotency_key in the CLI carries
// the Idempotency-Key header here. Who may call a route is the service's check
// (03 §3.7); the step-up routes have already passed requireStepUp in authed.

func (a *api) listPrincipals(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	if _, err := queryParams(r); err != nil {
		fail(w, r, err)
		return
	}
	ps, err := a.svc.Tenancy.ListPrincipals(r.Context(), actor)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewPrincipals(ps))
}

func (a *api) addPrincipal(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.addPrincipal"
	var doc wire.AddPrincipalRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"handle", doc.Handle}, textField{"kind", doc.Kind})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	p, err := a.svc.Tenancy.AddPrincipal(r.Context(), actor, tenancy.AddPrincipalInput{
		Handle: doc.Handle, DisplayName: doc.DisplayName, Kind: tenancy.Kind(doc.Kind), IdempotencyKey: key,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewPrincipal(p, key))
}

// disablePrincipalError names, in an error of tenancy.DisablePrincipal, the
// field of the request: the service speaks of the principal's ID, which the
// client gave as the {handle} of the path (ADR-0018). Its other fields, reason
// and idempotency_key, are the request's own, and actor names the caller.
func disablePrincipalError(err error) error {
	return renameFields(err, map[string]string{"principal_id": "handle"})
}

func (a *api) disablePrincipal(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.disablePrincipal"
	var doc wire.DisablePrincipalRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"reason", doc.Reason})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	target, err := a.principalByHandle(r, actor, "handle", r.PathValue("handle"))
	if err != nil {
		fail(w, r, err)
		return
	}
	p, err := a.svc.Tenancy.DisablePrincipal(r.Context(), actor, tenancy.DisablePrincipalInput{
		PrincipalID: target.ID, Reason: doc.Reason, IdempotencyKey: key,
	})
	if err != nil {
		fail(w, r, disablePrincipalError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewPrincipal(p, key))
}

// linkIdentityError names, in an error of tenancy.LinkIdentity, the field of the
// request: the service speaks of the principal's ID, which the client gave as the
// {handle} of the path (ADR-0018). Its other fields, issuer, subject and
// idempotency_key, are the request's own, and actor names the caller.
func linkIdentityError(err error) error {
	return renameFields(err, map[string]string{"principal_id": "handle"})
}

func (a *api) linkIdentity(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.linkIdentity"
	var doc wire.LinkIdentityRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"issuer", doc.Issuer}, textField{"subject", doc.Subject})
	}
	if err == nil && doc.Issuer != a.issuer {
		// The server accepts only the configured issuer's tokens, so an identity of
		// another could never log in (09 §9.3). With no issuer configured a.issuer
		// is empty, which the issuer required above never is: every link is refused.
		// Nothing is written, and the issuer the client sent is not echoed.
		err = errs.InvalidField(op, "issuer", "issuer_mismatch")
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	target, err := a.principalByHandle(r, actor, "handle", r.PathValue("handle"))
	if err != nil {
		fail(w, r, err)
		return
	}
	i, err := a.svc.Tenancy.LinkIdentity(r.Context(), actor, tenancy.LinkIdentityInput{
		PrincipalID: target.ID, Issuer: doc.Issuer, Subject: doc.Subject, IdempotencyKey: key,
	})
	if err != nil {
		fail(w, r, linkIdentityError(err))
		return
	}
	writeJSON(w, http.StatusOK, wire.NewIdentity(i, key))
}

func (a *api) listTokens(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	if _, err := queryParams(r); err != nil {
		fail(w, r, err)
		return
	}
	ts, err := a.svc.Tenancy.ListTokens(r.Context(), actor)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewTokens(ts))
}

// issueTokenError names, in an error of tenancy.IssueToken, the field of the
// request document: the service speaks of the principal's ID, which the client
// gave as the handle of the token's holder (ADR-0018).
func issueTokenError(err error) error {
	return renameFields(err, map[string]string{"principal_id": "holder"})
}

func (a *api) issueToken(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	const op = "httpapi.issueToken"
	var doc wire.IssueTokenRequest
	key, err := readKeyed(r, &doc)
	if err == nil {
		err = requireText(op, textField{"holder", doc.Holder}, textField{"label", doc.Label})
	}
	in := tenancy.IssueTokenInput{Label: doc.Label, IdempotencyKey: key}
	if err == nil && doc.ExpiresIn != nil {
		in.ExpiresIn, err = wire.ParseLifetime(op, *doc.ExpiresIn)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	holder, err := a.principalByHandle(r, actor, "holder", doc.Holder)
	if err != nil {
		fail(w, r, err)
		return
	}
	in.PrincipalID = holder.ID
	t, err := a.svc.Tenancy.IssueToken(r.Context(), actor, in)
	if err != nil {
		fail(w, r, issueTokenError(err))
		return
	}
	// The secret is in this response and nowhere else: not in the log line, and
	// not in a replay, which the service answers without it (09 §9.3).
	writeJSON(w, http.StatusOK, wire.NewIssuedToken(t, key))
}

// revokeToken takes no key, since revoking is naturally idempotent, and no
// body (09 §9.4): the Idempotency-Key header is ignored.
func (a *api) revokeToken(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	id, err := pathUUID(r, "id", "token_id")
	if err == nil {
		_, err = queryParams(r)
	}
	if err == nil {
		err = requireNoBody(r)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	rev, err := a.svc.Tenancy.RevokeToken(r.Context(), actor, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewRevocation(rev))
}
