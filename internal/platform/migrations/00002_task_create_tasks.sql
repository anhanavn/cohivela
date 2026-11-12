-- Tasks, their append-only transition log and the subjects they depend on.
-- architecture/04-data-model.md §4.6; states and reasons in
-- architecture/03-domain-model.md §3.5; limits in architecture/07-cross-cutting.md §7.9.

-- +goose Up
CREATE TABLE tasks (
  workspace_id  uuid        NOT NULL,
  id            uuid        NOT NULL,
  title         text        NOT NULL,
  objective     text        NOT NULL,
  kind          text        NOT NULL,
  state         text        NOT NULL,
  owner_id      uuid        NOT NULL,
  owner_kind    text        NOT NULL DEFAULT 'human',
  assignee_id   uuid        NULL,
  revision      bigint      NOT NULL DEFAULT 1,
  created_by    uuid        NOT NULL,
  created_at    timestamptz NOT NULL,
  updated_at    timestamptz NOT NULL,
  CONSTRAINT tasks_pkey               PRIMARY KEY (id),
  CONSTRAINT tasks_workspace_id_id    UNIQUE (workspace_id, id),
  CONSTRAINT tasks_title_check        CHECK (char_length(title) BETWEEN 1 AND 200),
  CONSTRAINT tasks_objective_check    CHECK (octet_length(objective) BETWEEN 1 AND 8192),
  CONSTRAINT tasks_kind_check         CHECK (kind IN ('engineering', 'research', 'operations', 'other')),
  CONSTRAINT tasks_state_check        CHECK (state IN ('backlog', 'ready', 'in_progress', 'in_review', 'blocked', 'done', 'cancelled')),
  CONSTRAINT tasks_owner_kind_check   CHECK (owner_kind = 'human'),
  CONSTRAINT tasks_revision_check     CHECK (revision >= 1),
  -- No separate key to workspaces: the owner key already requires a principal,
  -- and so a workspace, with this workspace_id.
  -- Humans only, structural (§4.3): the owner must be a human principal.
  CONSTRAINT tasks_owner_kind_fk      FOREIGN KEY (workspace_id, owner_id, owner_kind)
    REFERENCES principals (workspace_id, id, kind),
  CONSTRAINT tasks_assignee_fk        FOREIGN KEY (workspace_id, assignee_id)
    REFERENCES principals (workspace_id, id),
  CONSTRAINT tasks_created_by_fk      FOREIGN KEY (workspace_id, created_by)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON tasks TO cohivela_app;
GRANT UPDATE (state, assignee_id, revision, updated_at) ON tasks TO cohivela_app;

CREATE TABLE task_transitions (
  workspace_id  uuid        NOT NULL,
  task_id       uuid        NOT NULL,
  -- The task's revision after the transition; the creation row is revision 1.
  revision      bigint      NOT NULL,
  from_state    text        NULL,
  to_state      text        NOT NULL,
  reason        text        NULL,
  actor_id      uuid        NOT NULL,
  at            timestamptz NOT NULL,
  CONSTRAINT task_transitions_pkey             PRIMARY KEY (workspace_id, task_id, revision),
  CONSTRAINT task_transitions_revision_check   CHECK (revision >= 1),
  -- Only the creation row has no from state, and it is always revision 1.
  CONSTRAINT task_transitions_creation_check   CHECK ((revision = 1) = (from_state IS NULL)),
  CONSTRAINT task_transitions_from_state_check CHECK (from_state IN ('backlog', 'ready', 'in_progress', 'in_review', 'blocked', 'done', 'cancelled')),
  CONSTRAINT task_transitions_to_state_check   CHECK (to_state IN ('backlog', 'ready', 'in_progress', 'in_review', 'blocked', 'done', 'cancelled')),
  CONSTRAINT task_transitions_reason_check     CHECK (octet_length(reason) BETWEEN 1 AND 8192),
  -- Mirrors task.CheckTransition: blocking, cancelling, reopening and sending
  -- work back from review need a reason (§3.5).
  CONSTRAINT task_transitions_reason_required_check CHECK (
    reason IS NOT NULL
    OR NOT (
      to_state IN ('blocked', 'cancelled')
      OR (from_state IN ('done', 'cancelled') AND to_state = 'ready')
      OR (from_state = 'in_review' AND to_state = 'in_progress')
    )
  ),
  CONSTRAINT task_transitions_task_fk          FOREIGN KEY (workspace_id, task_id)
    REFERENCES tasks (workspace_id, id),
  CONSTRAINT task_transitions_actor_fk         FOREIGN KEY (workspace_id, actor_id)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON task_transitions TO cohivela_app;

CREATE TABLE task_subjects (
  workspace_id  uuid        NOT NULL,
  task_id       uuid        NOT NULL,
  -- Deliberately not a foreign key to decision_records: a task may depend on a
  -- subject nobody has decided yet, and the brief reports it as an omission (§4.6).
  subject_key   text        NOT NULL,
  added_by      uuid        NOT NULL,
  added_at      timestamptz NOT NULL,
  CONSTRAINT task_subjects_pkey              PRIMARY KEY (workspace_id, task_id, subject_key),
  CONSTRAINT task_subjects_subject_key_check CHECK (subject_key ~ '^[a-z0-9._:/-]{1,128}$'),
  CONSTRAINT task_subjects_task_fk           FOREIGN KEY (workspace_id, task_id)
    REFERENCES tasks (workspace_id, id),
  CONSTRAINT task_subjects_added_by_fk       FOREIGN KEY (workspace_id, added_by)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON task_subjects TO cohivela_app;

-- +goose Down
DROP TABLE task_subjects;
DROP TABLE task_transitions;
DROP TABLE tasks;
