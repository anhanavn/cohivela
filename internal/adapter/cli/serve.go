package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
)

// startTimeout bounds connecting to the database and the start-up checks, and
// the start-up read of the issuer's discovery document, each with its own
// timer.
const startTimeout = 10 * time.Second

// serveDeps are what serve takes from its caller besides the configuration. The
// command passes the zero value; tests pass the clock they move and the
// transport of their fake issuer. They are not settings: there is no variable
// that skips verification or chooses the certificates the issuer is checked
// against.
type serveDeps struct {
	clock         clock.Clock       // nil: the system clock
	oidcTransport http.RoundTripper // nil: the system's roots, TLS 1.2 or later
}

// serve runs the HTTP API until ctx ends (SIGTERM or Ctrl-C), then shuts down
// gracefully and closes the pool (architecture/09-server-mode.md §9.2, §9.7).
// The settings are checked before the database is touched; the database role
// and the schema, and then the issuer's discovery document, are checked before
// the port is opened. Logs are JSON lines on stderr.
func serve(ctx context.Context, cfg config.Config, args []string, stderr io.Writer) error {
	return runServe(ctx, cfg, args, stderr, serveDeps{})
}

// runServe is serve with the parts a test replaces.
func runServe(ctx context.Context, cfg config.Config, args []string, stderr io.Writer, deps serveDeps) error {
	if len(args) != 0 {
		return usageError("serve takes no arguments")
	}
	settings, err := httpapi.ParseSettings(cfg)
	if err != nil {
		return err
	}
	logger := newLogger(stderr, settings.LogLevel)

	startCtx, cancel := context.WithTimeout(ctx, startTimeout)
	svc, err := app.NewServer(startCtx, cfg)
	cancel()
	if err != nil {
		return err
	}
	defer svc.Close()

	var clk clock.Clock = clock.System{}
	if deps.clock != nil {
		clk = deps.clock
	}
	api := httpapi.New(ctx, httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: logger,
		Clock: clk, IDs: ids.UUIDv7{}, TrustedProxies: settings.TrustedProxies,
		OIDCIssuer: settings.OIDCIssuer, OIDCClientID: settings.OIDCClientID, OIDCTransport: deps.oidcTransport,
		StepUpMaxAge: settings.StepUpMaxAge,
	})
	// Before the port is opened, so a document that cannot be used never serves.
	if err := discoverIssuer(ctx, api, logger); err != nil {
		return err
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.Addr)
	if err != nil {
		return errs.E(errs.Unavailable, "cli.serve", map[string]string{"variable": config.EnvHTTPAddr, "rule": "cannot_listen"}, err)
	}
	for _, msg := range startupWarnings(settings) {
		logger.Warn(msg)
	}
	logger.Info("serving", "addr", ln.Addr().String(), "tls", settings.TLS != nil)
	if err := httpapi.NewServer(api.Handler(), settings.TLS, logger).Serve(ctx, ln); err != nil {
		return err
	}
	logger.Info("stopped")
	return nil
}

// discoverIssuer reads the issuer's discovery document once, within the start
// timeout (09 §9.3). An issuer that cannot be reached is a warning: the server
// starts, /readyz does not depend on the issuer, and ID tokens get a 503 until
// a retry that an ID token triggers succeeds. A document that was fetched but
// cannot be used is the error that ends the start: errs.Invalid.
//
// ctx is the process's context, and the timeout and a signal end the read of
// the document. What the read builds, the verifier's key set, does not run on
// it: the verifier keeps the context that httpapi.New was given, without its
// cancellation, for the key set and every later fetch.
func discoverIssuer(ctx context.Context, api *httpapi.API, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	err := api.DiscoverIssuer(ctx)
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*errs.Error](err); ok && e.Kind == errs.Unavailable {
		logger.Warn(warnIssuerUnreachable, "reason", e.Detail["reason"])
		return nil
	}
	return err
}

// Warnings logged at every start (09 §9.2, §9.3, §9.10).
const (
	warnIssuerUnreachable = "issuer discovery failed at start: ID tokens get 503 until it succeeds; retrying when an ID token needs it"

	warnPlaintext     = "serving plain HTTP on a non-loopback address (COHIVELA_HTTP_ALLOW_PLAINTEXT=1): credentials cross the network unencrypted unless a proxy terminates TLS"
	warnSharedAddress = "plain HTTP without COHIVELA_TRUSTED_PROXIES: behind a reverse proxy or a NAT every client shares one rate-limit address"
)

// startupWarnings are the warnings for settings s, in the order they are
// logged. They concern plain HTTP, so TLS gets none. The two do not exclude each
// other: plain HTTP off loopback by opt-in gets the first, and plain HTTP
// without trusted proxies, on or off loopback, gets the second.
func startupWarnings(s httpapi.Settings) []string {
	if s.TLS != nil {
		return nil
	}
	var warnings []string
	if s.PlaintextOptIn {
		warnings = append(warnings, warnPlaintext)
	}
	if len(s.TrustedProxies) == 0 {
		warnings = append(warnings, warnSharedAddress)
	}
	return warnings
}

// newLogger is the server's one logger: JSON lines on w at level, in UTC.
func newLogger(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: utcTime}))
}

// utcTime writes log timestamps in UTC, like every other instant (GO-TIME-02).
func utcTime(groups []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey && len(groups) == 0 && a.Value.Kind() == slog.KindTime {
		a.Value = slog.TimeValue(a.Value.Time().UTC())
	}
	return a
}
