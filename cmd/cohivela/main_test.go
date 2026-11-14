package main

import (
	"bytes"
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// canaryPassword is a unique marker. If it ever appears in output, a secret has leaked.
const canaryPassword = "canary-pw-123"

// testTimeout bounds every run so a hang fails one test quickly (TEST-GEN-09).
const testTimeout = 30 * time.Second

// fakeEnv returns a getenv function backed by a map, so tests never read or modify
// the real process environment.
func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// runForTest drives run with in-memory writers and returns the exit code and captured output.
func runForTest(t testing.TB, args []string, env map[string]string) (code int, stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var out, errOut bytes.Buffer
	code = run(ctx, args, fakeEnv(env), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunUsageAndCommandRouting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string // substring that must appear in stdout; "" means stdout must be empty
		wantStderr string // substring that must appear in stderr; "" means stderr must be empty
	}{
		{name: "no arguments prints usage to stderr", wantCode: cli.ExitUsage, wantStderr: "usage: cohivela [--workspace <slug>]"},
		{name: "-h prints usage to stdout", args: []string{"-h"}, wantCode: cli.ExitOK, wantStdout: "usage: cohivela [--workspace <slug>]"},
		{name: "--help prints usage to stdout", args: []string{"--help"}, wantCode: cli.ExitOK, wantStdout: "usage: cohivela [--workspace <slug>]"},
		{name: "help prints usage to stdout", args: []string{"help"}, wantCode: cli.ExitOK, wantStdout: "usage: cohivela [--workspace <slug>]"},
		{
			name:       "unknown command is a usage error",
			args:       []string{"frobnicate"},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: usage: unknown command \"frobnicate\"\n\nusage: cohivela [--workspace <slug>]",
		},
		{
			name:       "doctor with an argument is a usage error",
			args:       []string{"doctor", "extra"},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: usage: doctor takes no arguments",
		},
		{
			name:       "doctor without database URL names the missing variable",
			args:       []string{"doctor"},
			env:        map[string]string{},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: invalid: config.Require (rule=required variable=COHIVELA_DATABASE_URL)\n",
		},
		{
			name:       "doctor with empty database URL is treated as missing",
			args:       []string{"doctor"},
			env:        map[string]string{config.EnvDatabaseURL: ""},
			wantCode:   cli.ExitUsage,
			wantStderr: "variable=COHIVELA_DATABASE_URL",
		},
		{
			name:       "migrate without a subcommand is a usage error",
			args:       []string{"migrate"},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: usage: migrate needs exactly one of: up, status",
		},
		{
			name:       "migrate with an unknown subcommand is a usage error",
			args:       []string{"migrate", "down"},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: usage: unknown migrate command \"down\"",
		},
		{
			name:       "migrate up without the owner URL names the missing variable",
			args:       []string{"migrate", "up"},
			env:        map[string]string{config.EnvDatabaseURL: "postgres://app@127.0.0.1/x"},
			wantCode:   cli.ExitUsage,
			wantStderr: "cohivela: invalid: config.Require (rule=required variable=COHIVELA_MIGRATE_DATABASE_URL)\n",
		},
		{
			name:       "migrate status without the owner URL names the missing variable",
			args:       []string{"migrate", "status"},
			wantCode:   cli.ExitUsage,
			wantStderr: "variable=COHIVELA_MIGRATE_DATABASE_URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := runForTest(t, tt.args, tt.env)

			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			assertOutput(t, "stdout", stdout, tt.wantStdout)
			assertOutput(t, "stderr", stderr, tt.wantStderr)
		})
	}
}

// TestRunReadsURLsFromTheDocumentedVariables guards against a typo in the
// variable names: the fake environment only knows the documented names.
func TestRunReadsURLsFromTheDocumentedVariables(t *testing.T) {
	t.Parallel()
	url := "postgres://u:" + canaryPassword + "@" + postgrestest.ClosedAddr(t) + "/x?sslmode=disable"
	tests := []struct {
		args     []string
		variable string
	}{
		{[]string{"doctor"}, "COHIVELA_DATABASE_URL"},
		{[]string{"migrate", "up"}, "COHIVELA_MIGRATE_DATABASE_URL"},
		{[]string{"migrate", "status"}, "COHIVELA_MIGRATE_DATABASE_URL"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := runForTest(t, tt.args, map[string]string{tt.variable: url})
			if stdout != "" {
				t.Errorf("stdout = %q, want empty on failure", stdout)
			}
			if code != cli.ExitFailure {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, cli.ExitFailure, stderr)
			}
			if strings.Contains(stderr, "rule=required") {
				t.Errorf("%v did not read %s; stderr = %q", tt.args, tt.variable, stderr)
			}
		})
	}
}

func TestDatabaseCommandFailuresMapToExitCodesWithoutLeakingThePassword(t *testing.T) {
	t.Parallel()
	urls := []struct {
		name     string
		url      string
		wantCode int
	}{
		{"malformed URL is a configuration error", "postgres://cohivela:" + canaryPassword + "@:bad", cli.ExitUsage},
		{"non-URL value is a configuration error", "not a url " + canaryPassword, cli.ExitUsage},
		{"unreachable database is a runtime failure", "postgres://u:" + canaryPassword + "@" + postgrestest.ClosedAddr(t) + "/x?sslmode=disable", cli.ExitFailure},
	}
	commands := []struct {
		args     []string
		variable string
	}{
		{[]string{"doctor"}, config.EnvDatabaseURL},
		{[]string{"migrate", "up"}, config.EnvMigrateDatabaseURL},
		{[]string{"migrate", "status"}, config.EnvMigrateDatabaseURL},
	}

	for _, c := range commands {
		for _, tt := range urls {
			t.Run(strings.Join(c.args, " ")+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				code, stdout, stderr := runForTest(t, c.args, map[string]string{c.variable: tt.url})

				if code != tt.wantCode {
					t.Errorf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, stderr)
				}
				if stdout != "" {
					t.Errorf("stdout = %q, want empty on failure", stdout)
				}
				if lines := strings.Count(stderr, "\n"); lines != 1 {
					t.Errorf("stderr has %d lines, want exactly one: %q", lines, stderr)
				}
				if strings.Contains(stdout+stderr, canaryPassword) {
					t.Fatalf("output leaks the password: stdout=%q stderr=%q", stdout, stderr)
				}
			})
		}
	}
}

func TestIntegrationDoctorReportsServerVersion(t *testing.T) {
	t.Parallel()
	dbURL := postgrestest.URL(t)

	code, stdout, stderr := runForTest(t, []string{"doctor"}, map[string]string{config.EnvDatabaseURL: dbURL})

	if code != cli.ExitOK {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, cli.ExitOK, stderr)
	}
	if !strings.HasPrefix(stdout, "postgres: ok (server_version=18") {
		t.Errorf("stdout = %q, want a PostgreSQL 18 ok line", stdout)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty on success", stderr)
	}
}

// TestIntegrationWrongPasswordReportsTheSQLStateWithoutThePassword connects to
// the real test database with a canary password: the server answers 28P01.
func TestIntegrationWrongPasswordReportsTheSQLStateWithoutThePassword(t *testing.T) {
	t.Parallel()
	u, err := url.Parse(postgrestest.URL(t))
	if err != nil || u.User == nil {
		t.Fatalf("test database URL does not parse with a user") // never print the URL
	}
	u.User = url.UserPassword(u.User.Username(), canaryPassword)
	tests := []struct {
		args     []string
		variable string
		want     string
	}{
		{[]string{"doctor"}, config.EnvDatabaseURL, "cohivela: unavailable: app.Doctor (sqlstate=28P01)\n"},
		{[]string{"migrate", "status"}, config.EnvMigrateDatabaseURL, "cohivela: unavailable: app.MigrateStatus (sqlstate=28P01)\n"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := runForTest(t, tt.args, map[string]string{tt.variable: u.String()})
			if code != cli.ExitFailure || stdout != "" || stderr != tt.want {
				t.Errorf("run = (%d, %q, %q), want (%d, \"\", %q)", code, stdout, stderr, cli.ExitFailure, tt.want)
			}
		})
	}
}

// TestIntegrationMigrateOnAMigratedDatabase relies on `make test-db` having
// migrated the test database before go test: up is then a no-op and status
// lists every embedded migration as applied.
func TestIntegrationMigrateOnAMigratedDatabase(t *testing.T) {
	t.Parallel()
	env := map[string]string{config.EnvMigrateDatabaseURL: postgrestest.OwnerURL(t)}

	code, stdout, stderr := runForTest(t, []string{"migrate", "up"}, env)
	if code != cli.ExitOK || stdout != "schema is up to date\n" || stderr != "" {
		t.Errorf("migrate up = (%d, %q, %q), want (0, %q, \"\")", code, stdout, stderr, "schema is up to date\n")
	}

	code, stdout, stderr = runForTest(t, []string{"migrate", "status"}, env)
	if code != cli.ExitOK || stderr != "" {
		t.Fatalf("migrate status = (%d, stderr %q), want (0, \"\")", code, stderr)
	}
	for _, name := range []string{"00001_tenancy_create_workspaces_principals.sql", "00002_task_create_tasks.sql"} {
		if !strings.Contains(stdout, "applied  "+name+"  ") {
			t.Errorf("migrate status stdout = %q, want an applied line for %s", stdout, name)
		}
	}
	if strings.Contains(stdout, "pending") {
		t.Errorf("migrate status stdout = %q, want no pending migration", stdout)
	}
}

// assertOutput checks that got contains want, or is empty when want is "".
func assertOutput(t testing.TB, stream, got, want string) {
	t.Helper()
	if want == "" {
		if got != "" {
			t.Errorf("%s = %q, want empty", stream, got)
		}
		return
	}
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to contain %q", stream, got, want)
	}
}
