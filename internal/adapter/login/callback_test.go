package login

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestStartCallbackListensOnTheLoopbackAddressOnly(t *testing.T) {
	t.Parallel()
	c, err := startCallback(0, "state")
	if err != nil {
		t.Fatalf("startCallback = %v", err)
	}
	defer c.close(t.Context())
	tcp, ok := c.ln.Addr().(*net.TCPAddr)
	if !ok || !tcp.IP.Equal(net.ParseIP("127.0.0.1")) || tcp.Port == 0 {
		t.Fatalf("listener address = %v, want 127.0.0.1 and a port", c.ln.Addr())
	}
	if want := "http://127.0.0.1:" + strconv.Itoa(tcp.Port) + "/callback"; c.redirectURI() != want {
		t.Errorf("redirect URI = %q, want %q: localhost is not used (RFC 8252 §8.3)", c.redirectURI(), want)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(tcp.Port)), time.Second); err == nil {
		_ = conn.Close()
		t.Error("the listener answers on ::1")
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("no interface addresses to try: %v", err)
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil || ipnet.IP.IsLoopback() {
			continue
		}
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(ipnet.IP.String(), strconv.Itoa(tcp.Port)), time.Second); err == nil {
			_ = conn.Close()
			t.Errorf("the listener answers on %s, which is not the loopback address", ipnet.IP)
		}
	}
}

func TestStartCallbackLimitsWhatItReads(t *testing.T) {
	t.Parallel()
	c, err := startCallback(0, "state")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close(t.Context())
	if c.srv.ReadHeaderTimeout != 5*time.Second || c.srv.ReadTimeout != 5*time.Second || c.srv.MaxHeaderBytes != 16<<10 {
		t.Errorf("limits = header timeout %v, read timeout %v, header bytes %d, want 5s, 5s and 16 KiB",
			c.srv.ReadHeaderTimeout, c.srv.ReadTimeout, c.srv.MaxHeaderBytes)
	}
}

func TestCallbackRefusesRequestHeadersOverTheLimitAndGoesOn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := boundedContext(t)
	ch := f.start(ctx)
	cb := f.browse(ctx, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cb.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Pad", strings.Repeat("p", 64<<10))
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("a request with 64 KiB of headers was the answer: status %d", resp.StatusCode)
		}
	} // the server may also reset the connection: either way nothing was answered
	select {
	case o := <-ch:
		t.Fatalf("the login ended with %v: a request that is not the answer must not end it", o.err)
	default:
	}
	f.call(ctx, http.MethodGet, cb, "")
	if o := f.wait(ch); o.err != nil {
		t.Fatalf("Run = %v, want the login of the real answer", o.err)
	}
}

func TestStartCallbackReportsAPortThatIsTaken(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port
	_, err = startCallback(port, "state")
	wantError(t, err, errs.Unavailable, RuleCannotListen)
	requireNoSecret(t, err, nil, strconv.Itoa(port), "127.0.0.1")
}

func TestCallbackAwaitEndsWhenTheListenerFailsByItself(t *testing.T) {
	t.Parallel()
	c, err := startCallback(0, "state")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ln.Close(); err != nil { // what an accept error that cannot be retried amounts to
		t.Fatal(err)
	}
	_, err = c.await(boundedContext(t), time.Minute)
	wantError(t, err, errs.Unavailable, RuleCannotListen)
	c.close(boundedContext(t)) // still returns
}

func TestCallbackCloseReturnsAtOnceWhenTheContextIsDone(t *testing.T) {
	t.Parallel()
	c, err := startCallback(0, "state")
	if err != nil {
		t.Fatal(err)
	}
	// A connection that sends nothing: a graceful stop would wait for it.
	conn, err := net.Dial("tcp", c.host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() { c.close(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(testBound):
		t.Fatal("close did not return")
	}
	if !closedPort(c.host) {
		t.Error("the listener is still open")
	}
}

func TestCallbackGivesTheResponseOfTheAnswerTimeToReachTheBrowser(t *testing.T) {
	t.Parallel()
	c, err := startCallback(0, wantState)
	if err != nil {
		t.Fatal(err)
	}
	ctx := boundedContext(t)
	u := &url.URL{Scheme: "http", Host: c.host, Path: "/callback", RawQuery: "state=" + wantState + "&code=c"}
	pageCh := make(chan page, 1)
	go func() {
		p, _ := get(ctx, http.MethodGet, u.String(), "")
		pageCh <- p
	}()
	if _, err := c.await(ctx, testBound); err != nil {
		t.Fatalf("await = %v", err)
	}
	c.close(ctx) // right after the answer, as Run does when it refuses the answer at once
	p := <-pageCh
	if p.status != http.StatusOK || p.body != pageAnswered {
		t.Errorf("the browser got %d %q, want the page of the answer: closing must not cut it", p.status, p.body)
	}
}
