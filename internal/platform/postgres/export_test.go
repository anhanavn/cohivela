package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleFacts exposes roleQuery's answers to the external tests: superuser,
// BYPASSRLS, owner-role member, owns a row-level-secured table.
func RoleFacts(ctx context.Context, pool *pgxpool.Pool) ([4]bool, error) {
	f, err := readRoleFacts(ctx, pool)
	return [4]bool{f.super, f.bypassRLS, f.ownerMember, f.ownsTable}, err
}

// BrokenRule exposes roleFacts.brokenRule for the facts in RoleFacts order.
func BrokenRule(f [4]bool) string {
	return roleFacts{super: f[0], bypassRLS: f[1], ownerMember: f[2], ownsTable: f[3]}.brokenRule()
}
