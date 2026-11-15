-- Row-level security for the task tables: the application role sees and
-- writes only rows of the transaction's workspace, set transaction-locally in
-- cohivela.workspace_id by the transaction helpers. Without the setting the
-- expression is NULL and no row is visible; NULLIF covers a pooled connection,
-- where an expired setting reads as ''. The owner role bypasses the policies.
-- architecture/09-server-mode.md §9.5, ADR-0015.

-- +goose Up
ALTER TABLE tasks ENABLE ROW LEVEL SECURITY;
CREATE POLICY tasks_workspace ON tasks TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE task_transitions ENABLE ROW LEVEL SECURITY;
CREATE POLICY task_transitions_workspace ON task_transitions TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

ALTER TABLE task_subjects ENABLE ROW LEVEL SECURITY;
CREATE POLICY task_subjects_workspace ON task_subjects TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP POLICY task_subjects_workspace ON task_subjects;
ALTER TABLE task_subjects DISABLE ROW LEVEL SECURITY;
DROP POLICY task_transitions_workspace ON task_transitions;
ALTER TABLE task_transitions DISABLE ROW LEVEL SECURITY;
DROP POLICY tasks_workspace ON tasks;
ALTER TABLE tasks DISABLE ROW LEVEL SECURITY;
