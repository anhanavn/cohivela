package cli

import (
	"context"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/ids"
)

// startTimeout bounds connecting to the database and the start-up checks.
const startTimeout = 10 * time.Second

// serve runs the HTTP API until ctx ends (SIGTERM or Ctrl-C), then shuts down
// gracefully and closes the pool (architecture/09-server-mode.md §9.2, §9.7).
// The settings are checked before the database is touched; the database role
// and the schema are checked before the port is opened. Logs are JSON lines
// on stderr.
func serve(ctx context.Context, cfg config.Config, args []string, stderr io.Writer) error {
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

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", settings.Addr)
	if err != nil {
		return errs.E(errs.Unavailable, "cli.serve", map[string]string{"variable": config.EnvHTTPAddr, "rule": "cannot_listen"}, err)
	}
	for _, msg := range startupWarnings(settings) {
		logger.Warn(msg)
	}
	logger.Info("serving", "addr", ln.Addr().String(), "tls", settings.TLS != nil)
	h := httpapi.NewHandler(httpapi.Options{
		Services: svc, Ready: svc.Ready, Logger: logger,
		Clock: clock.System{}, IDs: ids.UUIDv7{}, TrustedProxies: settings.TrustedProxies,
	})
	if err := httpapi.NewServer(h, settings.TLS, logger).Serve(ctx, ln); err != nil {
		return err
	}
	logger.Info("stopped")
	return nil
}

// Warnings logged at every start (09 §9.2, §9.10).
const (
	warnPlaintext     = "serving plain HTTP on a non-loopback address (COHIVELA_HTTP_ALLOW_PLAINTEXT=1): credentials cross the network unencrypted unless a proxy terminates TLS"
	warnSharedAddress = "plain HTTP on loopback without COHIVELA_TRUSTED_PROXIES: behind a reverse proxy every client shares one rate-limit address"
)

func startupWarnings(s httpapi.Settings) []string {
	switch {
	case s.PlaintextOptIn:
		return []string{warnPlaintext}
	case s.TLS == nil && len(s.TrustedProxies) == 0:
		return []string{warnSharedAddress}
	default:
		return nil
	}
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
