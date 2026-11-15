package tenancy_test

// Schema tests for the server-mode credential tables (migration 00012,
// architecture/09-server-mode.md §9.3). Setup rows come from the services;
// the statements under test are raw SQL with the workspace ID as $1, each in a
// rolled-back transaction as the application role (TEST-DB-08, TEST-NEG-05).

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pt "github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/tenancy/tenancytest"
)

// credSeed is a workspace with two humans, an agent and a service, a token of
// the agent (revoked) and a live one, a linked identity of the first human, and a disabled
// service.
type credSeed struct {
	ws, human, other, agent, service, token, live string
	subject                                       string
}

func seedCreds(t testing.TB, env tenancytest.Env) credSeed {
	t.Helper()
	ctx := pt.Context(t)
	ws, human := env.Workspace(t)
	other, agent, service := env.Principal(t, human, tenancy.KindHuman), env.Principal(t, human, tenancy.KindAgent), env.Principal(t, human, tenancy.KindService)
	handleOf := func(a tenancy.Actor) string {
		ps, err := env.Tenancy.ListPrincipals(ctx, human)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ps {
			if p.ID == a.PrincipalID {
				return p.Handle
			}
		}
		t.Fatal("no handle")
		return ""
	}
	tk, err := env.Tenancy.IssueToken(ctx, human, tenancy.IssueTokenInput{Handle: handleOf(agent), Label: "L", IdempotencyKey: tenancytest.NewKey()})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := env.Tenancy.RevokeToken(ctx, human, tk.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	live, err := env.Tenancy.IssueToken(ctx, human, tenancy.IssueTokenInput{Handle: handleOf(agent), Label: "L2", IdempotencyKey: tenancytest.NewKey()})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	sub := "sub-" + env.IDs.New().String()
	if _, err := env.Tenancy.LinkIdentity(ctx, human, tenancy.LinkIdentityInput{Handle: handleOf(human), Issuer: issuer, Subject: sub, IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := env.Tenancy.DisablePrincipal(ctx, human, tenancy.DisablePrincipalInput{Handle: handleOf(service), Reason: "R", IdempotencyKey: tenancytest.NewKey()}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	return credSeed{ws: ws.ID.String(), human: human.PrincipalID.String(), other: other.PrincipalID.String(), agent: agent.PrincipalID.String(),
		service: service.PrincipalID.String(), token: tk.ID.String(), live: live.ID.String(), subject: sub}
}

type credRow = map[string]any

// credInsert builds an INSERT of a valid row, adjusted by change, with the
// columns in a fixed order and workspace_id first.
func credInsert(env tenancytest.Env, table string, cols []string, valid func(s credSeed) credRow, change func(s credSeed, r credRow)) func(context.Context, testing.TB) (string, []any) {
	return func(_ context.Context, t testing.TB) (string, []any) {
		s := seedCreds(t, env)
		r := valid(s)
		if change != nil {
			change(s, r)
		}
		ph, args := make([]string, len(cols)), make([]any, len(cols))
		for i, c := range cols {
			ph[i], args[i] = "$"+strconv.Itoa(i+1), r[c]
		}
		return "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ")", args
	}
}

var (
	identityCols    = []string{"workspace_id", "principal_id", "principal_kind", "issuer", "subject", "created_by", "creator_kind", "created_at"}
	tokenCols       = []string{"workspace_id", "id", "principal_id", "holder_kind", "label", "secret_hash", "created_by", "creator_kind", "created_at", "expires_at"}
	revocationCols  = []string{"workspace_id", "token_id", "revoked_by", "revoker_kind", "revoked_at"}
	disablementCols = []string{"workspace_id", "principal_id", "reason", "disabled_by", "disabler_kind", "disabled_at"}
)

func credSet(col string, v any) func(credSeed, credRow) {
	return func(_ credSeed, r credRow) { r[col] = v }
}

func credentialViolations(env tenancytest.Env) []pt.Violation {
	const (
		uv = pt.CodeUniqueViolation
		fk = pt.CodeForeignKeyViolation
		ck = pt.CodeCheckViolation
	)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	identity := func(c func(credSeed, credRow)) func(context.Context, testing.TB) (string, []any) {
		return credInsert(env, "identities", identityCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "principal_id": s.other, "principal_kind": "human", "issuer": issuer, "subject": "new-" + env.IDs.New().String(),
				"created_by": s.human, "creator_kind": "human", "created_at": now}
		}, c)
	}
	token := func(c func(credSeed, credRow)) func(context.Context, testing.TB) (string, []any) {
		return credInsert(env, "tokens", tokenCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "id": env.IDs.New(), "principal_id": s.agent, "holder_kind": "agent", "label": "L",
				"secret_hash": make([]byte, 32), "created_by": s.human, "creator_kind": "human", "created_at": now, "expires_at": now.Add(48 * time.Hour)}
		}, c)
	}
	revocation := func(c func(credSeed, credRow)) func(context.Context, testing.TB) (string, []any) {
		return credInsert(env, "token_revocations", revocationCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "token_id": s.token, "revoked_by": s.human, "revoker_kind": "human", "revoked_at": now}
		}, c)
	}
	disablement := func(c func(credSeed, credRow)) func(context.Context, testing.TB) (string, []any) {
		return credInsert(env, "principal_disablements", disablementCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "principal_id": s.agent, "reason": "R", "disabled_by": s.human, "disabler_kind": "human", "disabled_at": now}
		}, c)
	}
	return []pt.Violation{
		{Name: "the identity again", Constraint: "identities_pkey", Code: uv,
			Setup: identity(func(s credSeed, r credRow) { r["principal_id"], r["subject"] = s.human, s.subject })},
		{Name: "a second identity of the issuer", Constraint: "identities_principal_issuer", Code: uv, Setup: identity(func(s credSeed, r credRow) { r["principal_id"] = s.human })},
		{Name: "agent principal kind", Constraint: "identities_principal_kind_check", Code: ck, Setup: identity(credSet("principal_kind", "agent"))},
		{Name: "agent creator kind", Constraint: "identities_creator_kind_check", Code: ck, Setup: identity(credSet("creator_kind", "agent"))},
		{Name: "http issuer", Constraint: "identities_issuer_check", Code: ck, Setup: identity(credSet("issuer", "http://idp.example.com"))},
		{Name: "empty subject", Constraint: "identities_subject_check", Code: ck, Setup: identity(credSet("subject", ""))},
		{Name: "identity of an agent", Constraint: "identities_principal_kind_fk", Code: fk, Setup: identity(func(s credSeed, r credRow) { r["principal_id"] = s.agent })},
		{Name: "linked by an agent", Constraint: "identities_creator_kind_fk", Code: fk, Setup: identity(func(s credSeed, r credRow) { r["created_by"] = s.agent })},

		{Name: "duplicate id", Constraint: "tokens_pkey", Code: uv, Setup: token(func(s credSeed, r credRow) { r["id"] = s.token })},
		{Name: "human holder kind", Constraint: "tokens_holder_kind_check", Code: ck, Setup: token(credSet("holder_kind", "human"))},
		{Name: "agent creator kind", Constraint: "tokens_creator_kind_check", Code: ck, Setup: token(credSet("creator_kind", "agent"))},
		{Name: "empty label", Constraint: "tokens_label_check", Code: ck, Setup: token(credSet("label", ""))},
		{Name: "31-byte hash", Constraint: "tokens_secret_hash_check", Code: ck, Setup: token(credSet("secret_hash", make([]byte, 31)))},
		{Name: "lifetime over a year", Constraint: "tokens_expiry_check", Code: ck, Setup: token(credSet("expires_at", now.Add(366*24*time.Hour)))},
		{Name: "holder of another kind", Constraint: "tokens_holder_kind_fk", Code: fk, Setup: token(func(s credSeed, r credRow) { r["principal_id"] = s.service })},
		{Name: "issued by an agent", Constraint: "tokens_creator_kind_fk", Code: fk, Setup: token(func(s credSeed, r credRow) { r["created_by"] = s.agent })},

		{Name: "second revocation", Constraint: "token_revocations_pkey", Code: uv, Setup: revocation(nil)},
		{Name: "agent revoker kind", Constraint: "token_revocations_revoker_kind_check", Code: ck, Setup: revocation(credSet("revoker_kind", "agent"))},
		{Name: "unknown token", Constraint: "token_revocations_token_fk", Code: fk, Setup: revocation(func(_ credSeed, r credRow) { r["token_id"] = env.IDs.New() })},
		{Name: "revoked by an agent", Constraint: "token_revocations_revoker_kind_fk", Code: fk,
			Setup: revocation(func(s credSeed, r credRow) { r["token_id"], r["revoked_by"] = s.live, s.agent })},

		{Name: "second disablement", Constraint: "principal_disablements_pkey", Code: uv, Setup: disablement(func(s credSeed, r credRow) { r["principal_id"] = s.service })},
		{Name: "empty reason", Constraint: "principal_disablements_reason_check", Code: ck, Setup: disablement(credSet("reason", ""))},
		{Name: "agent disabler kind", Constraint: "principal_disablements_disabler_kind_check", Code: ck, Setup: disablement(credSet("disabler_kind", "agent"))},
		{Name: "unknown principal", Constraint: "principal_disablements_principal_fk", Code: fk, Setup: disablement(func(_ credSeed, r credRow) { r["principal_id"] = env.IDs.New() })},
		{Name: "disabled by an agent", Constraint: "principal_disablements_disabler_kind_fk", Code: fk, Setup: disablement(func(s credSeed, r credRow) { r["disabled_by"] = s.agent })},
	}
}

func TestIntegrationCredentialConstraintsRejectInvalidRows(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RunViolations(t, env.Pool, credentialViolations(env))
}

func TestIntegrationCredentialConstraintsAcceptBoundaryValues(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	token := func(life time.Duration) func(context.Context, testing.TB) (string, []any) {
		return credInsert(env, "tokens", tokenCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "id": env.IDs.New(), "principal_id": s.agent, "holder_kind": "agent", "label": strings.Repeat("é", 200),
				"secret_hash": make([]byte, 32), "created_by": s.human, "creator_kind": "human", "created_at": now, "expires_at": now.Add(life)}
		}, nil)
	}
	pt.RunAllowed(t, env.Pool, []pt.Allowed{
		{Name: "a token of one day and a 200-character label", Setup: token(24 * time.Hour)},
		{Name: "a token of 365 days", Setup: token(365 * 24 * time.Hour)},
		{Name: "a subject of 255 characters", Setup: credInsert(env, "identities", identityCols, func(s credSeed) credRow {
			return credRow{"workspace_id": s.ws, "principal_id": s.other, "principal_kind": "human", "issuer": issuer, "subject": strings.Repeat("s", 255),
				"created_by": s.human, "creator_kind": "human", "created_at": now}
		}, nil)},
	})
}

func TestIntegrationCredentialConstraintsAreAllTested(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RequireConstraintsCovered(t, env.Pool, []string{"identities", "tokens", "token_revocations", "principal_disablements"},
		credentialViolations(env), map[string]string{
			"tokens_workspace_id_id": "contains the primary key; target of token_revocations_token_fk",
		})
}

func TestIntegrationCredentialTablesAreAppendOnly(t *testing.T) {
	t.Parallel()
	env := tenancytest.NewEnv(t)
	pt.RequireAppGrants(t, env.Pool, map[string][]string{
		"identities": {"INSERT", "SELECT"}, "tokens": {"INSERT", "SELECT"},
		"token_revocations": {"INSERT", "SELECT"}, "principal_disablements": {"INSERT", "SELECT"},
	})
	s := seedCreds(t, env)
	for name, sql := range map[string]string{
		"un-revoke a token":     `DELETE FROM token_revocations WHERE workspace_id = $1 AND token_id = $2`,
		"extend a token":        `UPDATE tokens SET expires_at = expires_at + interval '1 year' WHERE workspace_id = $1 AND id = $2`,
		"swap a token's secret": `UPDATE tokens SET secret_hash = secret_hash WHERE workspace_id = $1 AND id = $2`,
		"relink an identity":    `UPDATE identities SET principal_id = principal_id WHERE workspace_id = $1 AND $2::uuid IS NOT NULL`,
		"erase a disablement":   `DELETE FROM principal_disablements WHERE workspace_id = $1 AND $2::uuid IS NOT NULL`,
	} {
		t.Run(name, func(t *testing.T) {
			pt.InRollbackTx(t, env.Pool, uuid.MustParse(s.ws), func(ctx context.Context, tx pgx.Tx) {
				_, err := tx.Exec(ctx, sql, s.ws, s.token)
				pt.RequirePgError(t, err, pt.CodeInsufficientPrivilege, "")
			})
		})
	}
}
