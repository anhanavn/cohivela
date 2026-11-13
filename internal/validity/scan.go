package validity

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// ScanResult counts what one scan changed.
type ScanResult struct {
	Records  int // records with an accepted revision that were scanned
	Created  int
	Resolved int
	Obsolete int
}

func (r *ScanResult) add(o ScanResult) {
	r.Records += o.Records
	r.Created += o.Created
	r.Resolved += o.Resolved
	r.Obsolete += o.Obsolete
}

// Scan derives the validity of every record with an accepted revision and
// routes changes to owners (§3.4, §5.4): per record, in its own REPEATABLE
// READ transaction, it closes open items by the ordered rules, then ensures
// one open item per current fingerprint. It is idempotent and safe to run
// concurrently with itself; a serialization failure retries that record.
// Humans and services scan (§3.7).
//
// Errors: Forbidden (agent or unknown kind), Unavailable. Records scanned
// before an error keep their changes; running the scan again completes it.
func (s *Service) Scan(ctx context.Context, actor tenancy.Actor) (ScanResult, error) {
	const op = "validity.Scan"
	if err := tenancy.RequireKind(op, actor, tenancy.KindHuman, tenancy.KindService); err != nil {
		return ScanResult{}, err
	}
	var refs []decision.RecordRef
	if err := postgres.InReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		refs, err = decision.AcceptedRevisions(ctx, tx, actor.WorkspaceID)
		return err
	}); err != nil {
		return ScanResult{}, err
	}
	var total ScanResult
	for _, ref := range refs {
		var r ScanResult
		err := postgres.InSnapshotTx(ctx, s.pool, func(tx pgx.Tx) error {
			var err error
			r, err = s.scanRecord(ctx, tx, op, actor, ref.DecisionID) // r is replaced on every attempt (SQL-TX-04)
			return err
		})
		if err != nil {
			return total, err
		}
		total.add(r)
	}
	return total, nil
}

// scanRecord closes and opens the items of one record from one snapshot.
// Items are closed before new ones are inserted, so a fingerprint that comes
// back after its item closed opens a fresh item in the same run.
func (s *Service) scanRecord(ctx context.Context, tx pgx.Tx, op string, actor tenancy.Actor, decisionID uuid.UUID) (ScanResult, error) {
	ws := actor.WorkspaceID
	rec, err := decision.RecordForShare(ctx, tx, ws, decisionID)
	if err != nil {
		return ScanResult{}, err
	}
	if rec.AcceptedRevisionNo == nil {
		return ScanResult{}, nil // unreachable: an accepted pointer never goes back to NULL
	}
	accepted := *rec.AcceptedRevisionNo
	a, err := assess(ctx, tx, ws, decisionID, rec.AcceptedRevisionNo)
	if err != nil {
		return ScanResult{}, postgres.Classify(op, err)
	}
	open, err := openItems(ctx, tx, ws, decisionID)
	if err != nil {
		return ScanResult{}, postgres.Classify(op, err)
	}
	current := make(map[[32]byte]bool, len(a.Fingerprints))
	for _, f := range a.Fingerprints {
		current[f.Hash] = true
	}

	res := ScanResult{Records: 1}
	now := s.clock.Now()
	for _, item := range open {
		rule := CloseRuleFor(item, accepted, a.LastValidation, current)
		if rule == "" {
			continue
		}
		to := ItemObsolete
		if rule == RuleValidated {
			to = ItemResolved
		}
		if err := closeItem(ctx, tx, ws, item.ID, to, rule, now); err != nil {
			return ScanResult{}, closeError(op, err)
		}
		if err := insertTransition(ctx, tx, ws, item.ID, to, ItemOpen, rule, actor.PrincipalID, now); err != nil {
			return ScanResult{}, postgres.Classify(op, err)
		}
		if to == ItemResolved {
			res.Resolved++
		} else {
			res.Obsolete++
		}
	}
	for _, f := range a.Fingerprints {
		item := Item{ID: s.ids.New(), DecisionID: decisionID, DependencyKey: f.DependencyKey, AcceptedRevisionNo: accepted,
			Fingerprint: f.Hash, ValidatedSeq: f.ValidatedSeq, LatestSeq: f.LatestSeq, OwnerID: rec.OwnerID, State: ItemOpen, OpenedAt: now}
		created, err := insertItem(ctx, tx, ws, item)
		if err != nil {
			return ScanResult{}, postgres.Classify(op, err)
		}
		if !created {
			continue // the open item for this fingerprint exists
		}
		if err := insertTransition(ctx, tx, ws, item.ID, ItemOpen, "", "", actor.PrincipalID, now); err != nil {
			return ScanResult{}, postgres.Classify(op, err)
		}
		res.Created++
	}
	return res, nil
}

// closeError classifies a failed close. Zero rows cannot happen at
// REPEATABLE READ (a concurrent close raises 40001 instead), so it is a bug
// reported as unavailable.
func closeError(op string, err error) error {
	if errors.Is(err, errItemNotOpen) {
		return errs.E(errs.Unavailable, op, map[string]string{"rule": "item_not_open"}, err)
	}
	return postgres.Classify(op, err)
}

// Assess derives the validity of a record's accepted revision inside the
// caller's transaction, which should be a snapshot. accepted is nil when the
// record has none.
func Assess(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID, accepted *int) (Assessment, error) {
	a, err := assess(ctx, tx, workspaceID, decisionID, accepted)
	if err != nil {
		return Assessment{}, postgres.Classify("validity.Assess", err)
	}
	return a, nil
}

func assess(ctx context.Context, tx postgres.DBTX, ws, decisionID uuid.UUID, accepted *int) (Assessment, error) {
	latest, err := latestVersions(ctx, tx, ws, decisionID)
	if err != nil {
		return Assessment{}, err
	}
	var last *Validation
	if accepted != nil {
		if last, err = latestValidation(ctx, tx, ws, decisionID, *accepted); err != nil {
			return Assessment{}, err
		}
	}
	return Derive(accepted, latest, last), nil
}

// OpenItems lists a record's open items inside the caller's transaction.
func OpenItems(ctx context.Context, tx postgres.DBTX, workspaceID, decisionID uuid.UUID) ([]Item, error) {
	items, err := openItems(ctx, tx, workspaceID, decisionID)
	if err != nil {
		return nil, postgres.Classify("validity.OpenItems", err)
	}
	return items, nil
}

// ItemFilter selects items; a zero State lists every state.
type ItemFilter struct {
	State ItemState
}

// ListItems lists the workspace's revalidation items, oldest first. Every
// principal kind may read.
//
// Errors: Invalid (unknown state), Unavailable.
func (s *Service) ListItems(ctx context.Context, actor tenancy.Actor, filter ItemFilter) ([]Item, error) {
	const op = "validity.ListItems"
	switch filter.State {
	case "", ItemOpen, ItemResolved, ItemObsolete:
	default:
		return nil, errs.InvalidField(op, "state", "open_resolved_or_obsolete")
	}
	var items []Item
	err := postgres.InReadTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		if items, err = listItems(ctx, tx, actor.WorkspaceID, filter.State); err != nil {
			return postgres.Classify(op, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}
