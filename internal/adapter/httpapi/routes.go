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

// routes registers every route of §9.4 built so far. Patterns are Go
// ServeMux patterns; the route pattern, not the path, is what is logged.
func (a *api) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("GET /readyz", a.readyz)
	mux.Handle("GET /v1/workspaces/{ws}/me", a.authed(a.me))
	// Any other path under a workspace authenticates first, so an unknown
	// route tells an unauthenticated caller nothing (§9.4). The pattern
	// without the final slash keeps the mux from redirecting to it.
	mux.Handle("/v1/workspaces/{ws}", a.authed(a.noRoute))
	mux.Handle("/v1/workspaces/{ws}/", a.authed(a.noRoute))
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
// probe is unauthenticated, so the reason goes only to the log line.
func (a *api) readyz(w http.ResponseWriter, r *http.Request) {
	rec := recordOf(r.Context())
	rec.route = r.Pattern
	if err := a.ready(r.Context()); err != nil {
		rec.errKind = string(errs.Unavailable)
		rec.reason = "not_ready"
		if e, ok := errors.AsType[*errs.Error](err); ok && e.Detail["rule"] != "" {
			rec.reason = e.Detail["rule"]
		}
		writeJSON(w, http.StatusServiceUnavailable, wire.NewError(string(errs.Unavailable), "not ready", nil))
		return
	}
	writeJSON(w, http.StatusOK, status{Status: "ok"})
}

func (a *api) me(w http.ResponseWriter, r *http.Request, actor tenancy.Actor) {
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
