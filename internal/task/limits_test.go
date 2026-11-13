package task_test

import (
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// TestIntegrationTaskLimitsAtTheBoundary checks each service limit of §7.9
// exactly at the limit and one past it, with multi-byte text (TEST-UNIT-07).
func TestIntegrationTaskLimitsAtTheBoundary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.create(t, f.human)
	create := func(title, objective string) error {
		_, err := f.tasks.Create(postgrestest.Context(t), f.agent, task.CreateInput{Title: title, Objective: objective, Kind: task.KindOther,
			OwnerID: f.human.PrincipalID, IdempotencyKey: tenancytest.NewKey()})
		return err
	}
	subject := func(key string) error {
		return f.tasks.AddSubject(postgrestest.Context(t), f.agent, task.AddSubjectInput{TaskID: tk.ID, SubjectKey: key, IdempotencyKey: tenancytest.NewKey()})
	}
	tests := []struct {
		name  string
		run   func() error
		valid bool
	}{
		{"title of 200 characters", func() error { return create(strings.Repeat("é", 200), "O") }, true},
		{"title of 201 characters", func() error { return create(strings.Repeat("é", 201), "O") }, false},
		{"objective of 8192 bytes", func() error { return create("T", strings.Repeat("é", 4096)) }, true},
		{"objective of 8193 bytes", func() error { return create("T", strings.Repeat("é", 4096)+"a") }, false},
		{"subject key of 128 characters", func() error { return subject(strings.Repeat("s", 128)) }, true},
		{"subject key of 129 characters", func() error { return subject(strings.Repeat("s", 129)) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run()
			if tt.valid && err != nil {
				t.Errorf("error = %v, want nil at the limit", err)
			}
			if !tt.valid && errs.KindOf(err) != errs.Invalid {
				t.Errorf("error = %v, want invalid past the limit", err)
			}
		})
	}
}
