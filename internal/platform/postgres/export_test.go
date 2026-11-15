package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleFacts exposes roleQuery's answers to the external tests: superuser,
// BYPASSRLS, pg_write_all_data member, owner-role member, owns a
// row-level-secured table.
func RoleFacts(ctx context.Context, pool *pgxpool.Pool) ([5]bool, error) {
	f, err := readRoleFacts(ctx, pool)
	return [5]bool{f.super, f.bypassRLS, f.writesAll, f.ownerMember, f.ownsTable}, err
}

// BrokenRule exposes roleFacts.brokenRule for the facts in RoleFacts order.
func BrokenRule(f [5]bool) string {
	return roleFacts{super: f[0], bypassRLS: f[1], writesAll: f[2], ownerMember: f[3], ownsTable: f[4]}.brokenRule()
}
