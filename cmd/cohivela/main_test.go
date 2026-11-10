package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// canaryPassword is a unique marker. If it ever appears in output, a secret has leaked.
const canaryPassword = "canary-pw-123"

// fakeEnv returns a getenv function backed by a map, so tests never read or modify
// the real process environment.
func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// runForTest drives run with in-memory writers and returns the exit code and captured output.
func runForTest(t *testing.T, args []string, env map[string]string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, fakeEnv(env), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunUsageAndCommandRouting(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string // substring that must appear in stdout; "" means stdout must be empty
		wantStderr string // substring that must appear in stderr; "" means stderr must be empty
	}{
		{
			name:       "no arguments prints usage to stderr",
			args:       nil,
			wantCode:   exitUsage,
			wantStderr: "usage: cohivela <command>",
		},
		{
			name:       "-h prints usage to stdout",
			args:       []string{"-h"},
			wantCode:   exitOK,
			wantStdout: "usage: cohivela <command>",
		},
		{
			name:       "--help prints usage to stdout",
			args:       []string{"--help"},
			wantCode:   exitOK,
			wantStdout: "usage: cohivela <command>",
		},
		{
			name:       "help prints usage to stdout",
			args:       []string{"help"},
			wantCode:   exitOK,
			wantStdout: "usage: cohivela <command>",
		},
		{
			name:       "unknown command is a usage error",
			args:       []string{"frobnicate"},
			wantCode:   exitUsage,
			wantStderr: `unknown command "frobnicate"`,
		},
		{
			name:       "doctor without database URL names the missing variable",
			args:       []string{"doctor"},
			env:        map[string]string{},
			wantCode:   exitUsage,
			wantStderr: envDatabaseURL + " is not set\nusage: cohivela <command>",
		},
		{
			name:       "doctor with empty database URL is treated as missing",
			args:       []string{"doctor"},
			env:        map[string]string{envDatabaseURL: ""},
			wantCode:   exitUsage,
			wantStderr: envDatabaseURL + " is not set\nusage: cohivela <command>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runForTest(t, tt.args, tt.env)

			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			assertOutput(t, "stdout", stdout, tt.wantStdout)
			assertOutput(t, "stderr", stderr, tt.wantStderr)
		})
	}
}

// TestRunReadsDatabaseURLFromTheDocumentedVariable guards against a typo in the
// variable name: the fake environment only knows the documented name.
func TestRunReadsDatabaseURLFromTheDocumentedVariable(t *testing.T) {
	env := map[string]string{"COHIVELA_DATABASE_URL": "postgres://u:" + canaryPassword + "@" + postgrestest.ClosedAddr(t) + "/x"}

	_, _, stderr := runForTest(t, []string{"doctor"}, env)

	if strings.Contains(stderr, "is not set") {
		t.Fatalf("doctor did not read COHIVELA_DATABASE_URL; stderr = %q", stderr)
	}
}

func TestDoctorFailuresMapToExitCodesWithoutLeakingThePassword(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		wantCode int
	}{
		{
			name:     "malformed URL is a configuration error",
			url:      "postgres://cohivela:" + canaryPassword + "@:bad",
			wantCode: exitUsage,
		},
		{
			name:     "non-URL value is a configuration error",
			url:      "not a url " + canaryPassword,
			wantCode: exitUsage,
		},
		{
			name:     "unreachable database is a runtime failure",
			url:      "postgres://u:" + canaryPassword + "@" + postgrestest.ClosedAddr(t) + "/x?sslmode=disable",
			wantCode: exitFailure,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runForTest(t, []string{"doctor"}, map[string]string{envDatabaseURL: tt.url})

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

func TestIntegrationDoctorReportsServerVersion(t *testing.T) {
	dbURL := postgrestest.URL(t)

	code, stdout, stderr := runForTest(t, []string{"doctor"}, map[string]string{envDatabaseURL: dbURL})

	if code != exitOK {
		t.Fatalf("exit code = %d, want %d (stderr %q)", code, exitOK, stderr)
	}
	if !strings.HasPrefix(stdout, "postgres: ok (server_version=18") {
		t.Errorf("stdout = %q, want a PostgreSQL 18 ok line", stdout)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty on success", stderr)
	}
}

// assertOutput checks that got contains want, or is empty when want is "".
func assertOutput(t *testing.T, stream, got, want string) {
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
