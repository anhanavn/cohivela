-- The application role may read goose's version table, so `cohivela serve`
-- and /readyz can check that the schema is at the binary's latest migration
-- (architecture/09-server-mode.md §9.2). goose creates the table, owned by the
-- owner role, before it runs the first migration. Read only: the application
-- role never migrates.

-- +goose Up
GRANT SELECT ON goose_db_version TO cohivela_app;

-- +goose Down
REVOKE SELECT ON goose_db_version FROM cohivela_app;
