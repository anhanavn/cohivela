package brief

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/clock"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// Service builds task briefs.
type Service struct {
	pool  *pgxpool.Pool
	clock clock.Clock
}

// NewService returns a Service over pool, taking generated_at from clk.
func NewService(pool *pgxpool.Pool, clk clock.Clock) *Service {
	return &Service{pool: pool, clock: clk}
}

// Get builds the brief of a task of the actor's workspace from one REPEATABLE
// READ, READ ONLY snapshot across task, decision and validity, so it never
// shows an accepted revision with a validation of another revision (§5.6).
// Every principal kind may read; in M1 the reader must belong to the
// workspace.
//
// Errors: NotFound (no such task in the workspace), Unavailable.
func (s *Service) Get(ctx context.Context, actor tenancy.Actor, taskID uuid.UUID) (Brief, error) {
	var b Brief
	err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
		ws := actor.WorkspaceID
		t, err := task.GetTx(ctx, tx, ws, taskID)
		if err != nil {
			return err
		}
		keys, err := task.SubjectsOf(ctx, tx, ws, taskID)
		if err != nil {
			return err
		}
		creator, err := tenancy.PrincipalTx(ctx, tx, ws, t.CreatedBy)
		if err != nil {
			return err
		}
		subjects := make([]subject, 0, len(keys))
		for _, k := range keys {
			sub, err := readSubject(ctx, tx, ws, k)
			if err != nil {
				return err
			}
			subjects = append(subjects, sub)
		}
		b = build(t, creator.Kind, subjects, s.clock.Now()) // replaced on every attempt (SQL-TX-04)
		return nil
	})
	if err != nil {
		return Brief{}, err
	}
	return b, nil
}

func readSubject(ctx context.Context, tx pgx.Tx, ws uuid.UUID, key string) (subject, error) {
	view, err := decision.ViewBySubject(ctx, tx, ws, key)
	if errs.KindOf(err) == errs.NotFound {
		return subject{Key: key}, nil // stated as an omission, not an error
	}
	if err != nil {
		return subject{}, err
	}
	a, err := validity.Assess(ctx, tx, ws, view.Record.ID, view.Record.AcceptedRevisionNo)
	if err != nil {
		return subject{}, err
	}
	items, err := validity.OpenItems(ctx, tx, ws, view.Record.ID)
	if err != nil {
		return subject{}, err
	}
	return subject{Key: key, View: &view, Validity: a, OpenItems: items}, nil
}
