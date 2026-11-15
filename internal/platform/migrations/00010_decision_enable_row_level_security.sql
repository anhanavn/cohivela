-- Row-level security for the decision tables: the application role sees and
-- writes only rows of the transaction's workspace, set transaction-locally in
-- cohivela.workspace_id by the transaction helpers. Without the setting the
-- expression is NULL and no row is visible; NULLIF covers a pooled connection,
-- where an expired setting reads as ''. The owner role bypasses the policies.
-- architecture/09-server-mode.md §9.5, ADR-0015.

-- +goose Up
ALTER TABLE decision_records ENABLE ROW LEVEL SECURITY;
CREATE POLICY decision_records_workspace ON decision_records TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE decision_revisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY decision_revisions_workspace ON decision_revisions TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE decision_alternatives ENABLE ROW LEVEL SECURITY;
CREATE POLICY decision_alternatives_workspace ON decision_alternatives TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE revision_references ENABLE ROW LEVEL SECURITY;
CREATE POLICY revision_references_workspace ON revision_references TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE human_decisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY human_decisions_workspace ON human_decisions TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE reproposal_matches ENABLE ROW LEVEL SECURITY;
CREATE POLICY reproposal_matches_workspace ON reproposal_matches TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY reproposal_matches_workspace ON reproposal_matches;
ALTER TABLE reproposal_matches DISABLE ROW LEVEL SECURITY;
DROP POLICY human_decisions_workspace ON human_decisions;
ALTER TABLE human_decisions DISABLE ROW LEVEL SECURITY;
DROP POLICY revision_references_workspace ON revision_references;
ALTER TABLE revision_references DISABLE ROW LEVEL SECURITY;
DROP POLICY decision_alternatives_workspace ON decision_alternatives;
ALTER TABLE decision_alternatives DISABLE ROW LEVEL SECURITY;
DROP POLICY decision_revisions_workspace ON decision_revisions;
ALTER TABLE decision_revisions DISABLE ROW LEVEL SECURITY;
DROP POLICY decision_records_workspace ON decision_records;
ALTER TABLE decision_records DISABLE ROW LEVEL SECURITY;
