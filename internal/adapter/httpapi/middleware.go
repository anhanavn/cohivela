package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// Limits of §9.7.
const (
	requestDeadline = 30 * time.Second
	maxInFlight     = 256
)

// record collects what the request's single log line reports. Layers below
// observe fill it in; it never holds a credential, a body or content.
type record struct {
	route     string // the matched pattern, never the raw path
	clientKey string // pre-authentication limiter key
	workspace uuid.UUID
	actor     uuid.UUID
	actorKind tenancy.Kind
	errKind   string
	reason    string    // internal reason of a 401 or a failed readiness check
	tokenID   uuid.UUID // the presented token's ID, which is not a secret
	internal  error     // the cause of a 500; only its type is logged
	sqlstate  string    // the 5-character SQLSTATE code of a 5xx the database caused, never content
}

type recordKey struct{}

// recordOf returns the request's record; a request outside observe gets a
// throwaway one, so handlers never check for nil.
func recordOf(ctx context.Context) *record {
	if rec, ok := ctx.Value(recordKey{}).(*record); ok {
		return rec
	}
	return &record{}
}

// statusWriter remembers the status for the log line.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// observe is the outermost layer: it gives the request an ID, recovers a
// panic as a 500, and writes one log line per request (§9.7). A panic after
// the response has started aborts the connection, so the client never takes
// a partial response for a complete one. The request ID
// is generated, never taken from the client, so a log line cannot be forged.
func (a *api) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := a.clock.Now()
		id := a.ids.New()
		rec := &record{}
		r = r.WithContext(context.WithValue(r.Context(), recordKey{}, rec))
		sw := &statusWriter{ResponseWriter: w}
		sw.Header().Set("X-Request-Id", id.String())
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v) // net/http's signal to abort the response silently
				}
				// The panic value may quote content; only the stack is logged.
				a.log.Error("panic", "request_id", id.String(), "route", rec.route, "stack", string(debug.Stack()))
				rec.internal = errPanic
				started := sw.status != 0
				if !started {
					fail(sw, r, errPanic)
				}
				a.logRequest(r, id, rec, sw.status, a.clock.Now().Sub(start))
				if started {
					panic(http.ErrAbortHandler)
				}
				return
			}
			a.logRequest(r, id, rec, sw.status, a.clock.Now().Sub(start))
		}()
		next.ServeHTTP(sw, r)
	})
}

var errPanic = errors.New("handler panicked")

func (a *api) logRequest(r *http.Request, id uuid.UUID, rec *record, status int, took time.Duration) {
	if status == 0 {
		status = http.StatusOK // the handler wrote nothing
	}
	attrs := []slog.Attr{
		slog.String("request_id", id.String()),
		slog.String("method", logMethod(r.Method)),
		slog.String("route", rec.route),
		slog.Int("status", status),
		slog.Int64("duration_ms", took.Milliseconds()),
	}
	if rec.workspace != uuid.Nil {
		attrs = append(attrs, slog.String("workspace_id", rec.workspace.String()))
	}
	if rec.actor != uuid.Nil {
		attrs = append(attrs, slog.String("actor_id", rec.actor.String()), slog.String("actor_kind", string(rec.actorKind)))
	}
	if rec.errKind != "" {
		attrs = append(attrs, slog.String("error", rec.errKind))
	}
	if rec.reason != "" {
		attrs = append(attrs, slog.String("failure_reason", rec.reason))
	}
	if rec.tokenID != uuid.Nil {
		attrs = append(attrs, slog.String("token_id", rec.tokenID.String()))
	}
	if rec.sqlstate != "" {
		attrs = append(attrs, slog.String("sqlstate", rec.sqlstate))
	}
	level := slog.LevelInfo
	switch {
	case status == http.StatusInternalServerError:
		level = slog.LevelError
		if rec.internal != nil {
			attrs = append(attrs, slog.String("cause_type", fmt.Sprintf("%T", rec.internal)))
		}
	case status > http.StatusInternalServerError:
		level = slog.LevelWarn
	}
	a.log.LogAttrs(r.Context(), level, "request", attrs...)
}

// logMethod keeps the method field a class: a client may send any token as
// the method, so anything but a standard method is logged as "other".
func logMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	default:
		return "other"
	}
}

// limit applies the in-flight cap, the request deadline, the body limit and
// the pre-authentication rate limit (§9.7). /healthz is exempt from the cap
// and the rate limit: it does no work, and a liveness probe must not fail
// because the server is busy.
func (a *api) limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			rec := recordOf(r.Context())
			select {
			case a.inFlight <- struct{}{}:
				defer func() { <-a.inFlight }()
			default:
				rec.route = routeRefused
				fail(w, r, errs.E(errs.Unavailable, "httpapi.limit", map[string]string{"rule": ruleOverloaded}, nil))
				return
			}
			rec.clientKey = limitKey(clientAddr(r, a.trusted))
			if !a.perClient.take(rec.clientKey) {
				rec.route = routeRefused
				fail(w, r, errRateLimited())
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestDeadline)
		defer cancel()
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// routeRefused is the logged route of a request refused before routing.
const routeRefused = "refused_before_routing"

func errRateLimited() error {
	return errs.E(errs.Unavailable, "httpapi.limit", map[string]string{"rule": ruleRateLimited}, nil)
}
