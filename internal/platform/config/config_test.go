package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

const canary = "postgres://u:canary-pw-9@host/db"

func TestLoadReadsTheDocumentedVariables(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"COHIVELA_DATABASE_URL":         "app-url",
		"COHIVELA_MIGRATE_DATABASE_URL": "owner-url",
		"COHIVELA_WORKSPACE":            "ws",
		"COHIVELA_ACTOR":                "actor",
		"COHIVELA_HTTP_ADDR":            "addr",
		"COHIVELA_HTTP_ALLOW_PLAINTEXT": "plain",
		"COHIVELA_TLS_CERT_FILE":        "cert",
		"COHIVELA_TLS_KEY_FILE":         "key",
		"COHIVELA_TRUSTED_PROXIES":      "proxies",
		"COHIVELA_LOG_LEVEL":            "level",
		"COHIVELA_OIDC_ISSUER":          "issuer",
		"COHIVELA_OIDC_CLIENT_ID":       "client",
		"COHIVELA_STEP_UP_MAX_AGE":      "age",
		"COHIVELA_SERVER_URL":           "server",
		"COHIVELA_TOKEN":                "token",
		"COHIVELA_LOGIN_PORT":           "port",
	}
	got := Load(func(k string) string { return env[k] })
	want := Config{DatabaseURL: "app-url", MigrateDatabaseURL: "owner-url", Workspace: "ws", Actor: "actor",
		HTTPAddr: "addr", HTTPAllowPlaintext: "plain", TLSCertFile: "cert", TLSKeyFile: "key",
		TrustedProxies: "proxies", LogLevel: "level", OIDCIssuer: "issuer", OIDCClientID: "client", StepUpMaxAge: "age",
		ServerURL: "server", Token: "token", LoginPort: "port"}
	if got != want {
		t.Errorf("Load differs from the variables: got %#v, want %#v", got, want)
	}
}

func TestRequireNamesTheMissingVariableOnly(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cfg     Config
		require func(Config) error
		missing string // "" means no error
	}{
		{"database URL set", Config{DatabaseURL: canary}, Config.RequireDatabaseURL, ""},
		{"database URL missing", Config{MigrateDatabaseURL: canary}, Config.RequireDatabaseURL, EnvDatabaseURL},
		{"migrate URL set", Config{MigrateDatabaseURL: canary}, Config.RequireMigrateDatabaseURL, ""},
		{"migrate URL missing", Config{DatabaseURL: canary}, Config.RequireMigrateDatabaseURL, EnvMigrateDatabaseURL},
		{"server URL set", Config{ServerURL: canary}, Config.RequireServerURL, ""},
		{"server URL missing", Config{Token: canary}, Config.RequireServerURL, EnvServerURL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.require(tt.cfg)
			if tt.missing == "" {
				if err != nil {
					t.Fatalf("error = %v, want nil", err)
				}
				return
			}
			if errs.KindOf(err) != errs.Invalid {
				t.Errorf("kind = %q, want %q", errs.KindOf(err), errs.Invalid)
			}
			if !strings.Contains(err.Error(), "variable="+tt.missing) || strings.Contains(err.Error(), "canary") {
				t.Errorf("error = %q, want it to name %s and no value", err, tt.missing)
			}
		})
	}
}

func TestLoadTreatsAnEmptyVariableAsUnset(t *testing.T) {
	t.Parallel()
	got := Load(func(k string) string {
		if k == EnvServerURL || k == EnvToken {
			return ""
		}
		return "set"
	})
	if got.ServerURL != "" || got.Token != "" {
		t.Errorf("server URL = %q, token = %q, want both empty so that remote mode is off", got.ServerURL, got.Token)
	}
}

// TestAConfigPrintsNoSetting: a verb of fmt on a Config shows no connection URL
// and no token, so a stray debug line cannot leak one (GO-SEC-01).
func TestAConfigPrintsNoSetting(t *testing.T) {
	t.Parallel()
	cfg := Config{DatabaseURL: canary, MigrateDatabaseURL: canary, Token: canary, ServerURL: canary}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(verb, cfg); strings.Contains(got, "canary") {
			t.Errorf("Sprintf(%q, cfg) = %q, want no setting in it", verb, got)
		}
		if got := fmt.Sprintf(verb, &cfg); strings.Contains(got, "canary") {
			t.Errorf("Sprintf(%q, &cfg) = %q, want no setting in it", verb, got)
		}
	}
}
