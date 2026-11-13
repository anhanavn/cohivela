package decision

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Constraint names from migration 00004 that a write can reach once the
// service has validated its input (SQL-ERR-01). The checks mirror service
// validation.
const (
	conRecordsSubjectKey  = "decision_records_subject_key"
	conRecordsOwnerKind   = "decision_records_owner_kind_fk"
	conRecordsCreatedBy   = "decision_records_created_by_fk"
	conRevisionsAuthor    = "decision_revisions_author_fk"
	conDecisionsRevision  = "human_decisions_revision"
	conDecisionsOutcome   = "human_decisions_revision_outcome"
	conDecisionsContent   = "human_decisions_revision_fk"
	conDecisionsDeciderFK = "human_decisions_decider_kind_fk"
)

func mapWriteError(op string, err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return postgres.Classify(op, err)
	}
	switch pgErr.ConstraintName {
	case conRecordsSubjectKey:
		// Someone created the record first: re-read and propose on top of it.
		return errs.E(errs.RevisionConflict, op, map[string]string{"expected_latest_revision": "0", "rule": "record_exists"}, err)
	case conRecordsOwnerKind:
		return errs.E(errs.Invalid, op, map[string]string{"field": "owner_id", "rule": "human_principal_in_workspace"}, err)
	case conRecordsCreatedBy, conRevisionsAuthor:
		return errs.E(errs.Invalid, op, map[string]string{"field": "actor", "rule": "principal_in_workspace"}, err)
	case conDecisionsRevision, conDecisionsOutcome:
		// A second decision with the same outcome violates both unique keys;
		// PostgreSQL reports either. A decision is final; changing one's mind is a new revision.
		return errs.E(errs.RevisionConflict, op, map[string]string{"rule": "already_decided"}, err)
	case conDecisionsContent:
		// The hash names content other than the revision's: the human reviewed something else.
		return errs.E(errs.RevisionConflict, op, map[string]string{"field": "content_hash", "rule": "content_changed"}, err)
	case conDecisionsDeciderFK:
		return errs.E(errs.Invalid, op, map[string]string{"field": "actor", "rule": "human_principal_in_workspace"}, err)
	}
	return postgres.Classify(op, err)
}

func insertRecord(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, r Record) error {
	_, err := tx.Exec(ctx, `INSERT INTO decision_records (workspace_id, id, subject_key, owner_id, latest_revision_no, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, workspaceID, r.ID, r.SubjectKey, r.OwnerID, r.LatestRevisionNo, r.CreatedBy, r.CreatedAt)
	return err
}

// advanceLatest is the conditional write of SQL-LOCK-01: it takes the record's
// row lock and advances latest_revision_no only if it is still expected.
// pgx.ErrNoRows means the subject has no record or someone proposed first.
func advanceLatest(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subjectKey string, expected int) (id uuid.UUID, latest int, err error) {
	err = tx.QueryRow(ctx, `UPDATE decision_records SET latest_revision_no = latest_revision_no + 1
		WHERE workspace_id = $1 AND subject_key = $2 AND latest_revision_no = $3
		RETURNING id, latest_revision_no`, workspaceID, subjectKey, expected).Scan(&id, &latest)
	return id, latest, err
}

// lockLatest is the conditional write of a decision (SQL-LOCK-01): it takes
// the record's row lock only if revisionNo is still the latest and, for an
// accept, points accepted_revision_no at it. The pointer's foreign key to the
// accept decision is deferred to commit, because the decision is inserted
// after this update. A reject rewrites the pointer unchanged, so that
// concurrent deciders serialize on the same row lock. pgx.ErrNoRows means no
// record for the subject or another latest revision.
func lockLatest(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subjectKey string, revisionNo int, accept bool) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `UPDATE decision_records
		SET accepted_revision_no = CASE WHEN $4 THEN $3 ELSE accepted_revision_no END
		WHERE workspace_id = $1 AND subject_key = $2 AND latest_revision_no = $3
		RETURNING id`, workspaceID, subjectKey, revisionNo, accept).Scan(&id)
	return id, err
}

func insertHumanDecision(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, d HumanDecision) error {
	_, err := tx.Exec(ctx, `INSERT INTO human_decisions (workspace_id, id, decision_id, revision_no, content_hash, outcome, reason, decided_by, decided_at)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9)`,
		workspaceID, d.ID, decisionID, d.RevisionNo, d.ContentHash[:], d.Outcome, d.Reason, d.DecidedBy, d.DecidedAt)
	return err
}

// decisionByID reads back a decision for a replayed Decide.
func decisionByID(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID) (DecideResult, error) {
	var r DecideResult
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT decision_id, id, revision_no, content_hash, outcome, coalesce(reason, ''), decided_by, decided_at
		FROM human_decisions WHERE workspace_id = $1 AND id = $2`, workspaceID, id).
		Scan(&r.DecisionID, &r.Decision.ID, &r.Decision.RevisionNo, &hash, &r.Decision.Outcome, &r.Decision.Reason, &r.Decision.DecidedBy, &r.Decision.DecidedAt)
	if err != nil {
		return DecideResult{}, err
	}
	r.Decision.ContentHash = [32]byte(hash) // 32 bytes by human_decisions_content_hash_check
	return r, nil
}

func insertRevision(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, r Revision) error {
	if _, err := tx.Exec(ctx, `INSERT INTO decision_revisions (workspace_id, decision_id, revision_no, title, context,
		chosen_option_key, chosen_summary, chosen_rationale, reconsiders, what_changed, proposed_via, author_id, created_at, content_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), $11, $12, $13, $14)`,
		workspaceID, decisionID, r.RevisionNo, r.Title, r.Context, r.Chosen.Key, r.Chosen.Summary, r.Chosen.Rationale,
		r.Reconsiders, r.WhatChanged, r.ProposedVia, r.AuthorID, r.CreatedAt, r.ContentHash[:]); err != nil {
		return err
	}
	for i, a := range r.Alternatives {
		if _, err := tx.Exec(ctx, `INSERT INTO decision_alternatives (workspace_id, decision_id, revision_no, ordinal, option_key, summary, rejection_reason)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, workspaceID, decisionID, r.RevisionNo, i+1, a.Key, a.Summary, a.RejectionReason); err != nil {
			return err
		}
	}
	for i, ref := range r.References {
		if _, err := tx.Exec(ctx, `INSERT INTO revision_references (workspace_id, decision_id, revision_no, ordinal, label, url)
			VALUES ($1, $2, $3, $4, $5, $6)`, workspaceID, decisionID, r.RevisionNo, i+1, ref.Label, ref.URL); err != nil {
			return err
		}
	}
	return nil
}

func insertMatch(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, revisionNo int, m ReproposalMatch) error {
	_, err := tx.Exec(ctx, `INSERT INTO reproposal_matches (workspace_id, decision_id, revision_no, option_key, acknowledged,
		matched_revision_no, matched_source) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		workspaceID, decisionID, revisionNo, m.OptionKey, m.Acknowledged, m.MatchedRevisionNo, m.MatchedSource)
	return err
}

// decidedRevisions lists the record's decided revisions with their options,
// in revision order, for RejectedOptions. Callers hold the record's row lock.
func decidedRevisions(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]DecidedRevision, error) {
	rows, err := tx.Query(ctx, `SELECT r.revision_no, r.chosen_option_key, h.outcome
		FROM decision_revisions r
		JOIN human_decisions h ON h.workspace_id = r.workspace_id AND h.decision_id = r.decision_id AND h.revision_no = r.revision_no
		WHERE r.workspace_id = $1 AND r.decision_id = $2
		ORDER BY r.revision_no`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	decided, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (DecidedRevision, error) {
		var d DecidedRevision
		err := row.Scan(&d.RevisionNo, &d.Chosen, &d.Outcome)
		return d, err
	})
	if err != nil || len(decided) == 0 {
		return decided, err
	}
	alts, err := alternativeKeys(ctx, tx, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	for i := range decided {
		decided[i].Alternatives = alts[decided[i].RevisionNo]
	}
	return decided, nil
}

func alternativeKeys(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) (map[int][]OptionKey, error) {
	rows, err := tx.Query(ctx, `SELECT revision_no, option_key FROM decision_alternatives
		WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no, ordinal`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	out := map[int][]OptionKey{}
	var n int
	var k OptionKey
	_, err = pgx.ForEachRow(rows, []any{&n, &k}, func() error {
		out[n] = append(out[n], k)
		return nil
	})
	return out, err
}

// proposedAt reads what a replayed proposal returns: the revision's hash and
// its re-proposal match, if any.
func proposedAt(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, revisionNo int) ([32]byte, *ReproposalMatch, error) {
	var hash []byte
	if err := tx.QueryRow(ctx, `SELECT content_hash FROM decision_revisions
		WHERE workspace_id = $1 AND decision_id = $2 AND revision_no = $3`, workspaceID, decisionID, revisionNo).Scan(&hash); err != nil {
		return [32]byte{}, nil, err
	}
	matches, err := matchesOf(ctx, tx, workspaceID, decisionID)
	if err != nil {
		return [32]byte{}, nil, err
	}
	var m *ReproposalMatch
	if found, ok := matches[revisionNo]; ok {
		m = &found
	}
	return [32]byte(hash), m, nil
}
