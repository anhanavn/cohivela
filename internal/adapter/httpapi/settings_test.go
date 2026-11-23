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

// Valid values of the two OIDC variables `serve` requires (09 §9.3).
const (
	testIssuer   = "https://issuer.example.com"
	testClientID = "cohivela-cli"
)

// withOIDC returns cfg with a valid issuer and client ID where it sets none,
// for tests of the other variables.
func withOIDC(cfg config.Config) config.Config {
	if cfg.OIDCIssuer == "" {
		cfg.OIDCIssuer = testIssuer
	}
	if cfg.OIDCClientID == "" {
		cfg.OIDCClientID = testClientID
	}
	return cfg
}

// wantInvalid fails unless err is an invalid error that names variable and
// rule and quotes no configuration value.
func wantInvalid(t *testing.T, err error, variable, rule string) {
	t.Helper()
	e, ok := errors.AsType[*errs.Error](err)
	if !ok || e.Kind != errs.Invalid || e.Detail["variable"] != variable || e.Detail["rule"] != rule {
		t.Fatalf("ParseSettings = %v, want invalid variable=%s rule=%s", err, variable, rule)
	}
	if strings.Contains(e.Message(), canaryValue) || strings.Contains(err.Error(), canaryValue) {
		t.Errorf("error %q quotes the value", err)
	}
}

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
			s, err := ParseSettings(withOIDC(tt.cfg))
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
	s, err := ParseSettings(withOIDC(config.Config{TrustedProxies: " 10.1.2.3/8 ,192.0.2.7,, ::ffff:198.51.100.1, 2001:db8::/32, ::ffff:172.16.0.0/108 ", LogLevel: "warn"}))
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

func TestParseSettingsChecksTheOIDCIssuer(t *testing.T) {
	t.Parallel()
	const host = "https://issuer.example.com"
	type issuerCase struct {
		name   string
		issuer string
		rule   string // "" means accepted
	}
	tests := []issuerCase{
		{name: "missing", issuer: "", rule: "required"},
		{name: "plain http", issuer: "http://issuer.example.com/" + canaryValue, rule: "malformed"},
		{name: "upper-case scheme", issuer: "HTTPS://issuer.example.com/" + canaryValue, rule: "malformed"},
		{name: "no scheme", issuer: "issuer.example.com/" + canaryValue, rule: "malformed"},
		{name: "other scheme", issuer: "ftp://issuer.example.com/" + canaryValue, rule: "malformed"},
		{name: "user information", issuer: "https://user:" + canaryValue + "@issuer.example.com", rule: "malformed"},
		{name: "empty user information", issuer: "https://@issuer.example.com/" + canaryValue, rule: "malformed"},
		{name: "query", issuer: host + "/?x=" + canaryValue, rule: "malformed"},
		{name: "empty query", issuer: host + "/?", rule: "malformed"},
		{name: "fragment", issuer: host + "/#" + canaryValue, rule: "malformed"},
		{name: "empty fragment", issuer: host + "/#", rule: "malformed"},
		{name: "no host", issuer: "https:///" + canaryValue, rule: "malformed"},
		{name: "port without host", issuer: "https://:443/" + canaryValue, rule: "malformed"},
		{name: "space in the host", issuer: "https://issuer .example.com/" + canaryValue, rule: "malformed"},
		{name: "space in the path", issuer: host + "/a b/" + canaryValue, rule: "malformed"},
		{name: "non-breaking space", issuer: host + "/\u00a0" + canaryValue, rule: "malformed"},
		{name: "control character", issuer: host + "/\x00" + canaryValue, rule: "malformed"},
		{name: "invalid UTF-8", issuer: host + "/\xff" + canaryValue, rule: "malformed"},
		{name: "bad escape", issuer: host + "/%zz" + canaryValue, rule: "malformed"},
		{name: "over 2,048 characters", issuer: host + "/" + strings.Repeat("a", 2048-len(host)), rule: "malformed"},
		{name: "host only", issuer: host},
		{name: "trailing slash is kept", issuer: host + "/"},
		{name: "path", issuer: host + "/realms/team-a"},
		{name: "port", issuer: "https://issuer.example.com:8443"},
		{name: "IPv6 literal", issuer: "https://[2001:db8::1]:8443/"},
		{name: "exactly 2,048 characters", issuer: host + "/" + strings.Repeat("a", 2048-len(host)-1)},
		{name: "printable ASCII in the path", issuer: host + "/!\"$&'()*+,-./0:;<=>@AZ[\\]^_`az{|}~%41"},
	}
	// Only printable ASCII is allowed (09 §9.3): every ASCII space and control
	// character, the Unicode spaces and line separators, DEL and any other
	// non-ASCII character are refused, inside the value and at its end.
	for _, c := range []struct{ name, char string }{
		{"tab", "\t"}, {"newline", "\n"}, {"vertical tab", "\v"}, {"form feed", "\f"}, {"carriage return", "\r"},
		{"space", " "}, {"NEL", "\u0085"}, {"non-breaking space", "\u00a0"}, {"line separator", "\u2028"},
		{"ideographic space", "\u3000"}, {"DEL", "\x7f"}, {"NUL", "\x00"}, {"ESC", "\x1b"},
		{"accented letter", "\u00e9"}, {"CJK character", "\u65e5"}, {"emoji", "\U0001F600"},
	} {
		tests = append(tests,
			issuerCase{c.name + " in the path", host + "/a" + c.char + "b/" + canaryValue, "malformed"},
			issuerCase{c.name + " at the end", host + "/" + canaryValue + c.char, "malformed"})
	}
	tests = append(tests, issuerCase{"non-ASCII host", "https://b\u00fccher.example.com/" + canaryValue, "malformed"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := ParseSettings(config.Config{OIDCIssuer: tt.issuer, OIDCClientID: testClientID})
			if tt.rule != "" {
				wantInvalid(t, err, config.EnvOIDCIssuer, tt.rule)
				return
			}
			if err != nil {
				t.Fatalf("ParseSettings = %v, want nil", err)
			}
			if s.OIDCIssuer != tt.issuer {
				t.Errorf("OIDCIssuer = %q, want the configured value unchanged", s.OIDCIssuer)
			}
		})
	}
}

func TestParseSettingsChecksTheOIDCClientID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		clientID string
		rule     string // "" means accepted
	}{
		{name: "missing", clientID: "", rule: "required"},
		{name: "space", clientID: "client " + canaryValue, rule: "malformed"},
		{name: "leading space", clientID: " " + canaryValue, rule: "malformed"},
		{name: "tab", clientID: "client\t" + canaryValue, rule: "malformed"},
		{name: "newline", clientID: "client\n" + canaryValue, rule: "malformed"},
		{name: "NUL", clientID: "client\x00" + canaryValue, rule: "malformed"},
		{name: "DEL", clientID: "client\x7f" + canaryValue, rule: "malformed"},
		{name: "C1 control", clientID: "client\u0085" + canaryValue, rule: "malformed"},
		{name: "non-breaking space", clientID: "client\u00a0" + canaryValue, rule: "malformed"},
		{name: "invalid UTF-8", clientID: "client\xff" + canaryValue, rule: "malformed"},
		{name: "256 characters", clientID: strings.Repeat("a", 255) + "b", rule: "malformed"},
		{name: "256 characters of one rune", clientID: strings.Repeat("é", 256), rule: "malformed"},
		{name: "255 characters", clientID: strings.Repeat("a", 255)},
		{name: "255 characters of one rune", clientID: strings.Repeat("é", 255)},
		{name: "typical", clientID: "0oa1b2c3d4e5F6g7h8i9"},
		{name: "punctuation", clientID: "cohivela@team.example/cli:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := ParseSettings(config.Config{OIDCIssuer: testIssuer, OIDCClientID: tt.clientID})
			if tt.rule != "" {
				wantInvalid(t, err, config.EnvOIDCClientID, tt.rule)
				return
			}
			if err != nil {
				t.Fatalf("ParseSettings = %v, want nil", err)
			}
			if s.OIDCClientID != tt.clientID {
				t.Errorf("OIDCClientID = %q, want the configured value unchanged", s.OIDCClientID)
			}
		})
	}
}

func TestParseSettingsChecksTheStepUpMaxAge(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		maxAge string
		rule   string // "" means accepted
		want   time.Duration
	}{
		{name: "default", maxAge: "", want: 10 * time.Minute},
		{name: "default is documented as 10m", maxAge: "10m", want: DefaultStepUpMaxAge},
		{name: "minimum", maxAge: "1m", want: time.Minute},
		{name: "60 seconds", maxAge: "60s", want: time.Minute},
		{name: "ninety seconds", maxAge: "90s", want: 90 * time.Second},
		{name: "whole seconds spelled with a fraction", maxAge: "1m30.0s", want: 90 * time.Second},
		{name: "maximum", maxAge: "60m", want: time.Hour},
		{name: "maximum in hours", maxAge: "1h", want: time.Hour},
		{name: "maximum in seconds", maxAge: "3600s", want: time.Hour},
		{name: "explicit plus sign", maxAge: "+15m", want: 15 * time.Minute},
		{name: "one second short of the minimum", maxAge: "59s", rule: "out_of_range"},
		{name: "one second over the maximum", maxAge: "3601s", rule: "out_of_range"},
		{name: "over the maximum", maxAge: "61m", rule: "out_of_range"},
		{name: "a day", maxAge: "24h", rule: "out_of_range"},
		{name: "zero", maxAge: "0", rule: "out_of_range"},
		{name: "zero seconds", maxAge: "0s", rule: "out_of_range"},
		{name: "negative", maxAge: "-10m", rule: "out_of_range"},
		{name: "no unit", maxAge: "10", rule: "malformed"},
		{name: "fraction of a second", maxAge: "1m30.5s", rule: "malformed"},
		{name: "fraction below the minimum", maxAge: "0.5s", rule: "malformed"},
		{name: "milliseconds", maxAge: "120000ms", want: 2 * time.Minute},
		{name: "fraction of a millisecond", maxAge: "120000.5ms", rule: "malformed"},
		{name: "words", maxAge: canaryValue, rule: "malformed"},
		{name: "unit only", maxAge: "m", rule: "malformed"},
		{name: "spaces", maxAge: " 10m ", rule: "malformed"},
		{name: "overflow", maxAge: "9999999999999h", rule: "malformed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, err := ParseSettings(config.Config{OIDCIssuer: testIssuer, OIDCClientID: testClientID, StepUpMaxAge: tt.maxAge})
			if tt.rule != "" {
				wantInvalid(t, err, config.EnvStepUpMaxAge, tt.rule)
				return
			}
			if err != nil {
				t.Fatalf("ParseSettings = %v, want nil", err)
			}
			if s.StepUpMaxAge != tt.want {
				t.Errorf("StepUpMaxAge = %v, want %v", s.StepUpMaxAge, tt.want)
			}
		})
	}
}

func TestParseSettingsReadsTheOIDCSettings(t *testing.T) {
	t.Parallel()
	s, err := ParseSettings(config.Config{OIDCIssuer: "https://login.example.org/tenant", OIDCClientID: "app-1", StepUpMaxAge: "15m"})
	if err != nil {
		t.Fatal(err)
	}
	if s.OIDCIssuer != "https://login.example.org/tenant" || s.OIDCClientID != "app-1" || s.StepUpMaxAge != 15*time.Minute {
		t.Errorf("settings = %q, %q, %v, want the configured issuer, client ID and 15m", s.OIDCIssuer, s.OIDCClientID, s.StepUpMaxAge)
	}
}

// TestParseSettingsRequiresTheOIDCVariables: a server without an issuer and
// client ID has nobody to authenticate (09 §9.3), so otherwise valid settings
// are refused, and the issuer is named first.
func TestParseSettingsRequiresTheOIDCVariables(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]config.Config{
		"nothing set":    {},
		"client ID only": {OIDCClientID: testClientID},
		"max age only":   {StepUpMaxAge: "10m"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseSettings(cfg)
			wantInvalid(t, err, config.EnvOIDCIssuer, "required")
		})
	}
	_, err := ParseSettings(config.Config{OIDCIssuer: testIssuer})
	wantInvalid(t, err, config.EnvOIDCClientID, "required")
}
