-- Tenancy: workspaces (the tenant) and principals (who acts in a workspace).
-- architecture/04-data-model.md §4.3; limits in architecture/07-cross-cutting.md §7.9.

-- +goose Up
CREATE TABLE workspaces (
  id          uuid        NOT NULL,
  slug        text        NOT NULL,
  name        text        NOT NULL,
  created_at  timestamptz NOT NULL,
  CONSTRAINT workspaces_pkey       PRIMARY KEY (id),
  CONSTRAINT workspaces_slug       UNIQUE (slug),
  CONSTRAINT workspaces_slug_check CHECK (slug ~ '^[a-z0-9-]{3,64}$'),
  CONSTRAINT workspaces_name_check CHECK (char_length(name) BETWEEN 1 AND 200)
);
GRANT SELECT, INSERT ON workspaces TO cohivela_app;

CREATE TABLE principals (
  workspace_id  uuid        NOT NULL,
  id            uuid        NOT NULL,
  kind          text        NOT NULL,
  handle        text        NOT NULL,
  display_name  text        NOT NULL,
  disabled_at   timestamptz NULL,
  created_at    timestamptz NOT NULL,
  CONSTRAINT principals_pkey               PRIMARY KEY (id),
  CONSTRAINT principals_workspace_id_id    UNIQUE (workspace_id, id),
  CONSTRAINT principals_handle             UNIQUE (workspace_id, handle),
  -- Target of the humans-only foreign keys (§4.3).
  CONSTRAINT principals_id_kind            UNIQUE (workspace_id, id, kind),
  CONSTRAINT principals_kind_check         CHECK (kind IN ('human', 'agent', 'service')),
  CONSTRAINT principals_handle_check       CHECK (handle ~ '^[a-z0-9][a-z0-9._-]{0,63}$'),
  CONSTRAINT principals_display_name_check CHECK (char_length(display_name) BETWEEN 1 AND 200),
  CONSTRAINT principals_workspace_fk       FOREIGN KEY (workspace_id) REFERENCES workspaces (id)
);
GRANT SELECT, INSERT ON principals TO cohivela_app;
-- Column-level only: kind and handle never change (§4.3, §4.8).
GRANT UPDATE (display_name, disabled_at) ON principals TO cohivela_app;

-- +goose Down
DROP TABLE principals;
DROP TABLE workspaces;
