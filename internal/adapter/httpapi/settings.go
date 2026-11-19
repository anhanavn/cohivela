package httpapi

import (
	"crypto/tls"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// DefaultAddr is the listen address when COHIVELA_HTTP_ADDR is unset: loopback,
// so plain HTTP is allowed behind a reverse proxy on the same host.
const DefaultAddr = "127.0.0.1:8080"

// Step-up window of COHIVELA_STEP_UP_MAX_AGE (09 §9.3): the default and the
// bounds of the setting.
const (
	DefaultStepUpMaxAge = 10 * time.Minute
	minStepUpMaxAge     = time.Minute
	maxStepUpMaxAge     = 60 * time.Minute
)

// maxClientIDChars is the longest COHIVELA_OIDC_CLIENT_ID (09 §9.7).
const maxClientIDChars = 255

// Settings are the validated server settings of architecture/09-server-mode.md §9.7.
type Settings struct {
	Addr           string
	TLS            *tls.Config // nil: plain HTTP
	PlaintextOptIn bool        // plain HTTP off loopback, allowed by COHIVELA_HTTP_ALLOW_PLAINTEXT=1
	TrustedProxies []netip.Prefix
	LogLevel       slog.Level
	OIDCIssuer     string        // exactly as configured; ID tokens must carry it as iss
	OIDCClientID   string        // the audience of ID tokens
	StepUpMaxAge   time.Duration // whole seconds, within [1m, 60m]
}

// ParseSettings validates the server settings and loads the TLS key pair.
// Plain HTTP is allowed only on a loopback IP literal or with the explicit
// opt-in; otherwise a certificate and key are required (§9.2). The OIDC issuer
// and client ID are required (§9.3). Errors are errs.Invalid naming the
// variable and the rule it breaks, never its value.
func ParseSettings(cfg config.Config) (Settings, error) {
	s := Settings{Addr: cfg.HTTPAddr}
	if s.Addr == "" {
		s.Addr = DefaultAddr
	}
	host, port, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return Settings{}, invalidSetting(config.EnvHTTPAddr, "malformed")
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || port != strconv.FormatUint(n, 10) {
		return Settings{}, invalidSetting(config.EnvHTTPAddr, "malformed")
	}
	allowPlain, err := parseFlag(cfg.HTTPAllowPlaintext, config.EnvHTTPAllowPlaintext)
	if err != nil {
		return Settings{}, err
	}
	if err := s.parseOIDC(cfg); err != nil {
		return Settings{}, err
	}
	switch {
	case cfg.TLSCertFile != "" && cfg.TLSKeyFile != "":
		pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return Settings{}, errs.E(errs.Invalid, "httpapi.ParseSettings",
				map[string]string{"variable": config.EnvTLSCertFile, "rule": "unreadable_key_pair"}, err)
		}
		s.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	case cfg.TLSCertFile != "" || cfg.TLSKeyFile != "":
		return Settings{}, invalidSetting(config.EnvTLSKeyFile, "cert_and_key_together")
	case isLoopbackLiteral(host):
		// plain HTTP for a reverse proxy on the same host
	case allowPlain:
		s.PlaintextOptIn = true
	default:
		return Settings{}, invalidSetting(config.EnvTLSCertFile, "tls_required_off_loopback")
	}
	if s.TrustedProxies, err = parseProxies(cfg.TrustedProxies); err != nil {
		return Settings{}, err
	}
	if s.LogLevel, err = parseLevel(cfg.LogLevel); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// parseOIDC validates the OIDC variables and the step-up window and sets them
// on s. The issuer is kept exactly as configured, because it is compared with
// the iss claim and with the issuer of identities byte for byte.
func (s *Settings) parseOIDC(cfg config.Config) error {
	if err := checkIssuer(cfg.OIDCIssuer); err != nil {
		return err
	}
	if err := checkClientID(cfg.OIDCClientID); err != nil {
		return err
	}
	maxAge, err := parseStepUpMaxAge(cfg.StepUpMaxAge)
	if err != nil {
		return err
	}
	s.OIDCIssuer, s.OIDCClientID, s.StepUpMaxAge = cfg.OIDCIssuer, cfg.OIDCClientID, maxAge
	return nil
}

// checkIssuer requires an https URL with a host and without user information,
// query or fragment, in printable ASCII without spaces (the characters an
// identity's issuer may have, tenancy.LinkIdentity) and within the length it may
// have. The checks that need no parsing come first, so a value with a control
// or space character of any kind is refused as it is, whatever url.Parse makes
// of it.
func checkIssuer(v string) error {
	if v == "" {
		return invalidSetting(config.EnvOIDCIssuer, "required")
	}
	if !printableASCII(v) || len(v) > tenancy.MaxIssuerChars {
		return invalidSetting(config.EnvOIDCIssuer, "malformed")
	}
	u, err := url.Parse(v)
	if err != nil || !strings.HasPrefix(v, "https://") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(v, "?#") {
		return invalidSetting(config.EnvOIDCIssuer, "malformed")
	}
	return nil
}

// printableASCII reports whether every byte of s is in 0x21 to 0x7E: no space,
// no control character, no DEL and nothing outside ASCII.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '!' || s[i] > '~' {
			return false
		}
	}
	return true
}

// checkClientID requires 1 to maxClientIDChars characters without whitespace
// or control characters.
func checkClientID(v string) error {
	if v == "" {
		return invalidSetting(config.EnvOIDCClientID, "required")
	}
	if utf8.RuneCountInString(v) > maxClientIDChars || !plainText(v) {
		return invalidSetting(config.EnvOIDCClientID, "malformed")
	}
	return nil
}

// plainText reports whether s is valid UTF-8 with no whitespace and no control
// characters.
func plainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

// parseStepUpMaxAge reads a Go duration in whole seconds within [1m, 60m]; an
// empty value is DefaultStepUpMaxAge.
func parseStepUpMaxAge(v string) (time.Duration, error) {
	if v == "" {
		return DefaultStepUpMaxAge, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d%time.Second != 0 {
		return 0, invalidSetting(config.EnvStepUpMaxAge, "malformed")
	}
	if d < minStepUpMaxAge || d > maxStepUpMaxAge {
		return 0, invalidSetting(config.EnvStepUpMaxAge, "out_of_range")
	}
	return d, nil
}

// isLoopbackLiteral reports whether host is an IP literal in 127.0.0.0/8 or
// ::1. A name such as localhost is not: it is resolved, so it may change.
func isLoopbackLiteral(host string) bool {
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback() // IsLoopback also accepts ::ffff:127.0.0.0/104
}

func parseFlag(v, variable string) (bool, error) {
	switch v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, invalidSetting(variable, "want_0_or_1")
	}
}

// parseProxies reads comma-separated IP addresses and CIDR prefixes. An
// IPv4-mapped IPv6 prefix (::ffff:10.0.0.0/104) is stored as its IPv4 prefix,
// because peers are compared unmapped; a mapped prefix shorter than /96 is
// malformed.
func parseProxies(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for item := range strings.SplitSeq(v, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		var p netip.Prefix
		var err error
		if strings.Contains(item, "/") {
			if p, err = netip.ParsePrefix(item); err == nil && p.Addr().Is4In6() {
				if p.Bits() < 96 {
					return nil, invalidSetting(config.EnvTrustedProxies, "malformed")
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
		} else {
			var a netip.Addr
			if a, err = netip.ParseAddr(item); err == nil {
				p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
			}
		}
		if err != nil {
			return nil, invalidSetting(config.EnvTrustedProxies, "malformed")
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func parseLevel(v string) (slog.Level, error) {
	switch v {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, invalidSetting(config.EnvLogLevel, "want_debug_info_warn_or_error")
	}
}

func invalidSetting(variable, rule string) error {
	return errs.E(errs.Invalid, "httpapi.ParseSettings", map[string]string{"variable": variable, "rule": rule}, nil)
}
