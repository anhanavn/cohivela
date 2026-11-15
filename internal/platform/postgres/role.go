package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// OwnerRole is the role that owns Cohivela's schema (architecture/04-data-model.md §4.10).
const OwnerRole = "cohivela_owner"

// roleQuery reads, for the role the pool connects as, every property that
// would let it bypass row-level security or the grants without an error:
// superuser, BYPASSRLS, membership of pg_write_all_data (which writes every
// table past the grants, so immutable rows could change), membership of the
// owner role, or ownership (direct or through a role it belongs to) of any
// table, view, sequence or other relation: the application role owns
// nothing, and an owner bypasses row-level security. (System relations belong
// to the bootstrap superuser, whose members are refused anyway.)
const roleQuery = `
SELECT r.rolsuper,
       r.rolbypassrls,
       pg_has_role(current_user, 'pg_write_all_data', 'MEMBER'),
       CASE WHEN to_regrole($1) IS NULL THEN false
            ELSE pg_has_role(current_user, to_regrole($1), 'MEMBER') END,
       EXISTS (SELECT 1 FROM pg_class c
               WHERE pg_has_role(current_user, c.relowner, 'MEMBER'))
FROM pg_roles r
WHERE r.rolname = current_user`

// CheckAppRole returns errs.Invalid with the broken rule in Detail unless the
// pool's role is subject to row-level security and the grants: not a
// superuser, no BYPASSRLS, not a member of pg_write_all_data or of the owner
// role, and owner of no relation.
// `serve` refuses to start otherwise, because the policies would be bypassed
// silently (architecture/09-server-mode.md §9.2).
func CheckAppRole(ctx context.Context, pool *pgxpool.Pool) error {
	const op = "postgres.CheckAppRole"
	f, err := readRoleFacts(ctx, pool)
	if err != nil {
		return Classify(op, err)
	}
	if rule := f.brokenRule(); rule != "" {
		return errs.E(errs.Invalid, op, map[string]string{"rule": rule}, nil)
	}
	return nil
}

// roleFacts are the answers of roleQuery.
type roleFacts struct {
	super, bypassRLS, writesAll, ownerMember, ownsTable bool
}

func readRoleFacts(ctx context.Context, pool *pgxpool.Pool) (roleFacts, error) {
	var f roleFacts
	err := pool.QueryRow(ctx, roleQuery, OwnerRole).Scan(&f.super, &f.bypassRLS, &f.writesAll, &f.ownerMember, &f.ownsTable)
	if err != nil {
		return roleFacts{}, fmt.Errorf("read role facts: %w", err)
	}
	return f, nil
}

// brokenRule names the first property that disqualifies the role, or "".
func (f roleFacts) brokenRule() string {
	switch {
	case f.super:
		return "role_is_superuser"
	case f.bypassRLS:
		return "role_bypasses_rls"
	case f.writesAll:
		return "role_writes_all_data"
	case f.ownerMember:
		return "role_is_owner_member"
	case f.ownsTable:
		return "role_owns_tables"
	default:
		return ""
	}
}
