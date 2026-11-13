package validity

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Constraint names from migration 00005 that a write can reach once the
// service has validated its input (SQL-ERR-01).
const (
	conDeclarationsPK        = "decision_dependencies_pkey"
	conDeclarerKind          = "decision_dependencies_declarer_kind_fk"
	conVersionsRecordedBy    = "dependency_versions_recorded_by_fk"
	conObservationsRevision  = "validation_observations_revision_fk"
	conObservationsAccepted  = "validation_observations_accepted_fk"
	conObservationsValidator = "validation_observations_validator_kind_fk"
	ruleHumanPrincipal       = "human_principal_in_workspace"
	rulePrincipalInWorkspace = "principal_in_workspace"
)

func mapWriteError(op string, err error) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return postgres.Classify(op, err)
	}
	switch pgErr.ConstraintName {
	case conDeclarationsPK:
		return errs.E(errs.Conflict, op, map[string]string{"rule": "already_declared"}, err)
	case conDeclarerKind, conObservationsValidator:
		return errs.E(errs.Invalid, op, map[string]string{"field": "actor", "rule": ruleHumanPrincipal}, err)
	case conVersionsRecordedBy:
		return errs.E(errs.Invalid, op, map[string]string{"field": "actor", "rule": rulePrincipalInWorkspace}, err)
	case conObservationsRevision:
		// The hash names content other than the revision's: the human reviewed something else.
		return errs.E(errs.RevisionConflict, op, map[string]string{"field": "content_hash", "rule": "content_changed"}, err)
	case conObservationsAccepted:
		// Unreachable after the FOR SHARE check of the accepted revision; kept so the key never falls back.
		return errs.E(errs.RevisionConflict, op, map[string]string{"rule": "not_accepted_revision"}, err)
	}
	return postgres.Classify(op, err)
}

// ensureDependency adds key to the workspace's catalog unless it is there.
func ensureDependency(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, key string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO dependencies (workspace_id, dependency_key, created_at) VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, dependency_key) DO NOTHING`, workspaceID, key, now)
	return err
}

func insertDeclaration(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, d Declaration) error {
	_, err := tx.Exec(ctx, `INSERT INTO decision_dependencies (workspace_id, decision_id, dependency_key, declared_by, declared_at)
		VALUES ($1, $2, $3, $4, $5)`, workspaceID, d.DecisionID, d.DependencyKey, d.DeclaredBy, d.DeclaredAt)
	return err
}

func declarationOf(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, key string) (Declaration, error) {
	d := Declaration{DecisionID: decisionID, DependencyKey: key}
	err := tx.QueryRow(ctx, `SELECT declared_by, declared_at FROM decision_dependencies
		WHERE workspace_id = $1 AND decision_id = $2 AND dependency_key = $3`, workspaceID, decisionID, key).Scan(&d.DeclaredBy, &d.DeclaredAt)
	return d, err
}

// nextSeq creates the dependency or advances its latest_seq in one statement.
// The row lock serializes concurrent recorders of a key, so sequences are
// gap-free without a retry loop (SQL-LOCK-08).
func nextSeq(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, key string, now time.Time) (int, error) {
	var seq int
	err := tx.QueryRow(ctx, `INSERT INTO dependencies (workspace_id, dependency_key, latest_seq, created_at) VALUES ($1, $2, 1, $3)
		ON CONFLICT (workspace_id, dependency_key) DO UPDATE SET latest_seq = dependencies.latest_seq + 1
		RETURNING latest_seq`, workspaceID, key, now).Scan(&seq)
	return seq, err
}

func insertVersion(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, v Version) error {
	_, err := tx.Exec(ctx, `INSERT INTO dependency_versions (workspace_id, dependency_key, seq, version_label, content_hash,
		observed_at, recorded_by, recorded_at, source) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		workspaceID, v.DependencyKey, v.Seq, v.Label, v.ContentHash[:], v.ObservedAt, v.RecordedBy, v.RecordedAt, v.Source)
	return err
}

func versionAt(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, key string, seq int) (Version, error) {
	v := Version{DependencyKey: key, Seq: seq}
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT version_label, content_hash, observed_at, source, recorded_by, recorded_at
		FROM dependency_versions WHERE workspace_id = $1 AND dependency_key = $2 AND seq = $3`, workspaceID, key, seq).
		Scan(&v.Label, &hash, &v.ObservedAt, &v.Source, &v.RecordedBy, &v.RecordedAt)
	if err != nil {
		return Version{}, err
	}
	v.ContentHash = [32]byte(hash) // 32 bytes by dependency_versions_content_hash_check
	return v, nil
}

// lockDeclared lists a record's declared dependencies with their latest
// sequences, locking the dependency rows FOR SHARE in key order (SQL-LOCK-05),
// so no new version of them can commit until the caller's transaction ends.
func lockDeclared(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]declared, error) {
	rows, err := tx.Query(ctx, `SELECT d.dependency_key, d.latest_seq
		FROM decision_dependencies dd
		JOIN dependencies d ON d.workspace_id = dd.workspace_id AND d.dependency_key = dd.dependency_key
		WHERE dd.workspace_id = $1 AND dd.decision_id = $2
		ORDER BY d.dependency_key
		FOR SHARE OF d`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (declared, error) {
		var d declared
		err := row.Scan(&d.Key, &d.LatestSeq)
		return d, err
	})
}

func insertObservation(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, v Validation) error {
	_, err := tx.Exec(ctx, `INSERT INTO validation_observations (workspace_id, id, decision_id, revision_no, content_hash,
		result, rationale, validated_by, validated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		workspaceID, v.ID, v.DecisionID, v.RevisionNo, v.ContentHash[:], v.Result, v.Rationale, v.ValidatedBy, v.ValidatedAt)
	return err
}

// insertCheck stores the check of one version, copying the version's hash
// from its row, and returns that hash.
func insertCheck(ctx context.Context, tx postgres.DBTX, workspaceID, validationID uuid.UUID, c CheckedVersion) ([32]byte, error) {
	var hash []byte
	err := tx.QueryRow(ctx, `INSERT INTO validation_checks (workspace_id, validation_id, dependency_key, seq, content_hash)
		SELECT workspace_id, $2, dependency_key, seq, content_hash FROM dependency_versions
		WHERE workspace_id = $1 AND dependency_key = $3 AND seq = $4
		RETURNING content_hash`, workspaceID, validationID, c.DependencyKey, c.Seq).Scan(&hash)
	if err != nil {
		return [32]byte{}, err // pgx.ErrNoRows: unreachable, the seq was locked as the latest
	}
	return [32]byte(hash), nil
}

// validationByID reads back a validation with its checks for a replay.
func validationByID(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID) (Validation, error) {
	v := Validation{ID: id}
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT decision_id, revision_no, content_hash, result, rationale, validated_by, validated_at
		FROM validation_observations WHERE workspace_id = $1 AND id = $2`, workspaceID, id).
		Scan(&v.DecisionID, &v.RevisionNo, &hash, &v.Result, &v.Rationale, &v.ValidatedBy, &v.ValidatedAt)
	if err != nil {
		return Validation{}, err
	}
	v.ContentHash = [32]byte(hash)
	rows, err := tx.Query(ctx, `SELECT dependency_key, seq, content_hash FROM validation_checks
		WHERE workspace_id = $1 AND validation_id = $2 ORDER BY dependency_key`, workspaceID, id)
	if err != nil {
		return Validation{}, err
	}
	v.Checks, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Check, error) {
		var c Check
		var h []byte
		if err := row.Scan(&c.DependencyKey, &c.Seq, &h); err != nil {
			return c, err
		}
		c.ContentHash = [32]byte(h)
		return c, nil
	})
	if err != nil {
		return Validation{}, err
	}
	if v.Checks == nil {
		v.Checks = []Check{}
	}
	return v, nil
}

// latestVersions lists a record's declared dependencies, by key, with their
// latest recorded version (Seq 0 and a zero hash when none).
func latestVersions(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]LatestVersion, error) {
	rows, err := tx.Query(ctx, `SELECT d.dependency_key, d.latest_seq, v.content_hash
		FROM decision_dependencies dd
		JOIN dependencies d ON d.workspace_id = dd.workspace_id AND d.dependency_key = dd.dependency_key
		LEFT JOIN dependency_versions v ON v.workspace_id = d.workspace_id AND v.dependency_key = d.dependency_key AND v.seq = d.latest_seq
		WHERE dd.workspace_id = $1 AND dd.decision_id = $2
		ORDER BY d.dependency_key`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LatestVersion, error) {
		var l LatestVersion
		var hash []byte
		if err := row.Scan(&l.DependencyKey, &l.Seq, &hash); err != nil {
			return l, err
		}
		if hash != nil {
			l.ContentHash = [32]byte(hash)
		}
		return l, nil
	})
}

// latestValidation reads the validation of a revision with the greatest
// validated_at, ties broken by the greater id (§3.4), or nil.
func latestValidation(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, revisionNo int) (*Validation, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM validation_observations
		WHERE workspace_id = $1 AND decision_id = $2 AND revision_no = $3
		ORDER BY validated_at DESC, id DESC LIMIT 1`, workspaceID, decisionID, revisionNo).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v, err := validationByID(ctx, tx, workspaceID, id)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

const itemColumns = `id, decision_id, dependency_key, accepted_revision_no, fingerprint, validated_seq, latest_seq,
	owner_id, state, opened_at, closed_at, coalesce(close_rule, '')`

func scanItems(rows pgx.Rows) ([]Item, error) {
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Item, error) {
		var it Item
		var fp []byte
		if err := row.Scan(&it.ID, &it.DecisionID, &it.DependencyKey, &it.AcceptedRevisionNo, &fp, &it.ValidatedSeq, &it.LatestSeq,
			&it.OwnerID, &it.State, &it.OpenedAt, &it.ClosedAt, &it.CloseRule); err != nil {
			return it, err
		}
		it.Fingerprint = [32]byte(fp) // 32 bytes by revalidation_items_fingerprint_check
		return it, nil
	})
}

func openItems(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]Item, error) {
	rows, err := tx.Query(ctx, `SELECT `+itemColumns+` FROM revalidation_items
		WHERE workspace_id = $1 AND decision_id = $2 AND state = 'open' ORDER BY opened_at, id`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	return scanItems(rows)
}

// lockOpenItems is openItems for the scan: it locks the open items FOR
// UPDATE in ID order (SQL-LOCK-05). At REPEATABLE READ, an item another scan
// closed after this snapshot began raises 40001 here, so the record is
// retried from a fresh snapshot instead of opening a second item for a
// fingerprint that was just resolved (§8.9).
func lockOpenItems(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]Item, error) {
	rows, err := tx.Query(ctx, `SELECT `+itemColumns+` FROM revalidation_items
		WHERE workspace_id = $1 AND decision_id = $2 AND state = 'open' ORDER BY id FOR UPDATE`, workspaceID, decisionID)
	if err != nil {
		return nil, err
	}
	return scanItems(rows)
}

func listItems(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, state ItemState) ([]Item, error) {
	rows, err := tx.Query(ctx, `SELECT `+itemColumns+` FROM revalidation_items
		WHERE workspace_id = $1 AND ($2 = '' OR state = $2) ORDER BY opened_at, id`, workspaceID, string(state))
	if err != nil {
		return nil, err
	}
	return scanItems(rows)
}

// insertItem opens an item unless an open item with its fingerprint exists
// (the partial unique index of §4.5); created reports which.
func insertItem(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, it Item) (created bool, err error) {
	tag, err := tx.Exec(ctx, `INSERT INTO revalidation_items (workspace_id, id, decision_id, dependency_key, accepted_revision_no,
		fingerprint, validated_seq, latest_seq, owner_id, opened_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (workspace_id, decision_id, fingerprint) WHERE state = 'open' DO NOTHING`,
		workspaceID, it.ID, it.DecisionID, it.DependencyKey, it.AcceptedRevisionNo, it.Fingerprint[:], it.ValidatedSeq, it.LatestSeq, it.OwnerID, it.OpenedAt)
	return tag.RowsAffected() == 1, err
}

var errItemNotOpen = errors.New("revalidation item is not open")

// closeItem is the conditional close of §4.5.
func closeItem(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID, to ItemState, rule CloseRule, now time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE revalidation_items SET state = $3, closed_at = $4, close_rule = $5
		WHERE workspace_id = $1 AND id = $2 AND state = 'open'`, workspaceID, id, to, now, rule)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errItemNotOpen
	}
	return nil
}

func insertTransition(ctx context.Context, tx postgres.DBTX, workspaceID, itemID uuid.UUID, to, from ItemState, rule CloseRule, actorID uuid.UUID, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO revalidation_item_transitions (workspace_id, item_id, to_state, from_state, close_rule, actor_id, at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7)`, workspaceID, itemID, to, from, rule, actorID, at)
	return err
}
