// Package config reads Cohivela's settings from COHIVELA_* environment
// variables (architecture/07-cross-cutting.md §7.7).
//
// Settings are read once at start-up. Each command then requires the settings
// it uses before doing any work. Connection URLs contain credentials, so no
// error in this package ever includes a value; errors name the variable only.
package config

import "github.com/anhanavn/cohivela/internal/platform/errs"

// Environment variable names.
const (
	EnvDatabaseURL        = "COHIVELA_DATABASE_URL"
	EnvMigrateDatabaseURL = "COHIVELA_MIGRATE_DATABASE_URL"
	EnvWorkspace          = "COHIVELA_WORKSPACE" // CLI default for --workspace
	EnvActor              = "COHIVELA_ACTOR"     // CLI default for --as (local trust only)

	// Server mode (architecture/09-server-mode.md §9.7); read by `cohivela serve`.
	EnvHTTPAddr           = "COHIVELA_HTTP_ADDR"
	EnvHTTPAllowPlaintext = "COHIVELA_HTTP_ALLOW_PLAINTEXT"
	EnvTLSCertFile        = "COHIVELA_TLS_CERT_FILE"
	EnvTLSKeyFile         = "COHIVELA_TLS_KEY_FILE"
	EnvTrustedProxies     = "COHIVELA_TRUSTED_PROXIES"
	EnvLogLevel           = "COHIVELA_LOG_LEVEL"
	EnvOIDCIssuer         = "COHIVELA_OIDC_ISSUER"
	EnvOIDCClientID       = "COHIVELA_OIDC_CLIENT_ID"
	EnvStepUpMaxAge       = "COHIVELA_STEP_UP_MAX_AGE"
)

// Config holds the settings read from the environment. A field is empty when
// its variable is unset or empty.
type Config struct {
	DatabaseURL        string // application role; every command except migrate
	MigrateDatabaseURL string // owner role; migrate only
	Workspace          string // default workspace slug of the CLI
	Actor              string // default actor handle of the CLI

	// Server mode, as raw text; `serve` validates them at start.
	HTTPAddr           string // listen address, default 127.0.0.1:8080
	HTTPAllowPlaintext string // "1" allows plain HTTP on a non-loopback address
	TLSCertFile        string
	TLSKeyFile         string
	TrustedProxies     string // comma-separated IPs or CIDR prefixes
	LogLevel           string // debug, info (default), warn or error
	OIDCIssuer         string // issuer URL of the one identity provider
	OIDCClientID       string // client ID the CLI uses; the audience of ID tokens
	StepUpMaxAge       string // Go duration, 1m to 60m, default 10m
}

// Load reads the settings through getenv, which is os.Getenv in production and
// a fake in tests.
func Load(getenv func(string) string) Config {
	return Config{
		DatabaseURL:        getenv(EnvDatabaseURL),
		MigrateDatabaseURL: getenv(EnvMigrateDatabaseURL),
		Workspace:          getenv(EnvWorkspace),
		Actor:              getenv(EnvActor),
		HTTPAddr:           getenv(EnvHTTPAddr),
		HTTPAllowPlaintext: getenv(EnvHTTPAllowPlaintext),
		TLSCertFile:        getenv(EnvTLSCertFile),
		TLSKeyFile:         getenv(EnvTLSKeyFile),
		TrustedProxies:     getenv(EnvTrustedProxies),
		LogLevel:           getenv(EnvLogLevel),
		OIDCIssuer:         getenv(EnvOIDCIssuer),
		OIDCClientID:       getenv(EnvOIDCClientID),
		StepUpMaxAge:       getenv(EnvStepUpMaxAge),
	}
}

// RequireDatabaseURL returns errs.Invalid naming EnvDatabaseURL when it is not set.
func (c Config) RequireDatabaseURL() error {
	return require(c.DatabaseURL, EnvDatabaseURL)
}

// RequireMigrateDatabaseURL returns errs.Invalid naming EnvMigrateDatabaseURL
// when it is not set.
func (c Config) RequireMigrateDatabaseURL() error {
	return require(c.MigrateDatabaseURL, EnvMigrateDatabaseURL)
}

func require(value, name string) error {
	if value == "" {
		return errs.E(errs.Invalid, "config.Require", map[string]string{"variable": name, "rule": "required"}, nil)
	}
	return nil
}
