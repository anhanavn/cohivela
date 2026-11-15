package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

func TestExitCodeMapsEveryKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind errs.Kind
		want int
	}{
		{"invalid is a usage error", errs.Invalid, ExitUsage},
		{"not_found", errs.NotFound, ExitNotFound},
		{"unauthenticated", errs.Unauthenticated, ExitUnauthenticated},
		{"forbidden", errs.Forbidden, ExitForbidden},
		{"revision_conflict", errs.RevisionConflict, ExitConflict},
		{"idempotency_conflict", errs.IdempotencyConflict, ExitConflict},
		{"conflict", errs.Conflict, ExitConflict},
		{"unavailable is a runtime failure", errs.Unavailable, ExitFailure},
		{"no kind is a runtime failure", "", ExitFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := exitCode(tt.kind); got != tt.want {
				t.Errorf("exitCode(%q) = %d, want %d", tt.kind, got, tt.want)
			}
		})
	}
}

// canary stands for database text in a cause chain; it must never be printed.
const canary = "canary-cause-text-77"

func TestReportPrintsKindOpAndDetailButNeverTheCause(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		wantCode   int
		wantStderr string
	}{
		{
			name:       "errs error with detail",
			err:        errs.E(errs.Unavailable, "migrations.Up", map[string]string{"sqlstate": "42501", "migration": "2"}, errors.New(canary)),
			wantCode:   ExitFailure,
			wantStderr: "cohivela: unavailable: migrations.Up (migration=2 sqlstate=42501)\n",
		},
		{
			name:       "wrapped errs error without detail",
			err:        errorsJoin(errs.E(errs.NotFound, "task.Get", nil, errors.New(canary))),
			wantCode:   ExitNotFound,
			wantStderr: "cohivela: not_found: task.Get\n",
		},
		{
			name:       "error without a kind",
			err:        errors.New(canary),
			wantCode:   ExitFailure,
			wantStderr: "cohivela: internal: unexpected error\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			if code := report(&stdout, &stderr, true, tt.err); code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			// With --json the error is also one cohivela.error.v1 document on stdout (TEST-E2E-04).
			code := strings.SplitN(strings.TrimPrefix(tt.wantStderr, "cohivela: "), ":", 2)[0]
			var doc struct {
				Schema string `json:"schema"`
				Error  struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil || doc.Schema != "cohivela.error.v1" || doc.Error.Code != code {
				t.Errorf("stdout = %q (%v), want a cohivela.error.v1 document with code %s", stdout.String(), err, code)
			}
			if strings.Contains(stdout.String(), canary) {
				t.Errorf("stdout leaks the cause: %q", stdout.String())
			}
			if got := stderr.String(); got != tt.wantStderr {
				t.Errorf("stderr = %q, want %q", got, tt.wantStderr)
			}
			if strings.Contains(stderr.String(), canary) {
				t.Errorf("stderr leaks the cause: %q", stderr.String())
			}
		})
	}
}

// errorsJoin wraps err the way a caller adding context would.
func errorsJoin(err error) error { return errors.Join(errors.New("outer context "+canary), err) }
