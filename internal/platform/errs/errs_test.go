package errs

import (
	"errors"
	"fmt"
	"testing"
)

func TestErrorString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "kind and op only",
			err:  E(NotFound, "task.Get", nil, nil),
			want: "task.Get: not_found",
		},
		{
			name: "detail keys are sorted",
			err:  E(RevisionConflict, "task.Transition", map[string]string{"latest_revision": "4", "expected_revision": "3"}, nil),
			want: "task.Transition: revision_conflict (expected_revision=3 latest_revision=4)",
		},
		{
			name: "cause text is never printed",
			err:  E(Unavailable, "decision.Decide", nil, errors.New("ERROR: secret-canary-7f3a in SQL text")),
			want: "decision.Decide: unavailable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKindOf(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	tests := []struct {
		name string
		err  error
		want Kind
	}{
		{name: "nil error has no kind", err: nil, want: ""},
		{name: "plain error has no kind", err: cause, want: ""},
		{name: "domain error has its kind", err: E(Forbidden, "task.Transition", nil, nil), want: Forbidden},
		{name: "kind survives fmt wrapping", err: fmt.Errorf("outer: %w", E(Conflict, "tenancy.AddPrincipal", nil, nil)), want: Conflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := KindOf(tt.err); got != tt.want {
				t.Errorf("KindOf() = %q, want %q", got, tt.want)
			}
			if tt.want != "" && !Is(tt.err, tt.want) {
				t.Errorf("Is(err, %q) = false, want true", tt.want)
			}
		})
	}
}

func TestCauseStaysReachable(t *testing.T) {
	t.Parallel()
	cause := errors.New("serialization failure")
	err := E(Unavailable, "decision.Decide", nil, cause)
	if !errors.Is(err, cause) {
		t.Errorf("errors.Is(err, cause) = false, want true: retry detection needs the cause")
	}
	if Is(nil, Invalid) {
		t.Errorf("Is(nil, invalid) = true, want false")
	}
}
