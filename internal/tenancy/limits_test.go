package tenancy_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// TestIntegrationTenancyLimitsAtTheBoundary checks each service limit of §7.9
// exactly at the limit and one past it, with multi-byte text where the limit
// counts characters (TEST-UNIT-07).
func TestIntegrationTenancyLimitsAtTheBoundary(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	_, human := env.Workspace(t)
	workspace := func(slug, name string) error {
		if slug == "" {
			slug = env.IDs.New().String()
		}
		_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: slug, Name: name, FirstHumanHandle: "lead"})
		return err
	}
	firstHumanIssuer := func(issuer string) error {
		_, err := env.Tenancy.CreateWorkspace(postgrestest.Context(t), tenancy.CreateWorkspaceInput{Slug: env.IDs.New().String(), Name: "N", FirstHumanHandle: "lead",
			FirstHumanIssuer: issuer, FirstHumanSubject: "s"})
		return err
	}
	principal := func(handle, displayName string) error {
		_, err := env.Tenancy.AddPrincipal(postgrestest.Context(t), human, tenancy.AddPrincipalInput{Handle: handle, DisplayName: displayName,
			Kind: tenancy.KindAgent, IdempotencyKey: tenancytest.NewKey()})
		return err
	}
	unique := func(n int) string { // n lower-case characters, random part first
		s := []rune(strings.ReplaceAll(env.IDs.New().String()+env.IDs.New().String(), "-", ""))
		slices.Reverse(s) // a UUIDv7 starts with its timestamp and ends with random bits
		return (string(s) + strings.Repeat("z", n))[:n]
	}
	tests := []struct {
		name  string
		run   func() error
		valid bool
	}{
		// A 3-character slug can repeat across runs of the never-truncated test
		// database; conflict then still proves the format was accepted.
		{"slug of 3 characters", func() error {
			if err := workspace(unique(3), "N"); errs.KindOf(err) != errs.Conflict {
				return err
			}
			return nil
		}, true},
		{"slug of 2 characters", func() error { return workspace(unique(2), "N") }, false},
		{"slug of 64 characters", func() error { return workspace(unique(64), "N") }, true},
		{"slug of 65 characters", func() error { return workspace(unique(65), "N") }, false},
		{"name of 200 characters", func() error { return workspace("", strings.Repeat("é", 200)) }, true},
		{"name of 201 characters", func() error { return workspace("", strings.Repeat("é", 201)) }, false},
		{"first human issuer of 2,048 characters", func() error {
			return firstHumanIssuer("https://" + strings.Repeat("i", tenancy.MaxIssuerChars-len("https://")))
		}, true},
		{"first human issuer of 2,049 characters", func() error {
			return firstHumanIssuer("https://" + strings.Repeat("i", tenancy.MaxIssuerChars-len("https://")+1))
		}, false},
		{"handle of 64 characters", func() error { return principal(unique(64), "") }, true},
		{"handle of 65 characters", func() error { return principal(unique(65), "") }, false},
		{"display name of 200 characters", func() error { return principal(unique(10), strings.Repeat("é", 200)) }, true},
		{"display name of 201 characters", func() error { return principal(unique(10), strings.Repeat("é", 201)) }, false},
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
