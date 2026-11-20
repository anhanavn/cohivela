package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RoleFacts exposes roleQuery's answers to the external tests: superuser,
// BYPASSRLS, pg_write_all_data member, owner-role member, owns a relation,
// pg_execute_server_program member, pg_read_server_files member,
// pg_write_server_files member, REPLICATION and member of a role that is a
// superuser or has BYPASSRLS.
func RoleFacts(ctx context.Context, pool *pgxpool.Pool) ([10]bool, error) {
	f, err := readRoleFacts(ctx, pool)
	return [10]bool{f.super, f.bypassRLS, f.writesAll, f.ownerMember, f.ownsTable, f.runsPrograms, f.readsFiles, f.writesFiles,
		f.replicates, f.reachesBypass}, err
}

// BrokenRule exposes roleFacts.brokenRule for the facts in RoleFacts order.
func BrokenRule(f [10]bool) string {
	return roleFacts{
		super: f[0], bypassRLS: f[1], writesAll: f[2], ownerMember: f[3], ownsTable: f[4],
		runsPrograms: f[5], readsFiles: f[6], writesFiles: f[7],
		replicates: f[8], reachesBypass: f[9],
	}.brokenRule()
}
