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
)

// Config holds the settings read from the environment. A field is empty when
// its variable is unset or empty.
type Config struct {
	DatabaseURL        string // application role; every command except migrate
	MigrateDatabaseURL string // owner role; migrate only
}

// Load reads the settings through getenv, which is os.Getenv in production and
// a fake in tests.
func Load(getenv func(string) string) Config {
	return Config{
		DatabaseURL:        getenv(EnvDatabaseURL),
		MigrateDatabaseURL: getenv(EnvMigrateDatabaseURL),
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
