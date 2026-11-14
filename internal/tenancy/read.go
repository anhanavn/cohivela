package tenancy

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// PrincipalTx reads a principal of the workspace inside the caller's
// transaction, disabled or not, for example to label who wrote a text. A
// principal that does not exist, or exists in another workspace, is
// errs.NotFound.
func PrincipalTx(ctx context.Context, tx postgres.DBTX, workspaceID, id uuid.UUID) (Principal, error) {
	const op = "tenancy.PrincipalTx"
	p, err := principalByID(ctx, tx, workspaceID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, errs.E(errs.NotFound, op, map[string]string{"rule": "no_principal"}, err)
	}
	if err != nil {
		return Principal{}, postgres.Classify(op, err)
	}
	return p, nil
}
