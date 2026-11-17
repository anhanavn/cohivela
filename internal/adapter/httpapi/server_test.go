package httpapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// startServer runs s on a fresh loopback listener and returns its address,
// the cancel that starts the shutdown, and the channel Serve's result arrives on.
func startServer(t *testing.T, s *Server) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	return ln.Addr().String(), cancel, done
}

func discardLogger() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// within waits for ch with a deadline, so a hung server fails the test.
func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

var testClient = &http.Client{Timeout: 10 * time.Second}

func TestServeLetsInFlightRequestsFinishOnShutdown(t *testing.T) {
	t.Parallel()
	started, release := make(chan struct{}), make(chan struct{})
	reqCtxErr := make(chan error, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		reqCtxErr <- r.Context().Err()
		_, _ = io.WriteString(w, "finished")
	})
	addr, cancel, done := startServer(t, NewServer(h, nil, discardLogger()))

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := testClient.Get("http://" + addr + "/")
		if err != nil {
			got <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- result{string(b), err}
	}()
	within(t, started, "the request to start")
	cancel() // SIGTERM
	// New connections are refused once shutdown has begun; poll until then.
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("new connections were still accepted 10s after the shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("Serve returned %v while a request was in flight", err)
	default:
	}
	close(release)
	if r := within(t, got, "the in-flight response"); r.err != nil || r.body != "finished" {
		t.Errorf("in-flight request = (%q, %v), want it finished", r.body, r.err)
	}
	if err := within(t, reqCtxErr, "the handler"); err != nil {
		t.Errorf("request context was canceled by the shutdown signal: %v", err)
	}
	if err := within(t, done, "Serve to return"); err != nil {
		t.Errorf("Serve = %v, want nil after a graceful shutdown", err)
	}
}

func TestServeClosesWhatIsLeftAfterTheGracePeriod(t *testing.T) {
	t.Parallel()
	started, canceled := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done(): // closing the connection cancels it
			close(canceled)
		case <-time.After(30 * time.Second):
		}
	})
	s := NewServer(h, nil, discardLogger())
	s.grace = 50 * time.Millisecond
	addr, cancel, done := startServer(t, s)
	// The client waits longer than the test, so only the server's Close can
	// cancel the request.
	clientCtx, clientCancel := context.WithTimeout(context.Background(), time.Minute)
	defer clientCancel()
	go func() {
		req, err := http.NewRequestWithContext(clientCtx, http.MethodGet, "http://"+addr+"/", nil)
		if err != nil {
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	within(t, started, "the request to start")
	cancel()
	if err := within(t, done, "Serve to return"); err != nil {
		t.Errorf("Serve = %v, want nil", err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the leftover request was not canceled after the grace period")
	}
}

func TestServerAppliesTheLimitsOfSection97(t *testing.T) {
	t.Parallel()
	srv := NewServer(http.NotFoundHandler(), nil, discardLogger()).httpServer(context.Background())
	if srv.ReadHeaderTimeout != 10*time.Second || srv.ReadTimeout != 30*time.Second || srv.WriteTimeout != 60*time.Second ||
		srv.IdleTimeout != 120*time.Second || srv.MaxHeaderBytes != 64<<10 || srv.BaseContext == nil || srv.ErrorLog == nil {
		t.Errorf("server = %+v, want the §9.7 timeouts, a 64 KiB header cap, a base context and an error log", srv)
	}
}

func TestServeReportsAListenerFailure(t *testing.T) {
	t.Parallel()
	ln := listen(t)
	_ = ln.Close()
	err := NewServer(http.NotFoundHandler(), nil, discardLogger()).Serve(context.Background(), ln)
	if errs.KindOf(err) != errs.Unavailable {
		t.Errorf("Serve on a closed listener = %v, want unavailable", err)
	}
}

func TestServeSpeaksTLSWithTheConfiguredPair(t *testing.T) {
	t.Parallel()
	certFile, keyFile := keyPair(t)
	settings, err := ParseSettings(withOIDC(config.Config{HTTPAddr: "0.0.0.0:1", TLSCertFile: certFile, TLSKeyFile: keyFile}))
	if err != nil {
		t.Fatal(err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "secure") })
	addr, _, _ := startServer(t, NewServer(h, settings.TLS, discardLogger()))

	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pemBytes)
	_, port, _ := net.SplitHostPort(addr)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	resp, err := client.Get("https://localhost:" + port + "/")
	if err != nil {
		t.Fatalf("HTTPS request: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "secure" || resp.TLS == nil {
		t.Errorf("response = %q over TLS=%v", b, resp.TLS != nil)
	}
	// Plain HTTP to the TLS port is refused before any handler runs.
	resp, err = testClient.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("plain HTTP to the TLS port: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plain HTTP to the TLS port = %d, want 400", resp.StatusCode)
	}
}
