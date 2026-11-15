-- Row-level security for the validity tables: the application role sees and
-- writes only rows of the transaction's workspace, set transaction-locally in
-- cohivela.workspace_id by the transaction helpers. Without the setting the
-- expression is NULL and no row is visible; NULLIF covers a pooled connection,
-- where an expired setting reads as ''. The owner role bypasses the policies.
-- architecture/09-server-mode.md §9.5, ADR-0015.

-- +goose Up
ALTER TABLE dependencies ENABLE ROW LEVEL SECURITY;
CREATE POLICY dependencies_workspace ON dependencies TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE dependency_versions ENABLE ROW LEVEL SECURITY;
CREATE POLICY dependency_versions_workspace ON dependency_versions TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE decision_dependencies ENABLE ROW LEVEL SECURITY;
CREATE POLICY decision_dependencies_workspace ON decision_dependencies TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE validation_observations ENABLE ROW LEVEL SECURITY;
CREATE POLICY validation_observations_workspace ON validation_observations TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE validation_checks ENABLE ROW LEVEL SECURITY;
CREATE POLICY validation_checks_workspace ON validation_checks TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE revalidation_items ENABLE ROW LEVEL SECURITY;
CREATE POLICY revalidation_items_workspace ON revalidation_items TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE revalidation_item_transitions ENABLE ROW LEVEL SECURITY;
CREATE POLICY revalidation_item_transitions_workspace ON revalidation_item_transitions TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY revalidation_item_transitions_workspace ON revalidation_item_transitions;
ALTER TABLE revalidation_item_transitions DISABLE ROW LEVEL SECURITY;
DROP POLICY revalidation_items_workspace ON revalidation_items;
ALTER TABLE revalidation_items DISABLE ROW LEVEL SECURITY;
DROP POLICY validation_checks_workspace ON validation_checks;
ALTER TABLE validation_checks DISABLE ROW LEVEL SECURITY;
DROP POLICY validation_observations_workspace ON validation_observations;
ALTER TABLE validation_observations DISABLE ROW LEVEL SECURITY;
DROP POLICY decision_dependencies_workspace ON decision_dependencies;
ALTER TABLE decision_dependencies DISABLE ROW LEVEL SECURITY;
DROP POLICY dependency_versions_workspace ON dependency_versions;
ALTER TABLE dependency_versions DISABLE ROW LEVEL SECURITY;
DROP POLICY dependencies_workspace ON dependencies;
ALTER TABLE dependencies DISABLE ROW LEVEL SECURITY;
