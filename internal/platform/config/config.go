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

	// The CLI's remote mode (architecture/09-server-mode.md §9.6, Mode and settings).
	EnvServerURL = "COHIVELA_SERVER_URL" // set: every command but the local-only ones runs against this server
	EnvToken     = "COHIVELA_TOKEN"      // a secret: the agent or service token of the remote mode

	// The login of a person (09 §9.6): the issuer and the client ID above are read
	// by the CLI too, and this is the port of the login's callback.
	EnvLoginPort = "COHIVELA_LOGIN_PORT" // optional: 1024 to 65535; unset, a port the operating system picks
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

	// The CLI's remote mode, as raw text; adapter/cli validates them when a command
	// that uses them runs (GO-CLI-07). A set ServerURL chooses remote mode and
	// leaves DatabaseURL unused. Token is a credential: no error or log line holds it.
	ServerURL string // the server's URL, https or http on a loopback IP literal
	Token     string // a chv_ token, the credential of an agent or service; without it a person's stored login is the credential

	// LoginPort is the fixed port of the login's callback, as raw text; adapter/cli
	// validates it where the stored login may be used (09 §9.6).
	LoginPort string
}

// String hides every setting: a Config holds connection URLs and a token, and
// a verb of fmt must never print them (GO-SEC-01).
func (Config) String() string { return "config.Config{settings redacted}" }

// GoString hides every setting from %#v.
func (Config) GoString() string { return "config.Config{settings redacted}" }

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
		ServerURL:          getenv(EnvServerURL),
		Token:              getenv(EnvToken),
		LoginPort:          getenv(EnvLoginPort),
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

// RequireServerURL returns errs.Invalid naming EnvServerURL when it is not set:
// the commands that exist only in remote mode (`whoami`) need it (09 §9.6).
func (c Config) RequireServerURL() error {
	return require(c.ServerURL, EnvServerURL)
}

func require(value, name string) error {
	if value == "" {
		return errs.E(errs.Invalid, "config.Require", map[string]string{"variable": name, "rule": "required"}, nil)
	}
	return nil
}
