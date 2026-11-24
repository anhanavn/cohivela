package client

import (
	"crypto/tls"
	"net/http"
	"reflect"
	"testing"
	"time"
)

// The settings of the production transport and client, which an external test
// cannot see: a test server cannot tell TLS 1.2 chosen by the client from TLS 1.2
// chosen by the library's default.
func TestTheProductionTransportFollowsTheRulesOfTheDesign(t *testing.T) {
	t.Parallel()
	tr := newTransport()
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("TLS minimum version is not 1.2: %+v", tr.TLSClientConfig)
	}
	if tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.RootCAs != nil || tr.TLSClientConfig.VerifyPeerCertificate != nil ||
		tr.TLSClientConfig.VerifyConnection != nil {
		t.Errorf("the certificate check is changed: %+v", tr.TLSClientConfig)
	}
	if reflect.ValueOf(tr.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Errorf("the proxy is not the one of the environment")
	}
	for _, target := range []string{"http://127.0.0.1:8080/", "http://[::1]:8080/", "https://127.0.0.1:8443/"} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if proxy, err := tr.Proxy(req); proxy != nil || err != nil {
			t.Errorf("proxy for %s = %v, %v; want none: a loopback address goes through no proxy", target, proxy, err)
		}
	}
	if !tr.DisableKeepAlives {
		t.Errorf("connections are reused: net/http may then repeat a request")
	}
	if !tr.DisableCompression {
		t.Errorf("a compressed answer is decompressed before it is counted against its limit")
	}
}

func TestANewClientHasTheRulesOfTheDesign(t *testing.T) {
	t.Parallel()
	c, err := New(Config{ServerURL: "https://cohivela.example/", Workspace: "acme", Credential: "chv_x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.timeout != 45*time.Second {
		t.Errorf("timeout = %s, want 45s", c.timeout)
	}
	if c.http.Jar != nil {
		t.Errorf("the client has a cookie jar")
	}
	if c.http.Timeout != 0 {
		t.Errorf("the http.Client has a timeout of its own, which would make a timeout and a cancel look alike")
	}
	if _, ok := c.http.Transport.(*http.Transport); !ok {
		t.Errorf("transport = %T, want the production *http.Transport", c.http.Transport)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://other.example/", nil)
	if err := c.http.CheckRedirect(req, nil); err != http.ErrUseLastResponse {
		t.Errorf("CheckRedirect = %v, want http.ErrUseLastResponse: a redirect is never followed", err)
	}
	if c.base != "https://cohivela.example" {
		t.Errorf("base = %q, want the URL without its final slash", c.base)
	}
	for _, d := range []time.Duration{0, -time.Second} {
		c, err := New(Config{ServerURL: "https://cohivela.example", Workspace: "acme", Credential: "chv_x", Timeout: d})
		if err != nil || c.timeout != 45*time.Second {
			t.Errorf("a timeout of %s gives %v, %v; want 45s", d, c.timeout, err)
		}
	}
	c, err = New(Config{ServerURL: "https://cohivela.example", Workspace: "acme", Credential: "chv_x", Timeout: time.Second})
	if err != nil || c.timeout != time.Second {
		t.Errorf("a timeout of 1s gives %v, %v; want 1s", c.timeout, err)
	}
}
