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
//
// It also reads the three predefined roles that reach the database server's
// operating system: pg_execute_server_program, pg_read_server_files and
// pg_write_server_files. PostgreSQL warns that they could be used to gain
// superuser-level access. Membership of pg_read_all_data is not read: it does
// not bypass row-level security, and the application role reads its tables
// anyway.
//
// The last two columns close the remaining ways round the policies. The
// REPLICATION attribute lets a role open a replication connection and read every
// change of every table, whatever the policies say. Membership of another role
// that is a superuser or has BYPASSRLS can give the bypass, so any membership
// counts: direct or through other roles, and whatever options it was granted
// with, even WITH INHERIT FALSE or WITH SET FALSE (pg_has_role MEMBER ignores
// them, as for the roles above), which fails closed. The role itself is left out
// of that column: its own attributes are the first two.
const roleQuery = `
SELECT r.rolsuper,
       r.rolbypassrls,
       pg_has_role(current_user, 'pg_write_all_data', 'MEMBER'),
       CASE WHEN to_regrole($1) IS NULL THEN false
            ELSE pg_has_role(current_user, to_regrole($1), 'MEMBER') END,
       EXISTS (SELECT 1 FROM pg_class c
               WHERE pg_has_role(current_user, c.relowner, 'MEMBER')),
       pg_has_role(current_user, 'pg_execute_server_program', 'MEMBER'),
       pg_has_role(current_user, 'pg_read_server_files', 'MEMBER'),
       pg_has_role(current_user, 'pg_write_server_files', 'MEMBER'),
       r.rolreplication,
       EXISTS (SELECT 1 FROM pg_roles b
               WHERE (b.rolsuper OR b.rolbypassrls)
                 AND b.oid <> r.oid
                 AND pg_has_role(current_user, b.oid, 'MEMBER'))
FROM pg_roles r
WHERE r.rolname = current_user`

// CheckAppRole returns errs.Invalid with the broken rule in Detail unless the
// pool's role is subject to row-level security and the grants: not a
// superuser, no BYPASSRLS, not a member of pg_write_all_data or of the owner
// role, owner of no relation, not a member of pg_execute_server_program,
// pg_read_server_files or pg_write_server_files, no REPLICATION, and not a
// member of any role that is a superuser or has BYPASSRLS.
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
	runsPrograms, readsFiles, writesFiles               bool
	replicates, reachesBypass                           bool
}

func readRoleFacts(ctx context.Context, pool *pgxpool.Pool) (roleFacts, error) {
	var f roleFacts
	err := pool.QueryRow(ctx, roleQuery, OwnerRole).Scan(
		&f.super, &f.bypassRLS, &f.writesAll, &f.ownerMember, &f.ownsTable,
		&f.runsPrograms, &f.readsFiles, &f.writesFiles, &f.replicates, &f.reachesBypass)
	if err != nil {
		return roleFacts{}, fmt.Errorf("read role facts: %w", err)
	}
	return f, nil
}

// brokenRule names the first property that disqualifies the role, or "". The
// order is the one of architecture/09-server-mode.md §9.2: the five properties
// that bypass row-level security or the grants come first, in the order they
// have always been reported, then the three that reach the server's operating
// system, from running programs to reading files to writing them, then the
// REPLICATION attribute, then membership of a role that is a superuser or has
// BYPASSRLS. A role that breaks several rules is told the first, so adding a
// rule never changes what a role that already failed is told.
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
	case f.runsPrograms:
		return "role_runs_server_programs"
	case f.readsFiles:
		return "role_reads_server_files"
	case f.writesFiles:
		return "role_writes_server_files"
	case f.replicates:
		return "role_can_replicate"
	case f.reachesBypass:
		return "role_reaches_bypassrls"
	default:
		return ""
	}
}
