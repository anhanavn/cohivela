package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// Valid values of the two OIDC variables `serve` requires (09 §9.3). Nothing
// contacts the issuer yet, so it need not exist.
const (
	testIssuer   = "https://issuer.example.com"
	testClientID = "cohivela-cli"
)

func TestServeChecksSettingsBeforeTheDatabase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  config.Config
		args []string
		code int
		want string
	}{
		{"arguments", config.Config{}, []string{"serve", "now"}, ExitUsage, "serve takes no arguments"},
		{"no issuer", config.Config{OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=required variable=COHIVELA_OIDC_ISSUER)"},
		{"no client ID", config.Config{OIDCIssuer: testIssuer}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=required variable=COHIVELA_OIDC_CLIENT_ID)"},
		{"issuer over plain http", config.Config{OIDCIssuer: "http://issuer.example.com", OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=malformed variable=COHIVELA_OIDC_ISSUER)"},
		{"step-up window too short", config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID, StepUpMaxAge: "30s"}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=out_of_range variable=COHIVELA_STEP_UP_MAX_AGE)"},
		{"no TLS off loopback", config.Config{HTTPAddr: "0.0.0.0:8080", OIDCIssuer: testIssuer, OIDCClientID: testClientID}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=tls_required_off_loopback variable=COHIVELA_TLS_CERT_FILE)"},
		{"no database URL", config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID}, []string{"serve"}, ExitUsage, "variable=COHIVELA_DATABASE_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), tt.cfg, tt.args, &stdout, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("exit %d, stderr %q, want %d and %q", code, stderr.String(), tt.code, tt.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// TestIntegrationServeRefusesTheOwnerRole: a role that bypasses row-level
// security never gets a port (09 §9.2).
func TestIntegrationServeRefusesTheOwnerRole(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	cfg := config.Config{DatabaseURL: postgrestest.OwnerURL(t), HTTPAddr: "127.0.0.1:0", OIDCIssuer: testIssuer, OIDCClientID: testClientID}
	code := Run(postgrestest.Context(t), cfg, []string{"serve"}, &stdout, &stderr)
	if code != ExitUsage || !strings.Contains(stderr.String(), "invalid: postgres.CheckAppRole (rule=role_is_owner_member)") {
		t.Errorf("exit %d, stderr %q, want the owner role refused", code, stderr.String())
	}
	if strings.Contains(stderr.String(), `"msg":"serving"`) {
		t.Error("the server started listening with the owner role")
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing", stdout.String())
	}
}

// TestIntegrationServeRunsAndStopsOnSignal starts the real command on a free
// loopback port, probes it, then cancels its context as SIGTERM does.
func TestIntegrationServeRunsAndStopsOnSignal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(postgrestest.Context(t))
	defer cancel()
	// Trusted proxies: each forwarded client then has its own rate-limit
	// bucket, which proves the setting reaches the limiter.
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0", TrustedProxies: "127.0.0.1",
		OIDCIssuer: testIssuer, OIDCClientID: testClientID}
	logR, logW := io.Pipe()
	var stdout bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		code := Run(ctx, cfg, []string{"serve"}, &stdout, logW)
		_ = logW.Close()
		exit <- code
	}()
	// The server blocks on its log writes, so a goroutine drains the pipe.
	logLines := make(chan map[string]any, 64)
	go func() {
		defer close(logLines)
		sc := bufio.NewScanner(logR)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				m = map[string]any{"unparsed": sc.Text()}
			}
			logLines <- m
		}
	}()
	next := func() map[string]any {
		t.Helper()
		select {
		case m, ok := <-logLines:
			if !ok {
				t.Fatal("log ended early")
			}
			return m
		case <-time.After(10 * time.Second):
			t.Fatal("no log line within 10s")
			return nil
		}
	}
	start := next()
	addr, _ := start["addr"].(string)
	if ts, _ := start["time"].(string); !strings.HasSuffix(ts, "Z") {
		t.Errorf("log time %q, want UTC", ts)
	}
	if start["msg"] != "serving" || start["tls"] != false || !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("first log line = %v, want serving on loopback without TLS", start)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
		}
		if line := next(); line["msg"] != "request" || line["route"] != "GET "+path {
			t.Errorf("log line = %v, want the request", line)
		}
	}
	// 12 requests from one TCP peer, forwarded for 12 clients: over the
	// per-address limit of 10 if the proxy were not trusted.
	for i := range 12 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+1))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("forwarded client %d: %d, want 200", i+1, resp.StatusCode)
		}
		next()
	}
	cancel()
	var msgs []any
	for m := range logLines {
		msgs = append(msgs, m["msg"])
	}
	if code := <-exit; code != ExitOK {
		t.Errorf("exit = %d, want 0 after a graceful stop", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing: logs go to stderr", stdout.String())
	}
	if len(msgs) != 2 || msgs[0] != "shutting down" || msgs[1] != "stopped" {
		t.Errorf("shutdown log = %v, want shutting down, stopped", msgs)
	}
}

func TestStartupWarnings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    httpapi.Settings
		want []string
	}{
		{"TLS", httpapi.Settings{TLS: &tls.Config{MinVersion: tls.VersionTLS12}}, nil},
		{"plain HTTP opt-in", httpapi.Settings{PlaintextOptIn: true}, []string{warnPlaintext}},
		{"loopback without proxies", httpapi.Settings{}, []string{warnSharedAddress}},
		{"loopback with proxies", httpapi.Settings{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := startupWarnings(tt.s); !slices.Equal(got, tt.want) {
				t.Errorf("startupWarnings = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNewLoggerAppliesTheLevelAndWritesUTC(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := newLogger(&buf, slog.LevelWarn)
	logger.Info("hidden")
	logger.Warn("shown")
	if strings.Contains(buf.String(), "hidden") || !strings.Contains(buf.String(), "shown") {
		t.Errorf("log = %q, want only the warning at level warn", buf.String())
	}
	// The local zone of a runner may be UTC, so the conversion is checked
	// on a fixed non-UTC instant.
	a := utcTime(nil, slog.Time(slog.TimeKey, time.Date(2026, 1, 1, 7, 0, 0, 0, time.FixedZone("ICT", 7*3600))))
	if got := a.Value.Time(); got.Location() != time.UTC || got.Hour() != 0 {
		t.Errorf("utcTime = %v, want 00:00 UTC", got)
	}
	if b := utcTime([]string{"group"}, slog.Time(slog.TimeKey, time.Unix(0, 0).In(time.FixedZone("X", 3600)))); b.Value.Time().Location() == time.UTC {
		t.Error("utcTime changed a nested time attribute")
	}
}
