package migrations

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// fileName is the SQL-MIG-01 pattern: NNNNN_<module>_<change>.sql.
var fileName = regexp.MustCompile(`^(\d{5})_(tenancy|task|decision|validity|idempotency|migrations)_[a-z0-9_]+\.sql$`)

func embeddedFiles(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(files, "*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("embedded migrations = %v (%v), want at least one", names, err)
	}
	return names
}

func TestEmbeddedMigrationsAreNamedAndNumberedInOrder(t *testing.T) {
	t.Parallel()
	for i, name := range embeddedFiles(t) {
		m := fileName.FindStringSubmatch(name)
		if m == nil {
			t.Errorf("migration %q does not match NNNNN_<module>_<change>.sql", name)
			continue
		}
		if want := fmt.Sprintf("%05d", i+1); m[1] != want {
			t.Errorf("migration %q has number %s, want %s (no gaps)", name, m[1], want)
		}
	}
}

// TestEmbeddedMigrationsAvoidForbiddenSQL is a cheap guard for SQL rules a
// reviewer would otherwise have to search for by hand; review still applies.
func TestEmbeddedMigrationsAvoidForbiddenSQL(t *testing.T) {
	t.Parallel()
	forbidden := []struct{ pattern, rule string }{
		{`(?i)\bAS\s+ENUM\b`, "SQL-SCHEMA-04 enumerations are text with a CHECK"},
		{`(?i)\btimestamp\b(\s+without\s+time\s+zone)?\s*[,\n]`, "SQL-SCHEMA-05 instants are timestamptz"},
		{`(?i)\bDEFAULT\s+[a-z_]+\s*\(`, "SQL-SCHEMA-10 no function defaults"},
		{`(?i)\bCURRENT_TIMESTAMP\b`, "SQL-SCHEMA-10 no clock defaults"},
		{`(?i)\bNOT\s+ENFORCED\b`, "SQL-SCHEMA-12 constraints are enforced"},
		{`(?i)\bCREATE\s+(OR\s+REPLACE\s+)?(TRIGGER|FUNCTION|RULE|PROCEDURE)\b`, "SQL-SCHEMA-13 no triggers or functions"},
		{`(?i)\bON\s+(DELETE|UPDATE)\b`, "SQL-KEY-08 no referential actions"},
		{`(?i)\bGRANT\s+ALL\b`, "SQL-GRANT-01 no GRANT ALL"},
		{`(?i)\bDEFAULT\s+PRIVILEGES\b`, "SQL-GRANT-01 no default privileges"},
		{`(?i)\bGRANT\s+[^;]*\b(DELETE|TRUNCATE|REFERENCES|TRIGGER)\b`, "SQL-GRANT-03 no destructive grants"},
		{`(?i)\bGRANT\s+(SELECT\s*,\s*INSERT\s*,\s*)?UPDATE\s+ON\b`, "SQL-GRANT-02 UPDATE is column-level"},
		{`(?i)\b(CREATE|ALTER)\s+ROLE\b`, "SQL-GRANT-06 migrations never manage roles"},
		{`(?i)\bPASSWORD\b`, "SQL-GRANT-06 no credentials"},
	}
	for _, name := range embeddedFiles(t) {
		body, err := fs.ReadFile(files, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		up := string(body)
		if !strings.Contains(up, "-- +goose Up") {
			t.Errorf("%s has no -- +goose Up section", name)
		}
		if i := strings.Index(up, "-- +goose Down"); i >= 0 {
			up = up[:i] // Down sections are development-only and may drop things
		}
		for _, f := range forbidden {
			if loc := regexp.MustCompile(f.pattern).FindStringIndex(up); loc != nil {
				t.Errorf("%s contains %q: %s", name, up[loc[0]:loc[1]], f.rule)
			}
		}
	}
}

// TestIntegrationStatusListsEveryMigrationAsApplied relies on `make test-db`
// having migrated the test database with the owner role before go test.
func TestIntegrationStatusListsEveryMigrationAsApplied(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.OwnerURL(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	got, err := Status(ctx, pool)
	if err != nil {
		t.Fatalf("Status = %v, want nil", err)
	}
	names := embeddedFiles(t)
	if len(got) != len(names) {
		t.Fatalf("Status returned %d migrations, want %d", len(got), len(names))
	}
	for i, m := range got {
		if m.Name != names[i] || m.Version != int64(i+1) {
			t.Errorf("migration %d = (%d, %q), want (%d, %q)", i, m.Version, m.Name, i+1, names[i])
		}
		if m.AppliedAt == nil {
			t.Errorf("migration %s is pending, want applied", m.Name)
		}
	}

	applied, err := Up(ctx, pool)
	if err != nil || len(applied) != 0 {
		t.Errorf("Up on a current schema = (%v, %v), want (none, nil)", applied, err)
	}
}

// TestIntegrationAppRoleOnlyReadsTheVersionTable proves the application role
// can read goose's version table (00013) but not change it, so it can check the
// schema but never record a migration. Its lack of DDL rights is proven by the
// modules' schema tests.
func TestIntegrationAppRoleOnlyReadsTheVersionTable(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	all, err := Status(ctx, pool)
	if err != nil || len(all) != len(embeddedFiles(t)) {
		t.Fatalf("Status as the application role = (%d migrations, %v), want all, nil", len(all), err)
	}
	postgrestest.RequireAppGrants(t, pool, map[string][]string{"goose_db_version": {"SELECT"}})
	for _, stmt := range []string{
		"INSERT INTO goose_db_version (version_id, is_applied) VALUES (99999, true)",
		"UPDATE goose_db_version SET is_applied = false WHERE version_id = 1",
		"DELETE FROM goose_db_version WHERE version_id = 1",
	} {
		_, err := pool.Exec(ctx, stmt)
		postgrestest.RequirePgError(t, err, postgrestest.CodeInsufficientPrivilege, "")
	}
}

// canary stands for PostgreSQL message text; it must never reach the error.
const canary = "canary-pg-message-41"

func TestUpErrorNamesTheFailedMigrationAndSQLStateOnly(t *testing.T) {
	t.Parallel()
	cause := &goose.PartialError{
		Failed: &goose.MigrationResult{Source: &goose.Source{Version: 2}},
		Err:    fmt.Errorf("run statement: %w", &pgconn.PgError{Code: "42P07", Message: canary}),
	}
	err := upError("migrations.Up", fmt.Errorf("up: %w", cause))

	e, ok := errors.AsType[*errs.Error](err)
	if !ok {
		t.Fatalf("error = %v, want an *errs.Error", err)
	}
	if e.Kind != errs.Unavailable || e.Op != "migrations.Up" {
		t.Errorf("kind, op = %q, %q, want %q, %q", e.Kind, e.Op, errs.Unavailable, "migrations.Up")
	}
	want := map[string]string{"migration": "2", "sqlstate": "42P07"}
	if len(e.Detail) != len(want) || e.Detail["migration"] != "2" || e.Detail["sqlstate"] != "42P07" {
		t.Errorf("detail = %v, want %v", e.Detail, want)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error text %q contains the PostgreSQL message", err)
	}
}
