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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
	"github.com/anhanavn/cohivela/internal/validity"
)

// seeded is an accepted record (revision 1) with a proposed revision 2, a
// declared dependency with versions 1 and 2, a validation that checked
// version 1, the open item a scan opened for version 2, and an undeclared
// dependency with one version. Each seed has its own workspace, so the scans
// of parallel cases never contend.
type seeded struct {
	ws, id, human, agent, foreign, dep, undeclared, validation, item string
	hash1, hash2, depHash, itemFP                                    []byte
}

// fresh is f in a new workspace with its own human, agent and service.
func (f fixture) fresh(t testing.TB) fixture {
	t.Helper()
	_, human := f.env.Workspace(t)
	g := f
	g.human, g.agent, g.service = human, f.env.Principal(t, human, tenancy.KindAgent), f.env.Principal(t, human, tenancy.KindService)
	return g
}

func (f fixture) seed(t testing.TB) seeded {
	t.Helper()
	f = f.fresh(t)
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
	f.record(t, f.human, dep, 9)
	if _, err := f.validity.Scan(pt.Context(t), f.human); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := f.validity.ListItems(pt.Context(t), f.human, validity.ItemFilter{State: validity.ItemStateOpen})
	if err != nil || len(items) != 1 {
		t.Fatalf("open items = (%d, %v), want 1", len(items), err)
	}
	return seeded{item: items[0].ID.String(), itemFP: items[0].Fingerprint[:], ws: f.human.WorkspaceID.String(), id: r1.DecisionID.String(), human: f.human.PrincipalID.String(), agent: f.agent.PrincipalID.String(),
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
	itemCols  = []string{"workspace_id", "id", "decision_id", "dependency_key", "accepted_revision_no", "fingerprint", "validated_seq", "latest_seq",
		"owner_id", "owner_kind", "state", "opened_at", "closed_at", "close_rule"}
	transCols = []string{"workspace_id", "item_id", "to_state", "from_state", "close_rule", "actor_id", "at"}
)

func (f fixture) itemRow(s seeded) row {
	fp := f.env.IDs.New()
	return row{"workspace_id": s.ws, "id": f.newID(), "decision_id": s.id, "dependency_key": s.dep, "accepted_revision_no": 1,
		"fingerprint": append(fp[:], fp[:]...), "validated_seq": 1, "latest_seq": 2, "owner_id": s.human, "owner_kind": "human",
		"state": "open", "opened_at": f.env.Clock.Now(), "closed_at": nil, "close_rule": nil}
}

func (f fixture) transRow(s seeded) row {
	return row{"workspace_id": s.ws, "item_id": s.item, "to_state": "resolved", "from_state": "open", "close_rule": "validated",
		"actor_id": s.human, "at": f.env.Clock.Now()}
}

func (f fixture) closed(state, rule string) func(seeded, row) {
	return func(_ seeded, r row) { r["state"], r["close_rule"], r["closed_at"] = state, rule, f.env.Clock.Now() }
}

func (f fixture) newID() string { return f.env.IDs.New().String() }

func (f fixture) depRow(s seeded) row {
	return row{"workspace_id": s.ws, "dependency_key": "contract:" + f.newID(), "kind": "contract", "latest_seq": 0, "created_at": f.env.Clock.Now()}
}

func (f fixture) verRow(s seeded) row {
	return row{"workspace_id": s.ws, "dependency_key": s.dep, "seq": 3, "version_label": "v3", "content_hash": make([]byte, 32),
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
	item := func(c func(seeded, row)) stmt { return insert(f, "revalidation_items", itemCols, f.itemRow, c) }
	trans := func(c func(seeded, row)) stmt {
		return insert(f, "revalidation_item_transitions", transCols, f.transRow, c)
	}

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

		{Name: "duplicate id", Constraint: "revalidation_items_pkey", Code: uv, Setup: item(func(s seeded, r row) { r["id"] = s.item })},
		{Name: "31-byte fingerprint", Constraint: "revalidation_items_fingerprint_check", Code: ck, Setup: item(set("fingerprint", make([]byte, 31)))},
		{Name: "agent owner kind", Constraint: "revalidation_items_owner_kind_check", Code: ck, Setup: item(set("owner_kind", "agent"))},
		{Name: "unknown state", Constraint: "revalidation_items_state_check", Code: ck, Setup: item(f.closed("snoozed", "validated"))},
		{Name: "open item with a close time", Constraint: "revalidation_items_closed_check", Code: ck, Setup: item(set("closed_at", f.env.Clock.Now()))},
		{Name: "resolved by a vanished fingerprint", Constraint: "revalidation_items_close_rule_check", Code: ck, Setup: item(f.closed("resolved", "fingerprint_gone"))},
		{Name: "undeclared dependency", Constraint: "revalidation_items_declaration_fk", Code: fk,
			Setup: item(func(s seeded, r row) {
				r["dependency_key"], r["validated_seq"], r["latest_seq"] = s.undeclared, nil, nil
			})},
		{Name: "unknown revision", Constraint: "revalidation_items_revision_fk", Code: fk, Setup: item(set("accepted_revision_no", 9))},
		{Name: "unknown validated seq", Constraint: "revalidation_items_validated_seq_fk", Code: fk, Setup: item(set("validated_seq", 99))},
		{Name: "unknown latest seq", Constraint: "revalidation_items_latest_seq_fk", Code: fk, Setup: item(set("latest_seq", 99))},
		{Name: "agent owner", Constraint: "revalidation_items_owner_kind_fk", Code: fk, Setup: item(func(s seeded, r row) { r["owner_id"] = s.agent })},

		{Name: "second open transition", Constraint: "revalidation_item_transitions_pkey", Code: uv,
			Setup: trans(func(_ seeded, r row) { r["to_state"], r["from_state"], r["close_rule"] = "open", nil, nil })},
		{Name: "reopen", Constraint: "revalidation_item_transitions_state_check", Code: ck,
			Setup: trans(func(_ seeded, r row) { r["to_state"], r["from_state"], r["close_rule"] = "open", "resolved", nil })},
		{Name: "unknown item", Constraint: "revalidation_item_transitions_item_fk", Code: fk, Setup: trans(func(_ seeded, r row) { r["item_id"] = f.newID() })},
		{Name: "actor in another workspace", Constraint: "revalidation_item_transitions_actor_fk", Code: fk, Setup: trans(func(s seeded, r row) { r["actor_id"] = s.foreign })},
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
		{Name: "resolved item", Setup: insert(f, "revalidation_items", itemCols, f.itemRow, f.closed("resolved", "validated"))},
		{Name: "obsolete item after a new acceptance", Setup: insert(f, "revalidation_items", itemCols, f.itemRow, f.closed("obsolete", "new_accepted_revision"))},
		{Name: "item without a version", Setup: insert(f, "revalidation_items", itemCols, f.itemRow, func(_ seeded, r row) { r["validated_seq"], r["latest_seq"] = nil, nil })},
		{Name: "a second item for a fingerprint once the first closed", Setup: insert(f, "revalidation_items", itemCols, f.itemRow,
			func(s seeded, r row) { r["fingerprint"] = s.itemFP; f.closed("obsolete", "fingerprint_gone")(s, r) })},
	})
	// The open-item index is a unique index, not a constraint: it deduplicates open items only (§4.5).
	pt.RunViolations(t, f.env.Pool, []pt.Violation{{Name: "second open item for a fingerprint", Constraint: "revalidation_items_open_fingerprint",
		Code: pt.CodeUniqueViolation, Setup: insert(f, "revalidation_items", itemCols, f.itemRow, func(s seeded, r row) { r["fingerprint"] = s.itemFP })}})
}

// TestIntegrationValidityConstraintsAreAllTested fails when a constraint on a
// validity table has no violating case above.
func TestIntegrationValidityConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireConstraintsCovered(t, f.env.Pool,
		[]string{"dependencies", "dependency_versions", "decision_dependencies", "validation_observations", "validation_checks",
			"revalidation_items", "revalidation_item_transitions"},
		validityViolations(f), map[string]string{
			"dependency_versions_content_hash":        "contains the primary key; target of the exact-version binding, proven by validation_checks_version_fk",
			"validation_observations_workspace_id_id": "contains the primary key; target of validation_checks_validation_fk",
			"revalidation_items_workspace_id_id":      "contains the primary key; target of revalidation_item_transitions_item_fk",
		})
}

func TestIntegrationValidityGrantsFollowTheMutableColumns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireAppGrants(t, f.env.Pool, map[string][]string{
		"dependencies":                  {"INSERT", "SELECT", "UPDATE(latest_seq)"},
		"dependency_versions":           {"INSERT", "SELECT"},
		"decision_dependencies":         {"INSERT", "SELECT"},
		"validation_observations":       {"INSERT", "SELECT"},
		"validation_checks":             {"INSERT", "SELECT"},
		"revalidation_items":            {"INSERT", "SELECT", "UPDATE(close_rule)", "UPDATE(closed_at)", "UPDATE(state)"},
		"revalidation_item_transitions": {"INSERT", "SELECT"},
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
		{"rewrite an item's fingerprint", `UPDATE revalidation_items SET fingerprint = fingerprint WHERE workspace_id = $1 AND decision_id = $2`},
		{"reroute an item", `UPDATE revalidation_items SET owner_id = owner_id WHERE workspace_id = $1 AND decision_id = $2`},
		{"delete an item", `DELETE FROM revalidation_items WHERE workspace_id = $1 AND decision_id = $2`},
		{"rewrite a transition", `UPDATE revalidation_item_transitions SET close_rule = 'validated' WHERE workspace_id = $1`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := f.seed(t)
			pt.InRollbackTx(t, f.env.Pool, uuid.MustParse(s.ws), func(ctx context.Context, tx pgx.Tx) {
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
