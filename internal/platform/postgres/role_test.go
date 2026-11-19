package postgres_test

import (
	"errors"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// The positions of the facts in postgres.RoleFacts and postgres.BrokenRule.
const (
	isSuper = iota
	bypassesRLS
	writesAllData
	isOwnerMember
	ownsRelation
	runsPrograms
	readsServerFiles
	writesServerFiles
)

// facts returns the facts with the given positions set.
func facts(set ...int) [8]bool {
	var f [8]bool
	for _, i := range set {
		f[i] = true
	}
	return f
}

// TestBrokenRuleNamesTheFirstDisqualifyingFact: every fact alone breaks its own
// rule, and when several are set the first of the order of architecture/09
// §9.2 is the one reported: the five that bypass row-level security or the
// grants, then running programs, reading files and writing files on the server.
func TestBrokenRuleNamesTheFirstDisqualifyingFact(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		facts [8]bool
		want  string
	}{
		{"no fact passes", facts(), ""},

		{"superuser alone", facts(isSuper), "role_is_superuser"},
		{"BYPASSRLS alone", facts(bypassesRLS), "role_bypasses_rls"},
		{"pg_write_all_data alone", facts(writesAllData), "role_writes_all_data"},
		{"owner-role membership alone", facts(isOwnerMember), "role_is_owner_member"},
		{"owning a relation alone", facts(ownsRelation), "role_owns_tables"},
		{"pg_execute_server_program alone", facts(runsPrograms), "role_runs_server_programs"},
		{"pg_read_server_files alone", facts(readsServerFiles), "role_reads_server_files"},
		{"pg_write_server_files alone", facts(writesServerFiles), "role_writes_server_files"},

		{"superuser outranks every other fact",
			facts(isSuper, bypassesRLS, writesAllData, isOwnerMember, ownsRelation, runsPrograms, readsServerFiles, writesServerFiles),
			"role_is_superuser"},
		{"BYPASSRLS outranks the facts after it",
			facts(bypassesRLS, writesAllData, isOwnerMember, ownsRelation, runsPrograms, readsServerFiles, writesServerFiles),
			"role_bypasses_rls"},
		{"pg_write_all_data outranks the facts after it",
			facts(writesAllData, isOwnerMember, ownsRelation, runsPrograms, readsServerFiles, writesServerFiles),
			"role_writes_all_data"},
		{"owner-role membership outranks the facts after it",
			facts(isOwnerMember, ownsRelation, runsPrograms, readsServerFiles, writesServerFiles),
			"role_is_owner_member"},
		{"owning a relation outranks the three server facts",
			facts(ownsRelation, runsPrograms, readsServerFiles, writesServerFiles),
			"role_owns_tables"},
		{"running programs outranks reading and writing files",
			facts(runsPrograms, readsServerFiles, writesServerFiles),
			"role_runs_server_programs"},
		{"reading files outranks writing files",
			facts(readsServerFiles, writesServerFiles),
			"role_reads_server_files"},

		// The three new facts come after the five old ones, one by one: a role
		// that already broke an old rule keeps reporting that rule.
		{"superuser outranks running programs", facts(isSuper, runsPrograms), "role_is_superuser"},
		{"BYPASSRLS outranks reading files", facts(bypassesRLS, readsServerFiles), "role_bypasses_rls"},
		{"pg_write_all_data outranks writing files", facts(writesAllData, writesServerFiles), "role_writes_all_data"},
		{"owner-role membership outranks running programs", facts(isOwnerMember, runsPrograms), "role_is_owner_member"},
		{"owning a relation outranks writing files", facts(ownsRelation, writesServerFiles), "role_owns_tables"},
		{"running programs outranks writing files", facts(runsPrograms, writesServerFiles), "role_runs_server_programs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
// create roles or hand out predefined ones, so the superuser, BYPASSRLS,
// pg_write_all_data and the three server-file and server-program branches are
// covered by the pure test above. Against the database the query is proved to
// run on PostgreSQL 18 and to answer false for these two roles on those eight
// facts; a role that is a member of a predefined role is not made here.
func TestIntegrationCheckAppRole(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	app := postgrestest.Pool(t, postgrestest.URL(t))
	owner := postgrestest.Pool(t, postgrestest.OwnerURL(t))

	if err := postgres.CheckAppRole(ctx, app); err != nil {
		t.Errorf("CheckAppRole(application role) = %v, want nil", err)
	}
	if f, err := postgres.RoleFacts(ctx, app); err != nil || f != facts() {
		t.Errorf("RoleFacts(application role) = (%v, %v), want all false", f, err)
	}

	f, err := postgres.RoleFacts(ctx, owner)
	if want := facts(isOwnerMember, ownsRelation); err != nil || f != want {
		t.Errorf("RoleFacts(owner role) = (%v, %v), want %v", f, err, want)
	}
	err = postgres.CheckAppRole(ctx, owner)
	e, ok := errors.AsType[*errs.Error](err)
	if !ok || e.Kind != errs.Invalid || e.Detail["rule"] != "role_is_owner_member" {
		t.Errorf("CheckAppRole(owner role) = %v, want invalid rule=role_is_owner_member", err)
	}
}
