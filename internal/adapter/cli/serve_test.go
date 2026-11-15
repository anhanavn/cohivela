package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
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
		{"no TLS off loopback", config.Config{HTTPAddr: "0.0.0.0:8080"}, []string{"serve"}, ExitUsage,
			"invalid: httpapi.ParseSettings (rule=tls_required_off_loopback variable=COHIVELA_TLS_CERT_FILE)"},
		{"no database URL", config.Config{}, []string{"serve"}, ExitUsage, "variable=COHIVELA_DATABASE_URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), tt.cfg, tt.args, &stdout, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("exit %d, stderr %q, want %d and %q", code, stderr.String(), tt.code, tt.want)
			}
		})
	}
}

// TestIntegrationServeRefusesTheOwnerRole: a role that bypasses row-level
// security never gets a port (09 §9.2).
func TestIntegrationServeRefusesTheOwnerRole(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	cfg := config.Config{DatabaseURL: postgrestest.OwnerURL(t), HTTPAddr: "127.0.0.1:0"}
	code := Run(postgrestest.Context(t), cfg, []string{"serve"}, &stdout, &stderr)
	if code != ExitUsage || !strings.Contains(stderr.String(), "invalid: postgres.CheckAppRole (rule=role_is_owner_member)") {
		t.Errorf("exit %d, stderr %q, want the owner role refused", code, stderr.String())
	}
	if strings.Contains(stderr.String(), `"msg":"serving"`) {
		t.Error("the server started listening with the owner role")
	}
}

// TestIntegrationServeRunsAndStopsOnSignal starts the real command on a free
// loopback port, probes it, then cancels its context as SIGTERM does.
func TestIntegrationServeRunsAndStopsOnSignal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(postgrestest.Context(t))
	defer cancel()
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), HTTPAddr: "127.0.0.1:0"}
	logR, logW := io.Pipe()
	exit := make(chan int, 1)
	go func() {
		code := Run(ctx, cfg, []string{"serve"}, io.Discard, logW)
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
	if warn := next(); warn["level"] != "WARN" || !strings.Contains(fmt.Sprint(warn["msg"]), "COHIVELA_TRUSTED_PROXIES") {
		t.Errorf("first log line = %v, want the shared-address warning", warn)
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
	cancel()
	var msgs []any
	for m := range logLines {
		msgs = append(msgs, m["msg"])
	}
	if code := <-exit; code != ExitOK {
		t.Errorf("exit = %d, want 0 after a graceful stop", code)
	}
	if len(msgs) != 2 || msgs[0] != "shutting down" || msgs[1] != "stopped" {
		t.Errorf("shutdown log = %v, want shutting down, stopped", msgs)
	}
}
