-- Row-level security for the idempotency tables: the application role sees and
-- writes only rows of the transaction's workspace, set transaction-locally in
-- cohivela.workspace_id by the transaction helpers. Without the setting the
-- expression is NULL and no row is visible; NULLIF covers a pooled connection,
-- where an expired setting reads as ''. The owner role bypasses the policies.
-- architecture/09-server-mode.md §9.5, ADR-0015.

-- +goose Up
ALTER TABLE idempotency_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY idempotency_keys_workspace ON idempotency_keys TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY idempotency_keys_workspace ON idempotency_keys;
ALTER TABLE idempotency_keys DISABLE ROW LEVEL SECURITY;
