package validity

import (
	"context"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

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
