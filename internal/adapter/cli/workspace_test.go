package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// createRun is one `workspace create` and what it printed.
type createRun struct {
	code           int
	stdout, stderr string
}

// runCreate runs the CLI with the application-role test database and issuer as
// the configured OIDC issuer (empty: not configured).
func runCreate(t testing.TB, issuer string, args ...string) createRun {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cfg := config.Config{DatabaseURL: postgrestest.URL(t), OIDCIssuer: issuer}
	code := Run(postgrestest.Context(t), cfg, append([]string{"workspace", "create"}, args...), &stdout, &stderr)
	return createRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// workspaceRows counts the workspaces with slug: an assertion-only SELECT (TEST-DB-08).
func workspaceRows(t testing.TB, env tenancytest.Env, slug string) int {
	t.Helper()
	var n int
	if err := env.Pool.QueryRow(postgrestest.Context(t), `SELECT count(*) FROM workspaces WHERE slug = $1`, slug).Scan(&n); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	return n
}

// identityRows counts the identities of a workspace: an assertion-only SELECT (TEST-DB-08).
func identityRows(t testing.TB, env tenancytest.Env, ws uuid.UUID) int {
	t.Helper()
	var n int
	if err := postgrestest.In(env.Pool, ws).QueryRow(postgrestest.Context(t), `SELECT count(*) FROM identities WHERE workspace_id = $1`, ws).Scan(&n); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	return n
}

// createdDoc decodes the one cohivela.workspace.v1 document on stdout, as a
// generic map so the exact set of keys can be asserted (TEST-E2E-04).
func createdDoc(t testing.TB, r createRun) map[string]any {
	t.Helper()
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	if err := dec.Decode(&doc); err != nil || dec.More() || doc["schema"] != "cohivela.workspace.v1" {
		t.Fatalf("stdout = %q (%v), want one cohivela.workspace.v1 document", r.stdout, err)
	}
	return doc
}

func keysOf(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func TestIntegrationWorkspaceCreateRefusesTheFirstHumanFlagsItCannotUse(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	other := "https://other-" + canary + ".example.com"
	tests := []struct {
		name      string
		configure string // COHIVELA_OIDC_ISSUER
		flags     []string
		code      int
		stderr    string // the exact line, or the start of it for a usage error
	}{
		{"an issuer without a subject is a usage error", testIssuer, []string{"--first-human-issuer", testIssuer},
			ExitUsage, "cohivela: usage: workspace create needs --first-human-issuer and --first-human-subject together\n"},
		{"a subject without an issuer is a usage error", testIssuer, []string{"--first-human-subject", canary},
			ExitUsage, "cohivela: usage: workspace create needs --first-human-issuer and --first-human-subject together\n"},
		{"an issuer other than the configured one is refused", testIssuer, []string{"--first-human-issuer", other, "--first-human-subject", canary},
			ExitUsage, "cohivela: invalid: cli.workspace (flag=--first-human-issuer rule=issuer_mismatch variable=COHIVELA_OIDC_ISSUER)\n"},
		{"the issuer is compared as a string, not normalized", testIssuer, []string{"--first-human-issuer", testIssuer + "/", "--first-human-subject", canary},
			ExitUsage, "cohivela: invalid: cli.workspace (flag=--first-human-issuer rule=issuer_mismatch variable=COHIVELA_OIDC_ISSUER)\n"},
		{"no configured issuer is a mismatch", "", []string{"--first-human-issuer", testIssuer, "--first-human-subject", canary},
			ExitUsage, "cohivela: invalid: cli.workspace (flag=--first-human-issuer rule=issuer_mismatch variable=COHIVELA_OIDC_ISSUER)\n"},
		{"a subject over 255 characters is invalid", testIssuer, []string{"--first-human-issuer", testIssuer, "--first-human-subject", canary + strings.Repeat("é", 256)},
			ExitUsage, "cohivela: invalid: tenancy.CreateWorkspace (field=first_human_subject rule=max_chars)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			slug := env.IDs.New().String()
			r := runCreate(t, tt.configure, append([]string{slug, "--name", "N", "--first-human", "lead"}, tt.flags...)...)
			if r.code != tt.code || !strings.HasPrefix(r.stderr, tt.stderr) || r.stdout != "" {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d, nothing, %q", r.code, r.stdout, r.stderr, tt.code, tt.stderr)
			}
			if strings.HasPrefix(tt.stderr, "cohivela: invalid") && r.stderr != tt.stderr {
				t.Errorf("stderr = %q, want exactly %q", r.stderr, tt.stderr)
			}
			// No value of the command line or of the environment is echoed (GO-LOG-02, GO-SEC-01).
			for _, secret := range []string{canary, testIssuer} {
				if strings.Contains(r.stderr, secret) {
					t.Errorf("stderr = %q holds %q", r.stderr, secret)
				}
			}
			if n := workspaceRows(t, env, slug); n != 0 {
				t.Errorf("workspaces with the slug = %d, want 0 (nothing written)", n)
			}
		})
	}

	t.Run("with --json the refusal is also the error document", func(t *testing.T) {
		t.Parallel()
		slug := env.IDs.New().String()
		r := runCreate(t, testIssuer, slug, "--name", "N", "--first-human", "lead", "--first-human-issuer", other, "--first-human-subject", canary, "--json")
		var doc struct {
			Schema string `json:"schema"`
			Error  struct {
				Code    string            `json:"code"`
				Details map[string]string `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc.Schema != "cohivela.error.v1" || doc.Error.Code != string(errs.Invalid) ||
			doc.Error.Details["rule"] != "issuer_mismatch" || doc.Error.Details["variable"] != config.EnvOIDCIssuer {
			t.Errorf("stdout = %q (%v), want the invalid / issuer_mismatch error document", r.stdout, err)
		}
		if r.code != ExitUsage || r.stderr != "cohivela: invalid: cli.workspace (flag=--first-human-issuer rule=issuer_mismatch variable=COHIVELA_OIDC_ISSUER)\n" {
			t.Errorf("exit %d, stderr %q, want %d and the error line", r.code, r.stderr, ExitUsage)
		}
		if strings.Contains(r.stdout, canary) || strings.Contains(r.stdout, testIssuer) {
			t.Errorf("stdout = %q echoes a value", r.stdout)
		}
		if n := workspaceRows(t, env, slug); n != 0 {
			t.Errorf("workspaces with the slug = %d, want 0 (nothing written)", n)
		}
	})
}

func TestIntegrationWorkspaceCreateLinksTheFirstHumanSoTheyCanLogIn(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)

	// Each subtest bounds its own I/O: a context made here would start its ten seconds
	// before the parallel subtests get a slot, and a busy package could use them up.
	t.Run("json document", func(t *testing.T) {
		t.Parallel()
		slug, subject := env.IDs.New().String(), "sub-"+uuid.NewString()
		r := runCreate(t, testIssuer, slug, "--name", "Payments", "--first-human", "lead", "--first-human-issuer", testIssuer, "--first-human-subject", subject, "--json")
		if r.code != ExitOK || r.stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and nothing: workspace create takes no idempotency key", r.code, r.stderr)
		}
		doc := createdDoc(t, r)
		if got, want := keysOf(doc), []string{"created_at", "first_human", "first_human_identity", "id", "name", "schema", "slug"}; !slices.Equal(got, want) {
			t.Errorf("document keys = %v, want %v", got, want)
		}
		identity, _ := doc["first_human_identity"].(map[string]any)
		if got, want := keysOf(identity), []string{"issuer", "subject"}; !slices.Equal(got, want) || identity["issuer"] != testIssuer || identity["subject"] != subject {
			t.Errorf("first_human_identity = %v, want only issuer and subject, as given", identity)
		}
		human, _ := doc["first_human"].(map[string]any)

		ctx := postgrestest.Context(t) // after the command, which has its own
		actor, err := env.Tenancy.AuthenticateIdentity(ctx, slug, testIssuer, subject)
		if err != nil || actor.WorkspaceID.String() != doc["id"] || actor.PrincipalID.String() != human["id"] || actor.Kind != tenancy.KindHuman {
			t.Errorf("AuthenticateIdentity = (%+v, %v), want the first human %v of workspace %v", actor, err, human["id"], doc["id"])
		}
		if resolved, err := env.Tenancy.ResolveActor(ctx, slug, "lead"); err != nil || resolved != actor {
			t.Errorf("ResolveActor(lead) = (%+v, %v), want the same human", resolved, err)
		}
		if n := identityRows(t, env, actor.WorkspaceID); n != 1 {
			t.Errorf("identities in the workspace = %d, want 1", n)
		}
	})

	t.Run("text output names the link", func(t *testing.T) {
		t.Parallel()
		slug, subject := env.IDs.New().String(), "sub-"+uuid.NewString()
		r := runCreate(t, testIssuer, slug, "--name", "Payments", "--first-human", "lead", "--first-human-issuer", testIssuer, "--first-human-subject", subject)
		actor, err := env.Tenancy.AuthenticateIdentity(postgrestest.Context(t), slug, testIssuer, subject) // a deadline of its own, as the command has
		if err != nil {
			t.Fatalf("AuthenticateIdentity = %v, want the first human", err)
		}
		want := fmt.Sprintf("workspace %s created (id %s)\nfirst human lead (id %s)\nlead linked to %s %s\n", slug, actor.WorkspaceID, actor.PrincipalID, testIssuer, subject)
		if r.code != ExitOK || r.stdout != want || r.stderr != "" {
			t.Errorf("exit %d, stdout %q, stderr %q; want 0, %q, nothing", r.code, r.stdout, r.stderr, want)
		}
	})
}

func TestIntegrationWorkspaceCreateRerunIsTheSlugConflictAndLinksNothing(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	// Every call has a deadline of its own: the commands between them each take
	// their time, and a budget made here would run out under load.
	slug, subject, later := env.IDs.New().String(), "sub-"+uuid.NewString(), "sub-"+uuid.NewString()
	args := []string{slug, "--name", "Payments", "--first-human", "lead", "--first-human-issuer", testIssuer, "--first-human-subject", subject}
	if r := runCreate(t, testIssuer, args...); r.code != ExitOK {
		t.Fatalf("first run: exit %d, stderr %q", r.code, r.stderr)
	}
	first, err := env.Tenancy.AuthenticateIdentity(postgrestest.Context(t), slug, testIssuer, subject)
	if err != nil {
		t.Fatalf("AuthenticateIdentity = %v, want the first human", err)
	}

	const conflict = "cohivela: conflict: tenancy.CreateWorkspace (field=slug rule=taken)\n"
	for name, again := range map[string][]string{
		"the same command":           args,
		"another human and identity": {slug, "--name", "Payments", "--first-human", "other", "--first-human-issuer", testIssuer, "--first-human-subject", later},
	} {
		r := runCreate(t, testIssuer, again...)
		if r.code != ExitConflict || r.stdout != "" || r.stderr != conflict {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want %d, nothing, %q", name, r.code, r.stdout, r.stderr, ExitConflict, conflict)
		}
	}
	if _, err := env.Tenancy.AuthenticateIdentity(postgrestest.Context(t), slug, testIssuer, later); errs.KindOf(err) != errs.Unauthenticated {
		t.Errorf("AuthenticateIdentity(second identity) = %v, want unauthenticated: the refused run linked nothing", err)
	}
	if again, err := env.Tenancy.AuthenticateIdentity(postgrestest.Context(t), slug, testIssuer, subject); err != nil || again != first {
		t.Errorf("AuthenticateIdentity(first identity) = (%+v, %v), want still %+v", again, err, first)
	}
	if n := identityRows(t, env, first.WorkspaceID); n != 1 {
		t.Errorf("identities in the workspace = %d, want 1", n)
	}
}

func TestIntegrationWorkspaceCreateWithoutTheFlagsIsUnchanged(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)

	t.Run("json document has no first_human_identity", func(t *testing.T) {
		t.Parallel()
		slug := env.IDs.New().String()
		r := runCreate(t, "", slug, "--name", "Payments", "--first-human", "lead", "--json")
		if r.code != ExitOK || r.stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and nothing (no issuer needs to be configured)", r.code, r.stderr)
		}
		doc := createdDoc(t, r)
		if got, want := keysOf(doc), []string{"created_at", "first_human", "id", "name", "schema", "slug"}; !slices.Equal(got, want) {
			t.Errorf("document keys = %v, want %v", got, want)
		}
		actor, err := env.Tenancy.ResolveActor(postgrestest.Context(t), slug, "lead")
		if err != nil {
			t.Fatalf("ResolveActor = %v", err)
		}
		if n := identityRows(t, env, actor.WorkspaceID); n != 0 {
			t.Errorf("identities in the workspace = %d, want 0", n)
		}
	})

	t.Run("text output is the two lines", func(t *testing.T) {
		t.Parallel()
		slug := env.IDs.New().String()
		r := runCreate(t, testIssuer, slug, "--name", "Payments", "--first-human", "lead")
		actor, err := env.Tenancy.ResolveActor(postgrestest.Context(t), slug, "lead")
		if err != nil {
			t.Fatalf("ResolveActor = %v", err)
		}
		want := fmt.Sprintf("workspace %s created (id %s)\nfirst human lead (id %s)\n", slug, actor.WorkspaceID, actor.PrincipalID)
		if r.code != ExitOK || r.stdout != want || r.stderr != "" {
			t.Errorf("exit %d, stdout %q, stderr %q; want 0, %q, nothing", r.code, r.stdout, r.stderr, want)
		}
	})
}
