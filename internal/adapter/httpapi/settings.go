package httpapi

import (
	"crypto/tls"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// DefaultAddr is the listen address when COHIVELA_HTTP_ADDR is unset: loopback,
// so plain HTTP is allowed behind a reverse proxy on the same host.
const DefaultAddr = "127.0.0.1:8080"

// Settings are the validated server settings of architecture/09-server-mode.md §9.7.
type Settings struct {
	Addr           string
	TLS            *tls.Config // nil: plain HTTP
	PlaintextOptIn bool        // plain HTTP off loopback, allowed by COHIVELA_HTTP_ALLOW_PLAINTEXT=1
	TrustedProxies []netip.Prefix
	LogLevel       slog.Level
}

// ParseSettings validates the server settings and loads the TLS key pair.
// Plain HTTP is allowed only on a loopback IP literal or with the explicit
// opt-in; otherwise a certificate and key are required (§9.2). Errors are
// errs.Invalid naming the variable, never its value.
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
