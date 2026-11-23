package httpapi

import (
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// stepUpNeed says what a route asks of its caller beyond authentication: either
// nothing, or a recent interactive login, which is what 03 §3.7 calls a step-up
// operation (§9.3). The zero value is stepUp, so a route that does not say gets
// the stricter rule; a looser one has to be written out.
type stepUpNeed int

const (
	stepUp   stepUpNeed = iota // a person who logged in recently (authed.requireStepUp)
	noStepUp                   // any authenticated principal
)

// route is one entry of the table of workspace routes: a ServeMux pattern, what
// it needs and the handler that runs once authed has let the request through.
type route struct {
	pattern string
	need    stepUpNeed
	handler workspaceHandler
}

// routeTable is the whole table of routes under /v1/workspaces/{ws} of §9.4, the
// routes of its table and then the two catch-alls for a path that matches none.
// Each says its step-up need: the step-up operations of 03 §3.7 say stepUp, and
// every other route says noStepUp in so many words. Tests mount a step-up route
// of their own through handlerFor and never through this table.
func (a *api) routeTable() []route {
	const ws = "/v1/workspaces/{ws}"
	return []route{
		{"GET " + ws + "/me", noStepUp, a.me},
		{"GET " + ws + "/principals", noStepUp, a.listPrincipals},
		{"POST " + ws + "/principals", stepUp, a.addPrincipal},
		{"POST " + ws + "/principals/{handle}/disable", stepUp, a.disablePrincipal},
		{"POST " + ws + "/principals/{handle}/identities", stepUp, a.linkIdentity},
		{"GET " + ws + "/tokens", noStepUp, a.listTokens},
		{"POST " + ws + "/tokens", stepUp, a.issueToken},
		{"POST " + ws + "/tokens/{id}/revoke", stepUp, a.revokeToken},
		{"POST " + ws + "/tasks", noStepUp, a.createTask},
		{"GET " + ws + "/tasks/{id}", noStepUp, a.getTask},
		{"POST " + ws + "/tasks/{id}/transitions", noStepUp, a.transitionTask},
		{"POST " + ws + "/tasks/{id}/subjects", noStepUp, a.addTaskSubject},
		{"GET " + ws + "/tasks/{id}/brief", noStepUp, a.getBrief},
		{"POST " + ws + "/decisions/{subject}/revisions", noStepUp, a.proposeRevision},
		{"GET " + ws + "/decisions/{subject}", noStepUp, a.showDecision},
		{"POST " + ws + "/decisions/{subject}/revisions/{n}/decision", stepUp, a.decideRevision},
		{"POST " + ws + "/decisions/{subject}/dependencies", stepUp, a.declareDependency},
		{"POST " + ws + "/dependencies/{key}/versions", noStepUp, a.recordVersion},
		{"POST " + ws + "/decisions/{subject}/validations", stepUp, a.recordValidation},
		{"POST " + ws + "/revalidation/scan", noStepUp, a.scanRevalidation},
		{"GET " + ws + "/revalidation/items", noStepUp, a.listRevalidationItems},
		// Any other path under a workspace authenticates first, so an unknown
		// route tells an unauthenticated caller nothing (§9.4). The pattern
		// without the final slash keeps the mux from redirecting to it.
		{ws, noStepUp, a.noRoute},
		{ws + "/", noStepUp, a.noRoute},
	}
}

// mux registers the unauthenticated probes and every route of table, each
// behind authed with its need. Patterns are Go ServeMux patterns; the route
// pattern, not the path, is what is logged.
func (a *api) mux(table []route) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("GET /readyz", a.readyz)
	for _, rt := range table {
		mux.Handle(rt.pattern, a.authed(rt.need, rt.handler))
	}
	mux.HandleFunc("/", a.notFound)
	return mux
}

// canonicalOnly answers a non-canonical path ("//", ".", "..") with the JSON
// not_found itself, the same for every slug, instead of letting the mux
// redirect it without authentication or the API's headers. It reads the
// escaped path, as the mux does: a percent-encoded key is one segment, so
// "a%2F%2Fb" or "docs%2F..%2Fx" is canonical.
func (a *api) canonicalOnly(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isCanonical(r.URL.EscapedPath()) {
			a.notFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// isCanonical reports whether p is what path.Clean makes of it, keeping a
// final slash: the paths the mux serves without a redirect.
func isCanonical(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	c := path.Clean(p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c == p
}

// status is the body of /healthz and /readyz: no data (§9.4).
type status struct {
	Status string `json:"status"`
}

func (a *api) healthz(w http.ResponseWriter, r *http.Request) {
	recordOf(r.Context()).route = r.Pattern
	writeJSON(w, http.StatusOK, status{Status: "ok"})
}

// readyz checks the database and the schema. The body names no reason: the
// probe is unauthenticated, so the reason goes only to the log line, with the
// SQLSTATE when the database caused the failure.
func (a *api) readyz(w http.ResponseWriter, r *http.Request) {
	rec := recordOf(r.Context())
	rec.route = r.Pattern
	if err := a.ready(r.Context()); err != nil {
		rec.errKind = string(errs.Unavailable)
		rec.reason = "not_ready"
		if e, ok := errors.AsType[*errs.Error](err); ok && e.Detail["rule"] != "" {
			rec.reason = e.Detail["rule"]
		}
		rec.sqlstate = sqlStateOf(err)
		writeErrorJSON(w, http.StatusServiceUnavailable, wire.NewError(string(errs.Unavailable), "not ready", nil))
		return
	}
	writeJSON(w, http.StatusOK, status{Status: "ok"})
}

func (a *api) me(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
	if _, err := queryParams(r); err != nil { // the route lists no parameter (§9.4)
		fail(w, r, err)
		return
	}
	p, err := a.svc.Tenancy.Self(r.Context(), actor)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.NewMe(r.PathValue("ws"), p))
}

func (a *api) noRoute(w http.ResponseWriter, r *http.Request, _ tenancy.Actor) {
	fail(w, r, errs.E(errs.NotFound, "httpapi.route", map[string]string{"rule": "no_such_route"}, nil))
}

func (a *api) notFound(w http.ResponseWriter, r *http.Request) {
	recordOf(r.Context()).route = "unmatched"
	fail(w, r, errs.E(errs.NotFound, "httpapi.route", map[string]string{"rule": "no_such_route"}, nil))
}
