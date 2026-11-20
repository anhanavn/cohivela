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
	canReplicate
	reachesBypassRole
	factCount
)

// facts returns the facts with the given positions set.
func facts(set ...int) [factCount]bool {
	var f [factCount]bool
	for _, i := range set {
		f[i] = true
	}
	return f
}

// allFacts is every fact, from the first of the order to the last.
var allFacts = []int{isSuper, bypassesRLS, writesAllData, isOwnerMember, ownsRelation, runsPrograms, readsServerFiles, writesServerFiles,
	canReplicate, reachesBypassRole}

// TestBrokenRuleNamesTheFirstDisqualifyingFact: every fact alone breaks its own
// rule, and when several are set the first of the order of architecture/09
// §9.2 is the one reported: the five that bypass row-level security or the
// grants, then running programs, reading files and writing files on the server,
// then replication, then membership of a role that bypasses row-level security.
func TestBrokenRuleNamesTheFirstDisqualifyingFact(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		facts [factCount]bool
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
		{"REPLICATION alone", facts(canReplicate), "role_can_replicate"},
		{"membership of a bypassing role alone", facts(reachesBypassRole), "role_reaches_bypassrls"},

		{"superuser outranks every other fact", facts(allFacts...), "role_is_superuser"},
		{"BYPASSRLS outranks the facts after it", facts(allFacts[1:]...), "role_bypasses_rls"},
		{"pg_write_all_data outranks the facts after it", facts(allFacts[2:]...), "role_writes_all_data"},
		{"owner-role membership outranks the facts after it", facts(allFacts[3:]...), "role_is_owner_member"},
		{"owning a relation outranks the facts after it", facts(allFacts[4:]...), "role_owns_tables"},
		{"running programs outranks the facts after it", facts(allFacts[5:]...), "role_runs_server_programs"},
		{"reading files outranks the facts after it", facts(allFacts[6:]...), "role_reads_server_files"},
		{"writing files outranks replication and bypass membership", facts(allFacts[7:]...), "role_writes_server_files"},
		{"replication outranks bypass membership", facts(canReplicate, reachesBypassRole), "role_can_replicate"},

		// The three server facts came after the five first ones, and the two last
		// ones come after those: a role that already broke an earlier rule keeps
		// reporting that rule, one by one.
		{"superuser outranks running programs", facts(isSuper, runsPrograms), "role_is_superuser"},
		{"BYPASSRLS outranks reading files", facts(bypassesRLS, readsServerFiles), "role_bypasses_rls"},
		{"pg_write_all_data outranks writing files", facts(writesAllData, writesServerFiles), "role_writes_all_data"},
		{"owner-role membership outranks running programs", facts(isOwnerMember, runsPrograms), "role_is_owner_member"},
		{"owning a relation outranks writing files", facts(ownsRelation, writesServerFiles), "role_owns_tables"},
		{"running programs outranks writing files", facts(runsPrograms, writesServerFiles), "role_runs_server_programs"},
		{"superuser outranks replication", facts(isSuper, canReplicate), "role_is_superuser"},
		{"BYPASSRLS outranks bypass membership", facts(bypassesRLS, reachesBypassRole), "role_bypasses_rls"},
		{"pg_write_all_data outranks replication", facts(writesAllData, canReplicate), "role_writes_all_data"},
		{"owner-role membership outranks bypass membership", facts(isOwnerMember, reachesBypassRole), "role_is_owner_member"},
		{"owning a relation outranks replication", facts(ownsRelation, canReplicate), "role_owns_tables"},
		{"running programs outranks bypass membership", facts(runsPrograms, reachesBypassRole), "role_runs_server_programs"},
		{"reading files outranks replication", facts(readsServerFiles, canReplicate), "role_reads_server_files"},
		{"writing files outranks replication", facts(writesServerFiles, canReplicate), "role_writes_server_files"},
		{"writing files outranks bypass membership", facts(writesServerFiles, reachesBypassRole), "role_writes_server_files"},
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
// create roles or hand out predefined ones, so the branches of superuser,
// BYPASSRLS, pg_write_all_data, the three server-file and server-program roles,
// REPLICATION and membership of a bypassing role are covered by the pure test
// above. Against the database the query is proved to run on PostgreSQL 18 and
// to answer false on all ten facts for the application role, and true on
// exactly the owner-role membership and the ownership of a relation for the
// owner role.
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
