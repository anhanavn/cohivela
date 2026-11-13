package validity_test

// Schema tests for the validity tables (architecture/04-data-model.md §4.5).
// Setup rows come from the services (TEST-DB-05); the statements under test are
// raw SQL because they test the constraints and grants beneath the services
// (TEST-DB-08, TEST-NEG-05, TEST-NEG-06), each in a rolled-back transaction as
// the application role.

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
	"github.com/anhanavn/cohivela/internal/validity"
)

// seeded is an accepted record (revision 1) with a proposed revision 2, a
// declared dependency with one version, a validation that checked it, and an
// undeclared dependency with one version.
type seeded struct {
	ws, id, human, agent, foreign, dep, undeclared, validation string
	hash1, hash2, depHash                                      []byte
}

func (f fixture) seed(t testing.TB) seeded {
	t.Helper()
	subject, r1 := f.accepted(t, f.human)
	r2, err := f.decisions.Propose(pt.Context(t), f.agent, f.proposal(subject, 1, f.human))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	dep := f.key("contract")
	f.declare(t, f.human, subject, dep)
	v := f.record(t, f.human, dep, 7)
	undeclared := f.key("contract") // has version 1, so a check can name it with a wrong hash
	f.record(t, f.human, undeclared, 8)
	val, err := f.validity.Validate(pt.Context(t), f.human, validity.ValidateInput{SubjectKey: subject, RevisionNo: 1, ContentHash: r1.ContentHash,
		Result: validity.ResultSupported, Rationale: "R", Checked: []validity.CheckedVersion{{DependencyKey: dep, Seq: 1}}, IdempotencyKey: tenancytest.NewKey()})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return seeded{ws: f.human.WorkspaceID.String(), id: r1.DecisionID.String(), human: f.human.PrincipalID.String(), agent: f.agent.PrincipalID.String(),
		foreign: f.otherHuman.PrincipalID.String(), dep: dep, undeclared: undeclared, validation: val.ID.String(),
		hash1: r1.ContentHash[:], hash2: r2.ContentHash[:], depHash: v.ContentHash[:]}
}

type stmt = func(context.Context, testing.TB) (string, []any)
type row = map[string]any

// insert builds an INSERT into table from a valid row that change adjusts.
func insert(f fixture, table string, columns []string, valid func(s seeded) row, change func(s seeded, r row)) stmt {
	return func(_ context.Context, t testing.TB) (string, []any) {
		s := f.seed(t)
		r := valid(s)
		if change != nil {
			change(s, r)
		}
		ph := make([]string, len(columns))
		args := make([]any, len(columns))
		for i, c := range columns {
			ph[i] = "$" + strconv.Itoa(i+1)
			args[i] = r[c]
		}
		return "INSERT INTO " + table + " (" + strings.Join(columns, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ")", args
	}
}

var (
	depCols   = []string{"workspace_id", "dependency_key", "kind", "latest_seq", "created_at"}
	verCols   = []string{"workspace_id", "dependency_key", "seq", "version_label", "content_hash", "observed_at", "recorded_by", "recorded_at", "source"}
	declCols  = []string{"workspace_id", "decision_id", "dependency_key", "declared_by", "declarer_kind", "declared_at"}
	obsCols   = []string{"workspace_id", "id", "decision_id", "revision_no", "content_hash", "accepted_outcome", "result", "rationale", "validated_by", "validator_kind", "validated_at"}
	checkCols = []string{"workspace_id", "validation_id", "dependency_key", "seq", "content_hash"}
)

func (f fixture) newID() string { return f.env.IDs.New().String() }

func (f fixture) depRow(s seeded) row {
	return row{"workspace_id": s.ws, "dependency_key": "contract:" + f.newID(), "kind": "contract", "latest_seq": 0, "created_at": f.env.Clock.Now()}
}

func (f fixture) verRow(s seeded) row {
	return row{"workspace_id": s.ws, "dependency_key": s.dep, "seq": 2, "version_label": "v2", "content_hash": make([]byte, 32),
		"observed_at": f.env.Clock.Now(), "recorded_by": s.agent, "recorded_at": f.env.Clock.Now(), "source": "manual"}
}

func (f fixture) declRow(s seeded) row {
	return row{"workspace_id": s.ws, "decision_id": s.id, "dependency_key": s.undeclared, "declared_by": s.human, "declarer_kind": "human", "declared_at": f.env.Clock.Now()}
}

func (f fixture) obsRow(s seeded) row {
	return row{"workspace_id": s.ws, "id": f.newID(), "decision_id": s.id, "revision_no": 1, "content_hash": s.hash1, "accepted_outcome": "accept",
		"result": "supported", "rationale": "R", "validated_by": s.human, "validator_kind": "human", "validated_at": f.env.Clock.Now()}
}

func checkRow(s seeded) row {
	return row{"workspace_id": s.ws, "validation_id": s.validation, "dependency_key": s.dep, "seq": 1, "content_hash": s.depHash}
}

func set(col string, v any) func(seeded, row) { return func(_ seeded, r row) { r[col] = v } }

func validityViolations(f fixture) []pt.Violation {
	const (
		uv = pt.CodeUniqueViolation
		fk = pt.CodeForeignKeyViolation
		ck = pt.CodeCheckViolation
	)
	dep := func(c func(seeded, row)) stmt { return insert(f, "dependencies", depCols, f.depRow, c) }
	ver := func(c func(seeded, row)) stmt { return insert(f, "dependency_versions", verCols, f.verRow, c) }
	decl := func(c func(seeded, row)) stmt { return insert(f, "decision_dependencies", declCols, f.declRow, c) }
	obs := func(c func(seeded, row)) stmt { return insert(f, "validation_observations", obsCols, f.obsRow, c) }
	check := func(c func(seeded, row)) stmt { return insert(f, "validation_checks", checkCols, checkRow, c) }

	return []pt.Violation{
		{Name: "duplicate key", Constraint: "dependencies_pkey", Code: uv, Setup: dep(func(s seeded, r row) { r["dependency_key"] = s.dep })},
		{Name: "upper-case key", Constraint: "dependencies_key_check", Code: ck, Setup: dep(set("dependency_key", "Contract:x"))},
		{Name: "unknown kind", Constraint: "dependencies_kind_check", Code: ck, Setup: dep(set("kind", "library"))},
		{Name: "negative latest seq", Constraint: "dependencies_latest_seq_check", Code: ck, Setup: dep(set("latest_seq", -1))},
		{Name: "unknown workspace", Constraint: "dependencies_workspace_fk", Code: fk, Setup: dep(func(_ seeded, r row) { r["workspace_id"] = f.newID() })},

		{Name: "duplicate seq", Constraint: "dependency_versions_pkey", Code: uv, Setup: ver(set("seq", 1))},
		{Name: "seq zero", Constraint: "dependency_versions_seq_check", Code: ck, Setup: ver(set("seq", 0))},
		{Name: "label over 200 characters", Constraint: "dependency_versions_label_check", Code: ck, Setup: ver(set("version_label", strings.Repeat("é", 201)))},
		{Name: "31-byte hash", Constraint: "dependency_versions_content_hash_check", Code: ck, Setup: ver(set("content_hash", make([]byte, 31)))},
		{Name: "detected source", Constraint: "dependency_versions_source_check", Code: ck, Setup: ver(set("source", "detected"))},
		{Name: "unknown dependency", Constraint: "dependency_versions_dependency_fk", Code: fk, Setup: ver(set("dependency_key", "contract:unknown"))},
		{Name: "recorder in another workspace", Constraint: "dependency_versions_recorded_by_fk", Code: fk, Setup: ver(func(s seeded, r row) { r["recorded_by"] = s.foreign })},

		{Name: "second declaration", Constraint: "decision_dependencies_pkey", Code: uv, Setup: decl(func(s seeded, r row) { r["dependency_key"] = s.dep })},
		{Name: "agent declarer kind", Constraint: "decision_dependencies_declarer_kind_check", Code: ck, Setup: decl(set("declarer_kind", "agent"))},
		{Name: "unknown record", Constraint: "decision_dependencies_record_fk", Code: fk, Setup: decl(func(_ seeded, r row) { r["decision_id"] = f.newID() })},
		{Name: "unknown dependency", Constraint: "decision_dependencies_dependency_fk", Code: fk, Setup: decl(set("dependency_key", "contract:unknown"))},
		{Name: "agent declares", Constraint: "decision_dependencies_declarer_kind_fk", Code: fk, Setup: decl(func(s seeded, r row) { r["declared_by"] = s.agent })},

		{Name: "duplicate id", Constraint: "validation_observations_pkey", Code: uv, Setup: obs(func(s seeded, r row) { r["id"] = s.validation })},
		{Name: "reject outcome", Constraint: "validation_observations_accepted_outcome_check", Code: ck, Setup: obs(set("accepted_outcome", "reject"))},
		{Name: "unknown result", Constraint: "validation_observations_result_check", Code: ck, Setup: obs(set("result", "maybe"))},
		{Name: "empty rationale", Constraint: "validation_observations_rationale_check", Code: ck, Setup: obs(set("rationale", ""))},
		{Name: "agent validator kind", Constraint: "validation_observations_validator_kind_check", Code: ck, Setup: obs(set("validator_kind", "agent"))},
		{Name: "31-byte hash", Constraint: "validation_observations_content_hash_check", Code: ck, Setup: obs(set("content_hash", make([]byte, 31)))},
		{Name: "hash other than the revision's", Constraint: "validation_observations_revision_fk", Code: fk, Setup: obs(set("content_hash", make([]byte, 32)))},
		{Name: "revision without an accept decision", Constraint: "validation_observations_accepted_fk", Code: fk,
			Setup: obs(func(s seeded, r row) { r["revision_no"], r["content_hash"] = 2, s.hash2 })},
		{Name: "agent validates", Constraint: "validation_observations_validator_kind_fk", Code: fk, Setup: obs(func(s seeded, r row) { r["validated_by"] = s.agent })},

		{Name: "second check of a dependency", Constraint: "validation_checks_pkey", Code: uv, Setup: check(nil)},
		{Name: "unknown validation", Constraint: "validation_checks_validation_fk", Code: fk, Setup: check(func(_ seeded, r row) { r["validation_id"] = f.newID() })},
		{Name: "hash other than the version's", Constraint: "validation_checks_version_fk", Code: fk,
			Setup: check(func(s seeded, r row) { r["dependency_key"], r["content_hash"] = s.undeclared, make([]byte, 32) })},
	}
}

func TestIntegrationValidityConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RunViolations(t, f.env.Pool, validityViolations(f))
}

func TestIntegrationValidityConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RunAllowed(t, f.env.Pool, []pt.Allowed{
		{Name: "label of 200 characters", Setup: insert(f, "dependency_versions", verCols, f.verRow, set("version_label", strings.Repeat("é", 200)))},
		{Name: "dependency key of 128 characters", Setup: insert(f, "dependencies", depCols, f.depRow, set("dependency_key", strings.Repeat("k", 128)))},
		{Name: "rationale of 8192 bytes", Setup: insert(f, "validation_observations", obsCols, f.obsRow, set("rationale", strings.Repeat("é", 4096)))},
		{Name: "fixture source", Setup: insert(f, "dependency_versions", verCols, f.verRow, set("source", "fixture"))},
	})
}

// TestIntegrationValidityConstraintsAreAllTested fails when a constraint on a
// validity table has no violating case above.
func TestIntegrationValidityConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireConstraintsCovered(t, f.env.Pool,
		[]string{"dependencies", "dependency_versions", "decision_dependencies", "validation_observations", "validation_checks"},
		validityViolations(f), map[string]string{
			"dependency_versions_content_hash":        "contains the primary key; target of the exact-version binding, proven by validation_checks_version_fk",
			"validation_observations_workspace_id_id": "contains the primary key; target of validation_checks_validation_fk",
		})
}

func TestIntegrationValidityGrantsFollowTheMutableColumns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireAppGrants(t, f.env.Pool, map[string][]string{
		"dependencies":            {"INSERT", "SELECT", "UPDATE(latest_seq)"},
		"dependency_versions":     {"INSERT", "SELECT"},
		"decision_dependencies":   {"INSERT", "SELECT"},
		"validation_observations": {"INSERT", "SELECT"},
		"validation_checks":       {"INSERT", "SELECT"},
	})
}

func TestIntegrationAppRoleCannotChangeValidityHistory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	denied := []struct{ name, sql string }{ // $1 workspace, $2 record
		{"rename a dependency", `UPDATE dependencies SET dependency_key = 'x' WHERE workspace_id = $1`},
		{"rewrite a version's hash", `UPDATE dependency_versions SET content_hash = content_hash WHERE workspace_id = $1`},
		{"rewrite a version's label", `UPDATE dependency_versions SET version_label = 'x' WHERE workspace_id = $1`},
		{"move a declaration", `UPDATE decision_dependencies SET declared_by = declared_by WHERE workspace_id = $1 AND decision_id = $2`},
		{"change a validation's result", `UPDATE validation_observations SET result = 'supported' WHERE workspace_id = $1 AND decision_id = $2`},
		{"change a check", `UPDATE validation_checks SET seq = seq WHERE workspace_id = $1`},
		{"undeclare", `DELETE FROM decision_dependencies WHERE workspace_id = $1 AND decision_id = $2`},
		{"delete a version", `DELETE FROM dependency_versions WHERE workspace_id = $1`},
		{"delete a validation", `DELETE FROM validation_observations WHERE workspace_id = $1 AND decision_id = $2`},
		{"truncate versions", `TRUNCATE dependency_versions`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := f.seed(t)
			pt.InRollbackTx(t, f.env.Pool, func(ctx context.Context, tx pgx.Tx) {
				var args []any
				switch {
				case strings.Contains(d.sql, "$2"):
					args = []any{s.ws, s.id}
				case strings.Contains(d.sql, "$1"):
					args = []any{s.ws}
				}
				_, err := tx.Exec(ctx, d.sql, args...)
				pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
			})
		})
	}
}
