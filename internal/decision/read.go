package decision

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// RevisionView is a revision with its derived status, its human decision and
// its re-proposal match, if any.
type RevisionView struct {
	Revision
	Status     Status
	Decision   *HumanDecision
	Reproposal *ReproposalMatch
}

// View is a record with all its revisions in revision order.
type View struct {
	Record    Record
	Revisions []RevisionView
}

// ViewBySubject reads a record of the workspace and its history inside the
// caller's transaction, which should be a snapshot (InReadTx). A subject
// without a record in the workspace is errs.NotFound.
func ViewBySubject(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subjectKey string) (View, error) {
	const op = "decision.ViewBySubject"
	rec, err := recordBySubject(ctx, tx, workspaceID, subjectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return View{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_record_for_subject"}, err)
	}
	if err != nil {
		return View{}, postgres.Classify(op, err)
	}
	revs, err := revisionsOf(ctx, tx, workspaceID, rec.ID)
	if err != nil {
		return View{}, postgres.Classify(op, err)
	}
	decisions, err := decisionsOf(ctx, tx, workspaceID, rec.ID)
	if err != nil {
		return View{}, postgres.Classify(op, err)
	}
	matches, err := matchesOf(ctx, tx, workspaceID, rec.ID)
	if err != nil {
		return View{}, postgres.Classify(op, err)
	}

	outcomes := make(map[int]Outcome, len(decisions))
	for n, d := range decisions {
		outcomes[n] = d.Outcome
	}
	v := View{Record: rec, Revisions: make([]RevisionView, 0, len(revs))}
	for _, r := range revs {
		rv := RevisionView{Revision: r, Status: StatusOf(r.RevisionNo, rec.LatestRevisionNo, outcomes)}
		if d, ok := decisions[r.RevisionNo]; ok {
			rv.Decision = &d
		}
		if m, ok := matches[r.RevisionNo]; ok {
			rv.Reproposal = &m
		}
		v.Revisions = append(v.Revisions, rv)
	}
	return v, nil
}

// RecordBySubject reads a record of the workspace by subject key inside the
// caller's transaction. A subject without a record is errs.NotFound.
func RecordBySubject(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subjectKey string) (Record, error) {
	const op = "decision.RecordBySubject"
	rec, err := recordBySubject(ctx, tx, workspaceID, subjectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_record_for_subject"}, err)
	}
	if err != nil {
		return Record{}, postgres.Classify(op, err)
	}
	return rec, nil
}

// RecordForShare re-reads a record and locks it FOR SHARE until the caller's
// transaction ends, so no proposal or human decision on it can commit in
// between (architecture/05-flows.md §5.5). Callers that write based on the
// accepted revision use it. A missing record is errs.NotFound.
func RecordForShare(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) (Record, error) {
	const op = "decision.RecordForShare"
	var r Record
	err := tx.QueryRow(ctx, `SELECT workspace_id, id, subject_key, owner_id, latest_revision_no, accepted_revision_no, created_by, created_at
		FROM decision_records WHERE workspace_id = $1 AND id = $2 FOR SHARE`, workspaceID, decisionID).
		Scan(&r.WorkspaceID, &r.ID, &r.SubjectKey, &r.OwnerID, &r.LatestRevisionNo, &r.AcceptedRevisionNo, &r.CreatedBy, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_record"}, err)
	}
	if err != nil {
		return Record{}, postgres.Classify(op, err)
	}
	return r, nil
}

// RecordRef names a record and its accepted revision.
type RecordRef struct {
	DecisionID         uuid.UUID
	AcceptedRevisionNo int
}

// AcceptedRevisions lists the workspace's records that have an accepted
// revision, in ID order, inside the caller's transaction.
func AcceptedRevisions(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID) ([]RecordRef, error) {
	const op = "decision.AcceptedRevisions"
	rows, err := tx.Query(ctx, `SELECT id, accepted_revision_no FROM decision_records
		WHERE workspace_id = $1 AND accepted_revision_no IS NOT NULL ORDER BY id`, workspaceID)
	if err != nil {
		return nil, postgres.Classify(op, err)
	}
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RecordRef])
	if err != nil {
		return nil, postgres.Classify(op, err)
	}
	return refs, nil
}

func recordBySubject(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subjectKey string) (Record, error) {
	var r Record
	err := tx.QueryRow(ctx, `SELECT workspace_id, id, subject_key, owner_id, latest_revision_no, accepted_revision_no, created_by, created_at
		FROM decision_records WHERE workspace_id = $1 AND subject_key = $2`, workspaceID, subjectKey).
		Scan(&r.WorkspaceID, &r.ID, &r.SubjectKey, &r.OwnerID, &r.LatestRevisionNo, &r.AcceptedRevisionNo, &r.CreatedBy, &r.CreatedAt)
	return r, err
}

func revisionsOf(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]Revision, error) {
	rows, err := tx.Query(ctx, `SELECT revision_no, title, context, chosen_option_key, chosen_summary, chosen_rationale,
		reconsiders, coalesce(what_changed, ''), proposed_via, author_id, created_at, content_hash
		FROM decision_revisions WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	revs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Revision, error) {
		var r Revision
		var hash []byte
		if err := row.Scan(&r.RevisionNo, &r.Title, &r.Context, &r.Chosen.Key, &r.Chosen.Summary, &r.Chosen.Rationale,
			&r.Reconsiders, &r.WhatChanged, &r.ProposedVia, &r.AuthorID, &r.CreatedAt, &hash); err != nil {
			return r, err
		}
		r.ContentHash = [32]byte(hash) // 32 bytes by decision_revisions_content_hash_check
		return r, nil
	})
	if err != nil {
		return nil, err
	}
	index := make(map[int]int, len(revs))
	for i, r := range revs {
		index[r.RevisionNo] = i
	}

	rows, err = tx.Query(ctx, `SELECT revision_no, option_key, summary, rejection_reason FROM decision_alternatives
		WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no, ordinal`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	var n int
	var a Alternative
	if _, err := pgx.ForEachRow(rows, []any{&n, &a.Key, &a.Summary, &a.RejectionReason}, func() error {
		revs[index[n]].Alternatives = append(revs[index[n]].Alternatives, a)
		return nil
	}); err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, `SELECT revision_no, label, url FROM revision_references
		WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no, ordinal`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	var ref Reference
	if _, err := pgx.ForEachRow(rows, []any{&n, &ref.Label, &ref.URL}, func() error {
		revs[index[n]].References = append(revs[index[n]].References, ref)
		return nil
	}); err != nil {
		return nil, err
	}
	return revs, nil
}

func decisionsOf(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) (map[int]HumanDecision, error) {
	rows, err := tx.Query(ctx, `SELECT id, revision_no, content_hash, outcome, coalesce(reason, ''), decided_by, decided_at
		FROM human_decisions WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	out := map[int]HumanDecision{}
	var d HumanDecision
	var hash []byte
	_, err = pgx.ForEachRow(rows, []any{&d.ID, &d.RevisionNo, &hash, &d.Outcome, &d.Reason, &d.DecidedBy, &d.DecidedAt}, func() error {
		d.ContentHash = [32]byte(hash)
		out[d.RevisionNo] = d
		return nil
	})
	return out, err
}

func matchesOf(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) (map[int]ReproposalMatch, error) {
	rows, err := tx.Query(ctx, `SELECT revision_no, option_key, acknowledged, matched_revision_no, matched_source
		FROM reproposal_matches WHERE workspace_id = $1 AND decision_id = $2 ORDER BY revision_no`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	out := map[int]ReproposalMatch{}
	var n int
	var m ReproposalMatch
	_, err = pgx.ForEachRow(rows, []any{&n, &m.OptionKey, &m.Acknowledged, &m.MatchedRevisionNo, &m.MatchedSource}, func() error {
		out[n] = m
		return nil
	})
	return out, err
}
