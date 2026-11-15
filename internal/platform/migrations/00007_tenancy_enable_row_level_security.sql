-- Row-level security for the tenancy tables: the application role sees and
-- writes only rows of the transaction's workspace, set transaction-locally in
-- cohivela.workspace_id by the transaction helpers. Without the setting the
-- expression is NULL and no row is visible; NULLIF covers a pooled connection,
-- where an expired setting reads as ''. The owner role bypasses the policies.
-- architecture/09-server-mode.md §9.5, ADR-0015.

-- +goose Up
-- A slug is resolved before the workspace is known, so workspaces can be read
-- without the setting; a workspace can be inserted only as the transaction's own.
ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
CREATE POLICY workspaces_read ON workspaces FOR SELECT TO cohivela_app USING (true);
CREATE POLICY workspaces_insert ON workspaces FOR INSERT TO cohivela_app
  WITH CHECK (id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE principals ENABLE ROW LEVEL SECURITY;
CREATE POLICY principals_workspace ON principals TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY principals_workspace ON principals;
ALTER TABLE principals DISABLE ROW LEVEL SECURITY;
DROP POLICY workspaces_insert ON workspaces;
DROP POLICY workspaces_read ON workspaces;
ALTER TABLE workspaces DISABLE ROW LEVEL SECURITY;
