package decision_test

// Schema tests for the decision tables (architecture/04-data-model.md §4.4).
// Setup rows come from the services (TEST-DB-05); the statements under test are
// raw SQL because they test the constraints and grants beneath the service
// (TEST-DB-08, TEST-NEG-05, TEST-NEG-06), each in a rolled-back transaction as
// the application role.

import (
	"context"
	"github.com/google/uuid"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

// seeded is a record with two revisions, created through the service.
type seeded struct {
	ws, id, human, agent, foreign string
	hash1                         []byte
}

func (f fixture) seed(t testing.TB) seeded {
	t.Helper()
	subject := f.subject()
	first := f.propose(t, f.agent, f.first(subject))
	f.propose(t, f.agent, f.next(subject, 1))
	return seeded{ws: f.human.WorkspaceID.String(), id: first.DecisionID.String(), human: f.human.PrincipalID.String(),
		agent: f.agent.PrincipalID.String(), foreign: f.otherHuman.PrincipalID.String(), hash1: first.ContentHash[:]}
}

type stmt = func(context.Context, testing.TB) (string, []any)

// insert builds an INSERT into table from a valid row that change adjusts.
// Columns are listed in a fixed order so the statement is deterministic.
func insert(f fixture, table string, columns []string, row func(s seeded) map[string]any, change func(s seeded, r map[string]any)) stmt {
	return func(_ context.Context, t testing.TB) (string, []any) {
		s := f.seed(t)
		r := row(s)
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
	recordCols = []string{"workspace_id", "id", "subject_key", "owner_id", "owner_kind", "latest_revision_no", "accepted_revision_no", "accepted_outcome", "created_by", "created_at"}
	revCols    = []string{"workspace_id", "decision_id", "revision_no", "title", "context", "chosen_option_key", "chosen_summary", "chosen_rationale", "reconsiders", "what_changed", "proposed_via", "author_id", "created_at", "content_hash"}
	altCols    = []string{"workspace_id", "decision_id", "revision_no", "ordinal", "option_key", "summary", "rejection_reason"}
	refCols    = []string{"workspace_id", "decision_id", "revision_no", "ordinal", "label", "url"}
	hdCols     = []string{"workspace_id", "id", "decision_id", "revision_no", "content_hash", "outcome", "reason", "decided_by", "decider_kind", "decided_at"}
	matchCols  = []string{"workspace_id", "decision_id", "revision_no", "option_key", "acknowledged", "matched_revision_no", "matched_source"}
)

func (f fixture) newID() string { return f.env.IDs.New().String() }

func (f fixture) recordRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "id": f.newID(), "subject_key": "s:" + f.newID(), "owner_id": s.human, "owner_kind": "human",
		"latest_revision_no": 1, "accepted_revision_no": nil, "accepted_outcome": "accept", "created_by": s.agent, "created_at": f.env.Clock.Now()}
}

func (f fixture) revRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "decision_id": s.id, "revision_no": 3, "title": "T", "context": "C", "chosen_option_key": "redis",
		"chosen_summary": "S", "chosen_rationale": "R", "reconsiders": false, "what_changed": nil, "proposed_via": "agent", "author_id": s.agent,
		"created_at": f.env.Clock.Now(), "content_hash": make([]byte, 32)}
}

func altRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "decision_id": s.id, "revision_no": 2, "ordinal": 2, "option_key": "memcached", "summary": "S", "rejection_reason": "R"}
}

func refRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "decision_id": s.id, "revision_no": 2, "ordinal": 2, "label": "L", "url": "https://example.com"}
}

func (f fixture) hdRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "id": f.newID(), "decision_id": s.id, "revision_no": 1, "content_hash": s.hash1, "outcome": "reject",
		"reason": "R", "decided_by": s.human, "decider_kind": "human", "decided_at": f.env.Clock.Now()}
}

func matchRow(s seeded) map[string]any {
	return map[string]any{"workspace_id": s.ws, "decision_id": s.id, "revision_no": 2, "option_key": "redis", "acknowledged": false, "matched_revision_no": 1, "matched_source": "alternative"}
}

func set(col string, v any) func(seeded, map[string]any) {
	return func(_ seeded, r map[string]any) { r[col] = v }
}

func decisionViolations(f fixture) []pt.Violation {
	const (
		uv = pt.CodeUniqueViolation
		fk = pt.CodeForeignKeyViolation
		ck = pt.CodeCheckViolation
	)
	rec := func(c func(seeded, map[string]any)) stmt {
		return insert(f, "decision_records", recordCols, f.recordRow, c)
	}
	rev := func(c func(seeded, map[string]any)) stmt {
		return insert(f, "decision_revisions", revCols, f.revRow, c)
	}
	alt := func(c func(seeded, map[string]any)) stmt {
		return insert(f, "decision_alternatives", altCols, altRow, c)
	}
	ref := func(c func(seeded, map[string]any)) stmt { return insert(f, "revision_references", refCols, refRow, c) }
	hd := func(c func(seeded, map[string]any)) stmt { return insert(f, "human_decisions", hdCols, f.hdRow, c) }
	match := func(c func(seeded, map[string]any)) stmt {
		return insert(f, "reproposal_matches", matchCols, matchRow, c)
	}
	long := strings.Repeat("é", 4096) + "a" // 8,193 bytes

	return []pt.Violation{
		{Name: "duplicate id", Constraint: "decision_records_pkey", Code: uv, Setup: rec(func(s seeded, r map[string]any) { r["id"] = s.id })},
		{Name: "duplicate subject", Constraint: "decision_records_subject_key", Code: uv, Setup: func(ctx context.Context, t testing.TB) (string, []any) {
			s := f.seed(t)
			return `INSERT INTO decision_records (workspace_id, id, subject_key, owner_id, latest_revision_no, created_by, created_at)
				SELECT workspace_id, $3, subject_key, owner_id, 1, created_by, created_at FROM decision_records WHERE workspace_id = $1 AND id = $2`, []any{s.ws, s.id, f.newID()}
		}},
		{Name: "upper-case subject", Constraint: "decision_records_subject_key_check", Code: ck, Setup: rec(set("subject_key", "Storage"))},
		{Name: "agent owner kind", Constraint: "decision_records_owner_kind_check", Code: ck, Setup: rec(set("owner_kind", "agent"))},
		{Name: "latest revision zero", Constraint: "decision_records_latest_check", Code: ck, Setup: rec(set("latest_revision_no", 0))},
		{Name: "accepted after latest", Constraint: "decision_records_accepted_check", Code: ck, Setup: rec(set("accepted_revision_no", 2))},
		{Name: "accepted outcome reject", Constraint: "decision_records_accepted_outcome_check", Code: ck, Setup: rec(set("accepted_outcome", "reject"))},
		{Name: "agent owner", Constraint: "decision_records_owner_kind_fk", Code: fk, Setup: rec(func(s seeded, r map[string]any) { r["owner_id"] = s.agent })},
		{Name: "creator in another workspace", Constraint: "decision_records_created_by_fk", Code: fk, Setup: rec(func(s seeded, r map[string]any) { r["created_by"] = s.foreign })},
		{Name: "accepted pointer without an accept decision", Constraint: "decision_records_accepted_fk", Code: fk,
			Prelude: "SET CONSTRAINTS decision_records_accepted_fk IMMEDIATE",
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				s := f.seed(t)
				return `UPDATE decision_records SET accepted_revision_no = 1 WHERE workspace_id = $1 AND id = $2`, []any{s.ws, s.id}
			}},

		{Name: "duplicate revision", Constraint: "decision_revisions_pkey", Code: uv, Setup: rev(set("revision_no", 1))},
		{Name: "revision zero", Constraint: "decision_revisions_revision_no_check", Code: ck, Setup: rev(set("revision_no", 0))},
		{Name: "title over 200 characters", Constraint: "decision_revisions_title_check", Code: ck, Setup: rev(set("title", strings.Repeat("é", 201)))},
		{Name: "context over 8192 bytes", Constraint: "decision_revisions_context_check", Code: ck, Setup: rev(set("context", long))},
		{Name: "unnormalized chosen key", Constraint: "decision_revisions_chosen_key_check", Code: ck, Setup: rev(set("chosen_option_key", "Redis"))},
		{Name: "empty chosen summary", Constraint: "decision_revisions_chosen_summary_check", Code: ck, Setup: rev(set("chosen_summary", ""))},
		{Name: "rationale over 8192 bytes", Constraint: "decision_revisions_rationale_check", Code: ck, Setup: rev(set("chosen_rationale", long))},
		{Name: "empty what changed", Constraint: "decision_revisions_what_changed_check", Code: ck,
			Setup: rev(func(_ seeded, r map[string]any) { r["reconsiders"], r["what_changed"] = true, "" })},
		{Name: "reconsiders without what changed", Constraint: "decision_revisions_reconsiders_check", Code: ck, Setup: rev(set("reconsiders", true))},
		{Name: "unknown proposed via", Constraint: "decision_revisions_proposed_via_check", Code: ck, Setup: rev(set("proposed_via", "email"))},
		{Name: "31-byte hash", Constraint: "decision_revisions_content_hash_check", Code: ck, Setup: rev(set("content_hash", make([]byte, 31)))},
		{Name: "record in another workspace", Constraint: "decision_revisions_record_fk", Code: fk, Setup: rev(set("decision_id", f.newID()))},
		{Name: "author in another workspace", Constraint: "decision_revisions_author_fk", Code: fk, Setup: rev(func(s seeded, r map[string]any) { r["author_id"] = s.foreign })},

		{Name: "duplicate ordinal", Constraint: "decision_alternatives_pkey", Code: uv, Setup: alt(set("ordinal", 1))},
		{Name: "duplicate key in a revision", Constraint: "decision_alternatives_option_key", Code: uv, Setup: alt(set("option_key", "postgres"))},
		{Name: "ordinal 21", Constraint: "decision_alternatives_ordinal_check", Code: ck, Setup: alt(set("ordinal", 21))},
		{Name: "unnormalized key", Constraint: "decision_alternatives_key_check", Code: ck, Setup: alt(set("option_key", "-x-"))},
		{Name: "summary over 500 characters", Constraint: "decision_alternatives_summary_check", Code: ck, Setup: alt(set("summary", strings.Repeat("é", 501)))},
		{Name: "empty rejection reason", Constraint: "decision_alternatives_reason_check", Code: ck, Setup: alt(set("rejection_reason", ""))},
		{Name: "unknown revision", Constraint: "decision_alternatives_revision_fk", Code: fk, Setup: alt(set("revision_no", 9))},

		{Name: "duplicate ordinal", Constraint: "revision_references_pkey", Code: uv, Setup: ref(set("ordinal", 1))},
		{Name: "ordinal zero", Constraint: "revision_references_ordinal_check", Code: ck, Setup: ref(set("ordinal", 0))},
		{Name: "empty label", Constraint: "revision_references_label_check", Code: ck, Setup: ref(set("label", ""))},
		{Name: "javascript URL", Constraint: "revision_references_url_check", Code: ck, Setup: ref(set("url", "javascript:alert(1)"))},
		{Name: "unknown revision", Constraint: "revision_references_revision_fk", Code: fk, Setup: ref(set("revision_no", 9))},

		{Name: "duplicate id", Constraint: "human_decisions_pkey", Code: uv, Setup: func(ctx context.Context, t testing.TB) (string, []any) {
			s := f.seed(t)
			id := f.newID()
			return `INSERT INTO human_decisions (workspace_id, id, decision_id, revision_no, content_hash, outcome, reason, decided_by, decided_at)
				VALUES ($1, $2, $3, 1, $4, 'reject', 'R', $5, now()), ($1, $2, $3, 2, $4, 'reject', 'R', $5, now())`, []any{s.ws, id, s.id, s.hash1, s.human}
		}},
		{Name: "second decision on a revision", Constraint: "human_decisions_revision", Code: uv, Setup: func(ctx context.Context, t testing.TB) (string, []any) {
			s := f.seed(t)
			return `INSERT INTO human_decisions (workspace_id, id, decision_id, revision_no, content_hash, outcome, reason, decided_by, decided_at)
				VALUES ($1, $2, $3, 1, $4, 'reject', 'R', $5, now()), ($1, $6, $3, 1, $4, 'reject', 'R', $5, now())`, []any{s.ws, f.newID(), s.id, s.hash1, s.human, f.newID()}
		}},
		{Name: "unknown outcome", Constraint: "human_decisions_outcome_check", Code: ck, Setup: hd(set("outcome", "defer"))},
		{Name: "empty reason", Constraint: "human_decisions_reason_check", Code: ck, Setup: hd(set("reason", ""))},
		{Name: "reject without a reason", Constraint: "human_decisions_reject_reason_check", Code: ck, Setup: hd(set("reason", nil))},
		{Name: "agent decider kind", Constraint: "human_decisions_decider_kind_check", Code: ck, Setup: hd(set("decider_kind", "agent"))},
		{Name: "31-byte hash", Constraint: "human_decisions_content_hash_check", Code: ck, Setup: hd(set("content_hash", make([]byte, 31)))},
		{Name: "hash other than the revision's", Constraint: "human_decisions_revision_fk", Code: fk, Setup: hd(set("content_hash", make([]byte, 32)))},
		{Name: "agent decides", Constraint: "human_decisions_decider_kind_fk", Code: fk, Setup: hd(func(s seeded, r map[string]any) { r["decided_by"] = s.agent })},

		{Name: "second match for a revision", Constraint: "reproposal_matches_pkey", Code: uv, Setup: func(ctx context.Context, t testing.TB) (string, []any) {
			s := f.seed(t)
			return `INSERT INTO reproposal_matches (workspace_id, decision_id, revision_no, option_key, acknowledged, matched_revision_no, matched_source)
				VALUES ($1, $2, 2, 'redis', false, 1, 'alternative'), ($1, $2, 2, 'redis', true, 1, 'alternative')`, []any{s.ws, s.id}
		}},
		{Name: "unnormalized key", Constraint: "reproposal_matches_key_check", Code: ck, Setup: match(set("option_key", "Redis"))},
		{Name: "match pointing at its own revision", Constraint: "reproposal_matches_matched_check", Code: ck, Setup: match(set("matched_revision_no", 2))},
		{Name: "unknown source", Constraint: "reproposal_matches_source_check", Code: ck, Setup: match(set("matched_source", "guess"))},
		{Name: "unknown revision", Constraint: "reproposal_matches_revision_fk", Code: fk,
			Setup: match(func(_ seeded, r map[string]any) { r["revision_no"], r["matched_revision_no"] = 9, 1 })},
		{Name: "unknown matched revision", Constraint: "reproposal_matches_matched_fk", Code: fk,
			Setup: func(ctx context.Context, t testing.TB) (string, []any) {
				s := f.seed(t)
				// Services write contiguous revisions, so the gap is made in the statement itself:
				// revision 5 is inserted and the match points at the missing revision 4.
				return `WITH gap AS (
					INSERT INTO decision_revisions (workspace_id, decision_id, revision_no, title, context, chosen_option_key,
						chosen_summary, chosen_rationale, reconsiders, proposed_via, author_id, created_at, content_hash)
					VALUES ($1, $2, 5, 'T', 'C', 'redis', 'S', 'R', false, 'agent', $3, now(), $4))
					INSERT INTO reproposal_matches (workspace_id, decision_id, revision_no, option_key, acknowledged, matched_revision_no, matched_source)
					VALUES ($1, $2, 5, 'redis', false, 4, 'alternative')`, []any{s.ws, s.id, s.agent, make([]byte, 32)}
			}},
	}
}

func TestIntegrationDecisionConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RunViolations(t, f.env.Pool, decisionViolations(f))
}

func TestIntegrationDecisionConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RunAllowed(t, f.env.Pool, []pt.Allowed{
		{Name: "alternative summary of 500 characters", Setup: insert(f, "decision_alternatives", altCols, altRow, set("summary", strings.Repeat("é", 500)))},
		{Name: "option key of 64 characters", Setup: insert(f, "decision_alternatives", altCols, altRow, set("option_key", strings.Repeat("k", 64)))},
		{Name: "http URL of 2048 characters", Setup: insert(f, "revision_references", refCols, refRow, set("url", "http://e.com/"+strings.Repeat("p", 2035)))},
		{Name: "accept without a reason", Setup: insert(f, "human_decisions", hdCols, f.hdRow, func(_ seeded, r map[string]any) { r["outcome"], r["reason"] = "accept", nil })},
	})
}

// TestIntegrationDecisionConstraintsAreAllTested fails when a constraint on a
// decision table has no violating case above.
func TestIntegrationDecisionConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireConstraintsCovered(t, f.env.Pool,
		[]string{"decision_records", "decision_revisions", "decision_alternatives", "revision_references", "human_decisions", "reproposal_matches"},
		decisionViolations(f), map[string]string{
			"decision_records_workspace_id_id": "contains the primary key; target of the composite foreign keys tested above",
			"decision_revisions_content_hash":  "contains the primary key; target of the exact-content binding, proven by human_decisions_revision_fk",
			"human_decisions_revision_outcome": "contains human_decisions_revision; target of the accepted pointer, proven by decision_records_accepted_fk",
		})
}

func TestIntegrationDecisionGrantsFollowTheMutableColumns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	pt.RequireAppGrants(t, f.env.Pool, map[string][]string{
		"decision_records":      {"INSERT", "SELECT", "UPDATE(accepted_revision_no)", "UPDATE(latest_revision_no)"},
		"decision_revisions":    {"INSERT", "SELECT"},
		"decision_alternatives": {"INSERT", "SELECT"},
		"revision_references":   {"INSERT", "SELECT"},
		"human_decisions":       {"INSERT", "SELECT"},
		"reproposal_matches":    {"INSERT", "SELECT"},
	})
}

func TestIntegrationAppRoleCannotChangeDecisionHistory(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	denied := []struct{ name, sql string }{ // $1 workspace, $2 record
		{"change a record's subject", `UPDATE decision_records SET subject_key = 'other' WHERE workspace_id = $1 AND id = $2`},
		{"change a record's owner", `UPDATE decision_records SET owner_id = owner_id WHERE workspace_id = $1 AND id = $2`},
		{"rewrite a revision", `UPDATE decision_revisions SET title = 'Rewritten' WHERE workspace_id = $1 AND decision_id = $2`},
		{"rewrite a hash", `UPDATE decision_revisions SET content_hash = content_hash WHERE workspace_id = $1 AND decision_id = $2`},
		{"rewrite an alternative's reason", `UPDATE decision_alternatives SET rejection_reason = 'x' WHERE workspace_id = $1 AND decision_id = $2`},
		{"rewrite a reference", `UPDATE revision_references SET url = 'https://evil.example' WHERE workspace_id = $1 AND decision_id = $2`},
		{"change a human decision", `UPDATE human_decisions SET outcome = 'accept' WHERE workspace_id = $1 AND decision_id = $2`},
		{"delete a revision", `DELETE FROM decision_revisions WHERE workspace_id = $1 AND decision_id = $2`},
		{"delete a record", `DELETE FROM decision_records WHERE workspace_id = $1 AND id = $2`},
		{"delete a human decision", `DELETE FROM human_decisions WHERE workspace_id = $1 AND decision_id = $2`},
		{"truncate revisions", `TRUNCATE decision_revisions`},
	}
	for _, d := range denied {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := f.seed(t)
			pt.InRollbackTx(t, f.env.Pool, uuid.MustParse(s.ws), func(ctx context.Context, tx pgx.Tx) {
				args := []any{s.ws, s.id}
				if !strings.Contains(d.sql, "$1") {
					args = nil
				}
				_, err := tx.Exec(ctx, d.sql, args...)
				pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
			})
		})
	}
}
