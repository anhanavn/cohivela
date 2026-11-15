package tenancy_test

import (
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

func TestIntegrationPrincipalTxReadsOnlyItsWorkspace(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	_, other := env.Workspace(t)
	agent := env.Principal(t, human, tenancy.KindAgent)
	read := func(ws, id tenancy.Actor) (tenancy.Principal, error) {
		var p tenancy.Principal
		err := postgres.InReadTx(postgrestest.Context(t), env.Pool, ws.WorkspaceID, func(tx pgx.Tx) error {
			var err error
			p, err = tenancy.PrincipalTx(postgrestest.Context(t), tx, ws.WorkspaceID, id.PrincipalID)
			return err
		})
		return p, err
	}
	if p, err := read(human, agent); err != nil || p.ID != agent.PrincipalID || p.Kind != tenancy.KindAgent {
		t.Errorf("PrincipalTx = (%+v, %v), want the agent", p, err)
	}
	if _, err := read(other, agent); errs.KindOf(err) != errs.NotFound {
		t.Errorf("PrincipalTx from another workspace: %v, want not_found", err)
	}
}
