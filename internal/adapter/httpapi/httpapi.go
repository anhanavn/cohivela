// Package httpapi is the HTTP adapter of server mode: the /v1 API of
// architecture/09-server-mode.md §9.4, with the limits, logging and shutdown
// of §9.7. It authenticates each request within the workspace named in its
// path and calls the same services as the CLI, so the services' authority
// checks apply unchanged.
//
// It never logs a credential, a request body or content, and its error
// documents never carry a cause.
package httpapi

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
)

// Rate limits of §9.7. Before authentication a client address may make 10
// requests per second; a request that authenticates is refunded there and
// charged to its principal instead, at 20 per second with bursts of 40. Each
// limiter keeps at most limiterKeys buckets.
const (
	perClientRate     = 10
	perPrincipalRate  = 20
	perPrincipalBurst = 40
	limiterKeys       = 65536
)

// Options are what the handler needs. Ready backs /readyz.
type Options struct {
	Services       *app.Services
	Ready          func(context.Context) error
	Logger         *slog.Logger
	Clock          clock.Clock
	IDs            ids.Generator
	TrustedProxies []netip.Prefix
}

type api struct {
	svc          *app.Services
	ready        func(context.Context) error
	log          *slog.Logger
	clock        clock.Clock
	ids          ids.Generator
	trusted      []netip.Prefix
	inFlight     chan struct{}
	perClient    *limiter
	perPrincipal *limiter
}

// NewHandler returns the API's handler with every layer of §9.7 applied.
func NewHandler(o Options) http.Handler { return newAPI(o).handler() }

func newAPI(o Options) *api {
	return &api{
		svc: o.Services, ready: o.Ready, log: o.Logger, clock: o.Clock, ids: o.IDs, trusted: o.TrustedProxies,
		inFlight:     make(chan struct{}, maxInFlight),
		perClient:    newLimiter(o.Clock, perClientRate, perClientRate, limiterKeys),
		perPrincipal: newLimiter(o.Clock, perPrincipalRate, perPrincipalBurst, limiterKeys),
	}
}

func (a *api) handler() http.Handler { return a.observe(a.limit(a.canonicalOnly(a.routes()))) }

// Timeouts of §9.7, and the time in-flight requests get to finish at shutdown.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10
	shutdownGrace     = 25 * time.Second
)

// Server runs a handler on a listener until its context ends.
type Server struct {
	handler http.Handler
	tls     *tls.Config
	log     *slog.Logger
	grace   time.Duration
}

// NewServer returns a server for h; tlsConfig nil means plain HTTP.
func NewServer(h http.Handler, tlsConfig *tls.Config, logger *slog.Logger) *Server {
	return &Server{handler: h, tls: tlsConfig, log: logger, grace: shutdownGrace}
}

// httpServer applies the timeouts and header cap of §9.7. Requests get
// base as their parent context.
func (s *Server) httpServer(base context.Context) *http.Server {
	return &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		TLSConfig:         s.tls,
		BaseContext:       func(net.Listener) context.Context { return base },
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
}

// Serve accepts connections on ln until ctx is done. Then it stops accepting,
// lets in-flight requests finish for up to 25 seconds, closes what is left and
// returns nil (§9.7). Requests do not inherit ctx's cancellation: a SIGTERM
// must not abort the requests it lets finish.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := s.httpServer(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	// The accept loop; it ends when Shutdown or Close is called below, and
	// done reports why.
	go func() {
		if s.tls != nil {
			done <- srv.ServeTLS(ln, "", "")
			return
		}
		done <- srv.Serve(ln)
	}()
	select {
	case err := <-done:
		return errs.E(errs.Unavailable, "httpapi.Serve", nil, err)
	case <-ctx.Done():
	}
	s.log.Info("shutting down", "grace_seconds", int(s.grace.Seconds()))
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.grace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		// Closing a connection cancels its requests' contexts, which stops
		// their database work.
		s.log.Warn("grace period over; closing remaining connections")
		_ = srv.Close()
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return errs.E(errs.Unavailable, "httpapi.Serve", nil, err)
	}
	return nil
}
