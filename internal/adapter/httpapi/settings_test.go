package httpapi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// keyPair writes a self-signed certificate and its key to a temporary
// directory and returns their paths.
func keyPair(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "cohivela-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

// canaryValue stands for a configuration value; no error may quote it.
const canaryValue = "canary-setting-73"

func TestParseSettingsAllowsPlainHTTPOnlyOnLoopbackOrWithOptIn(t *testing.T) {
	t.Parallel()
	cert, key := keyPair(t)
	tests := []struct {
		name      string
		cfg       config.Config
		plain     bool // TLS == nil
		optIn     bool
		variable  string // "" means no error
		rule      string
		wantAddr  string
		tlsLoaded bool
	}{
		{name: "default address", cfg: config.Config{}, plain: true, wantAddr: DefaultAddr},
		{name: "IPv4 loopback", cfg: config.Config{HTTPAddr: "127.3.2.1:9000"}, plain: true},
		{name: "IPv6 loopback", cfg: config.Config{HTTPAddr: "[::1]:9000"}, plain: true},
		{name: "IPv4-mapped loopback", cfg: config.Config{HTTPAddr: "[::ffff:127.0.0.1]:9000"}, plain: true},
		{name: "all interfaces needs TLS", cfg: config.Config{HTTPAddr: "0.0.0.0:9000"}, variable: config.EnvTLSCertFile, rule: "tls_required_off_loopback"},
		{name: "empty host needs TLS", cfg: config.Config{HTTPAddr: ":9000"}, variable: config.EnvTLSCertFile, rule: "tls_required_off_loopback"},
		{name: "localhost is a name, not a literal", cfg: config.Config{HTTPAddr: "localhost:9000"}, variable: config.EnvTLSCertFile, rule: "tls_required_off_loopback"},
		{name: "public address needs TLS", cfg: config.Config{HTTPAddr: "192.0.2.10:443"}, variable: config.EnvTLSCertFile, rule: "tls_required_off_loopback"},
		{name: "opt-in", cfg: config.Config{HTTPAddr: "0.0.0.0:9000", HTTPAllowPlaintext: "1"}, plain: true, optIn: true},
		{name: "opt-in off", cfg: config.Config{HTTPAddr: "0.0.0.0:9000", HTTPAllowPlaintext: "0"}, variable: config.EnvTLSCertFile, rule: "tls_required_off_loopback"},
		{name: "opt-in is 0 or 1", cfg: config.Config{HTTPAddr: "0.0.0.0:9000", HTTPAllowPlaintext: "true"}, variable: config.EnvHTTPAllowPlaintext, rule: "want_0_or_1"},
		{name: "opt-in unused on loopback", cfg: config.Config{HTTPAllowPlaintext: "1"}, plain: true},
		{name: "TLS", cfg: config.Config{HTTPAddr: "0.0.0.0:8443", TLSCertFile: cert, TLSKeyFile: key}, tlsLoaded: true},
		{name: "TLS on loopback", cfg: config.Config{TLSCertFile: cert, TLSKeyFile: key}, tlsLoaded: true},
		{name: "cert without key", cfg: config.Config{TLSCertFile: cert}, variable: config.EnvTLSKeyFile, rule: "cert_and_key_together"},
		{name: "key without cert", cfg: config.Config{TLSKeyFile: key}, variable: config.EnvTLSKeyFile, rule: "cert_and_key_together"},
		{name: "unreadable pair", cfg: config.Config{TLSCertFile: canaryValue, TLSKeyFile: canaryValue}, variable: config.EnvTLSCertFile, rule: "unreadable_key_pair"},
		{name: "swapped pair", cfg: config.Config{TLSCertFile: key, TLSKeyFile: cert}, variable: config.EnvTLSCertFile, rule: "unreadable_key_pair"},
		{name: "no port", cfg: config.Config{HTTPAddr: "127.0.0.1"}, variable: config.EnvHTTPAddr, rule: "malformed"},
		{name: "bad port", cfg: config.Config{HTTPAddr: "127.0.0.1:" + canaryValue}, variable: config.EnvHTTPAddr, rule: "malformed"},
		{name: "port out of range", cfg: config.Config{HTTPAddr: "127.0.0.1:65536"}, variable: config.EnvHTTPAddr, rule: "malformed"},
		{name: "port with leading zero", cfg: config.Config{HTTPAddr: "127.0.0.1:080"}, variable: config.EnvHTTPAddr, rule: "malformed"},
		{name: "bad proxies", cfg: config.Config{TrustedProxies: "10.0.0.0/8, " + canaryValue}, variable: config.EnvTrustedProxies, rule: "malformed"},
		{name: "mapped prefix too short", cfg: config.Config{TrustedProxies: "::ffff:0.0.0.0/90"}, variable: config.EnvTrustedProxies, rule: "malformed"},
		{name: "bad level", cfg: config.Config{LogLevel: canaryValue}, variable: config.EnvLogLevel, rule: "want_debug_info_warn_or_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := ParseSettings(tt.cfg)
			if tt.variable != "" {
				e, ok := errors.AsType[*errs.Error](err)
				if !ok || e.Kind != errs.Invalid || e.Detail["variable"] != tt.variable || e.Detail["rule"] != tt.rule {
					t.Fatalf("ParseSettings = %v, want invalid variable=%s rule=%s", err, tt.variable, tt.rule)
				}
				if strings.Contains(e.Message(), canaryValue) || strings.Contains(err.Error(), canaryValue) {
					t.Errorf("error %q quotes the value", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSettings = %v, want nil", err)
			}
			if (s.TLS == nil) != tt.plain || s.PlaintextOptIn != tt.optIn {
				t.Errorf("TLS = %v, opt-in = %v, want plain=%v opt-in=%v", s.TLS != nil, s.PlaintextOptIn, tt.plain, tt.optIn)
			}
			if tt.tlsLoaded && (len(s.TLS.Certificates) != 1 || s.TLS.MinVersion != 0x0303) {
				t.Errorf("TLS config = %+v, want one certificate and TLS 1.2 minimum", s.TLS)
			}
			if tt.wantAddr != "" && s.Addr != tt.wantAddr {
				t.Errorf("Addr = %q, want %q", s.Addr, tt.wantAddr)
			}
		})
	}
}

func TestParseSettingsReadsProxiesAndLevels(t *testing.T) {
	t.Parallel()
	s, err := ParseSettings(config.Config{TrustedProxies: " 10.1.2.3/8 ,192.0.2.7,, ::ffff:198.51.100.1, 2001:db8::/32, ::ffff:172.16.0.0/108 ", LogLevel: "warn"})
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.7/32"),
		netip.MustParsePrefix("198.51.100.1/32"), netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("172.16.0.0/12"),
	}
	if !slices.Equal(s.TrustedProxies, want) || s.LogLevel != slog.LevelWarn {
		t.Errorf("proxies, level = %v, %v, want %v, warn", s.TrustedProxies, s.LogLevel, want)
	}
	for in, want := range map[string]slog.Level{"": slog.LevelInfo, "info": slog.LevelInfo, "debug": slog.LevelDebug, "error": slog.LevelError} {
		if got, err := parseLevel(in); err != nil || got != want {
			t.Errorf("parseLevel(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
}
