package postgres_test

import (
	"errors"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

func TestBrokenRuleNamesTheFirstDisqualifyingFact(t *testing.T) {
	t.Parallel()
	tests := []struct {
		facts [5]bool
		want  string
	}{
		{[5]bool{}, ""},
		{[5]bool{true, true, true, true, true}, "role_is_superuser"},
		{[5]bool{false, true, true, true, true}, "role_bypasses_rls"},
		{[5]bool{false, false, true, true, true}, "role_writes_all_data"},
		{[5]bool{false, false, false, true, true}, "role_is_owner_member"},
		{[5]bool{false, false, false, false, true}, "role_owns_tables"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			if got := postgres.BrokenRule(tt.facts); got != tt.want {
				t.Errorf("BrokenRule(%v) = %q, want %q", tt.facts, got, tt.want)
			}
		})
	}
}

// TestIntegrationCheckAppRole accepts the application role and refuses the
// owner role, and proves the catalog query sees the owner's tables and
// membership. The tests connect only as these two roles, neither of which may
// create roles, so the superuser, BYPASSRLS and pg_write_all_data branches
// are covered by the pure test above.
func TestIntegrationCheckAppRole(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	app := postgrestest.Pool(t, postgrestest.URL(t))
	owner := postgrestest.Pool(t, postgrestest.OwnerURL(t))

	if err := postgres.CheckAppRole(ctx, app); err != nil {
		t.Errorf("CheckAppRole(application role) = %v, want nil", err)
	}
	if f, err := postgres.RoleFacts(ctx, app); err != nil || f != [5]bool{} {
		t.Errorf("RoleFacts(application role) = (%v, %v), want all false", f, err)
	}

	f, err := postgres.RoleFacts(ctx, owner)
	if want := [5]bool{false, false, false, true, true}; err != nil || f != want {
		t.Errorf("RoleFacts(owner role) = (%v, %v), want %v", f, err, want)
	}
	err = postgres.CheckAppRole(ctx, owner)
	e, ok := errors.AsType[*errs.Error](err)
	if !ok || e.Kind != errs.Invalid || e.Detail["rule"] != "role_is_owner_member" {
		t.Errorf("CheckAppRole(owner role) = %v, want invalid rule=role_is_owner_member", err)
	}
}
