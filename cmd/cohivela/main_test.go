package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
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
			wantStderr: envDatabaseURL + " is not set",
		},
		{
			name:       "doctor with empty database URL is treated as missing",
			args:       []string{"doctor"},
			env:        map[string]string{envDatabaseURL: ""},
			wantCode:   exitUsage,
			wantStderr: envDatabaseURL + " is not set",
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
	env := map[string]string{"COHIVELA_DATABASE_URL": "postgres://u:" + canaryPassword + "@127.0.0.1:1/x"}

	_, _, stderr := runForTest(t, []string{"doctor"}, env)

	if strings.Contains(stderr, "is not set") {
		t.Fatalf("doctor did not read COHIVELA_DATABASE_URL; stderr = %q", stderr)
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
