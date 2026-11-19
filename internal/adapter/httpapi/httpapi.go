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
	"github.com/anhanavn/cohivela/internal/platform/config"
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
	// OIDCIssuer and OIDCClientID are the settings of the same names (§9.3):
	// the one issuer whose ID tokens are accepted, and their audience. With no
	// issuer the handler accepts agent tokens only and answers an ID token with
	// 401; serve always sets both.
	OIDCIssuer   string
	OIDCClientID string
	// OIDCTransport carries the server's requests to the issuer. Nil is the
	// production transport: the system's root certificates and TLS 1.2 or later.
	// Tests give the transport of their fake issuer. There is no other way to
	// choose the certificates the issuer is checked against, and none to skip
	// verification.
	OIDCTransport http.RoundTripper
	// StepUpMaxAge is how old an ID token's auth_time may be for a step-up
	// operation (§9.3); an age of exactly this passes. serve sets it from
	// COHIVELA_STEP_UP_MAX_AGE, within 1m to 60m. Left at zero it admits only an
	// auth_time from now to 60 seconds ahead (the allowed clock skew), never a
	// past login.
	StepUpMaxAge time.Duration
}

type api struct {
	svc          *app.Services
	ready        func(context.Context) error
	log          *slog.Logger
	clock        clock.Clock
	ids          ids.Generator
	trusted      []netip.Prefix
	issuer       string          // COHIVELA_OIDC_ISSUER; "" when none is configured
	verifier     idTokenVerifier // nil: no issuer configured
	stepUpMaxAge time.Duration
	inFlight     chan struct{}
	perClient    *limiter
	perPrincipal *limiter
}

// NewHandler returns the API's handler with every layer of §9.7 applied. ctx is
// the process's context, as for New.
func NewHandler(ctx context.Context, o Options) http.Handler { return newAPI(ctx, o).handler() }

func newAPI(ctx context.Context, o Options) *api {
	a := &api{
		svc: o.Services, ready: o.Ready, log: o.Logger, clock: o.Clock, ids: o.IDs, trusted: o.TrustedProxies,
		issuer: o.OIDCIssuer, stepUpMaxAge: o.StepUpMaxAge,
		inFlight:     make(chan struct{}, maxInFlight),
		perClient:    newLimiter(o.Clock, perClientRate, perClientRate, limiterKeys),
		perPrincipal: newLimiter(o.Clock, perPrincipalRate, perPrincipalBurst, limiterKeys),
	}
	if o.OIDCIssuer != "" {
		a.verifier = newOIDCVerifier(ctx, o.OIDCIssuer, o.OIDCClientID, o.Clock, o.OIDCTransport, o.Logger)
	}
	return a
}

// API is the HTTP API before it serves: its handler, and the one start-up step
// that needs the issuer. Use NewHandler when there is no such step.
type API struct{ a *api }

// New returns the API for o. ctx is the process's context (serve's signal
// context), never a request's: the OIDC verifier keeps its values, without its
// cancellation, for the key set and the lazy discovery attempts, which outlive
// every request (see oidcVerifier.process).
func New(ctx context.Context, o Options) *API { return &API{a: newAPI(ctx, o)} }

// Handler returns the API's handler with every layer of §9.7 applied.
func (x *API) Handler() http.Handler { return x.a.handler() }

// DiscoverIssuer reads the issuer's discovery document now (§9.3). ctx ends the
// read: serve passes its signal context with the start timeout. It returns
// nil when the document is usable, and then ID tokens can be verified. Its two
// failures differ in what serve does with them: errs.Unavailable when the issuer
// cannot be reached, which the server survives (it retries when an ID token needs
// it), and errs.Invalid when a document was fetched that cannot be used (an
// issuer that differs, no allowed algorithm, a jwks_uri that is not https),
// which is a configuration error. Neither error prints the text of its cause.
func (x *API) DiscoverIssuer(ctx context.Context) error {
	const op = "httpapi.DiscoverIssuer"
	if x.a.verifier == nil {
		return invalidSetting(config.EnvOIDCIssuer, "required")
	}
	err := x.a.verifier.Discover(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errIssuerUnusable):
		return errs.E(errs.Invalid, op, map[string]string{"variable": config.EnvOIDCIssuer, "rule": discoveryRule(err)}, err)
	default:
		// reason says what failed (request_failed, http_status): a fixed word
		// for the operator's log, never the text of the cause.
		return errs.E(errs.Unavailable, op, map[string]string{"rule": ruleIssuerUnavailable, "reason": discoveryRule(err)}, err)
	}
}

func (a *api) handler() http.Handler { return a.handlerFor(a.routeTable()) }

// handlerFor is handler for the routes of table. It is the one seam tests use to
// mount a route the production table does not have; nothing but handler calls
// it outside tests.
func (a *api) handlerFor(table []route) http.Handler {
	return a.observe(a.limit(a.canonicalOnly(a.mux(table))))
}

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
