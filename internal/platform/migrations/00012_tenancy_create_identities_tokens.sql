-- Identities, issued tokens, token revocations and principal disablements
-- for server mode. architecture/09-server-mode.md §9.3, ADR-0014; limits in
-- architecture/07-cross-cutting.md §7.9. All immutable; INSERT only.

-- +goose Up
-- (issuer, subject) of an OIDC login, linked to one human of one workspace.
CREATE TABLE identities (
  workspace_id    uuid        NOT NULL,
  principal_id    uuid        NOT NULL,
  principal_kind  text        NOT NULL DEFAULT 'human',
  issuer          text        NOT NULL,
  subject         text        NOT NULL,
  created_by      uuid        NOT NULL,
  creator_kind    text        NOT NULL DEFAULT 'human',
  created_at      timestamptz NOT NULL,
  CONSTRAINT identities_pkey                PRIMARY KEY (workspace_id, issuer, subject),
  CONSTRAINT identities_principal_id_issuer UNIQUE (workspace_id, principal_id, issuer),
  CONSTRAINT identities_principal_kind_check CHECK (principal_kind = 'human'),
  CONSTRAINT identities_creator_kind_check  CHECK (creator_kind = 'human'),
  CONSTRAINT identities_issuer_check        CHECK (issuer ~ '^https://[^\s]+$' AND char_length(issuer) <= 2048),
  CONSTRAINT identities_subject_check       CHECK (char_length(subject) BETWEEN 1 AND 255),
  -- Humans only, structural (§4.3).
  CONSTRAINT identities_principal_kind_fk   FOREIGN KEY (workspace_id, principal_id, principal_kind)
    REFERENCES principals (workspace_id, id, kind),
  CONSTRAINT identities_creator_kind_fk     FOREIGN KEY (workspace_id, created_by, creator_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON identities TO cohivela_app;
ALTER TABLE identities ENABLE ROW LEVEL SECURITY;
CREATE POLICY identities_workspace ON identities TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- Tokens a human issues to an agent or service principal; only a tagged
-- SHA-256 of the secret is stored.
CREATE TABLE tokens (
  workspace_id  uuid        NOT NULL,
  id            uuid        NOT NULL,
  principal_id  uuid        NOT NULL,
  holder_kind   text        NOT NULL,
  label         text        NOT NULL,
  secret_hash   bytea       NOT NULL,
  created_by    uuid        NOT NULL,
  creator_kind  text        NOT NULL DEFAULT 'human',
  created_at    timestamptz NOT NULL,
  expires_at    timestamptz NOT NULL,
  CONSTRAINT tokens_pkey               PRIMARY KEY (id),
  -- Target of token_revocations.
  CONSTRAINT tokens_workspace_id_id    UNIQUE (workspace_id, id),
  CONSTRAINT tokens_holder_kind_check  CHECK (holder_kind IN ('agent', 'service')),
  CONSTRAINT tokens_creator_kind_check CHECK (creator_kind = 'human'),
  CONSTRAINT tokens_label_check        CHECK (char_length(label) BETWEEN 1 AND 200),
  CONSTRAINT tokens_secret_hash_check  CHECK (octet_length(secret_hash) = 32),
  CONSTRAINT tokens_expiry_check       CHECK (expires_at >= created_at + interval '1 day' AND expires_at <= created_at + interval '365 days'),
  -- The holder is an agent or a service, structurally: people have no tokens.
  CONSTRAINT tokens_holder_kind_fk     FOREIGN KEY (workspace_id, principal_id, holder_kind)
    REFERENCES principals (workspace_id, id, kind),
  CONSTRAINT tokens_creator_kind_fk    FOREIGN KEY (workspace_id, created_by, creator_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON tokens TO cohivela_app;
ALTER TABLE tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY tokens_workspace ON tokens TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- A revocation is a row, so no update can clear it.
CREATE TABLE token_revocations (
  workspace_id  uuid        NOT NULL,
  token_id      uuid        NOT NULL,
  revoked_by    uuid        NOT NULL,
  revoker_kind  text        NOT NULL DEFAULT 'human',
  revoked_at    timestamptz NOT NULL,
  CONSTRAINT token_revocations_pkey              PRIMARY KEY (workspace_id, token_id),
  CONSTRAINT token_revocations_revoker_kind_check CHECK (revoker_kind = 'human'),
  CONSTRAINT token_revocations_token_fk          FOREIGN KEY (workspace_id, token_id)
    REFERENCES tokens (workspace_id, id),
  CONSTRAINT token_revocations_revoker_kind_fk   FOREIGN KEY (workspace_id, revoked_by, revoker_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON token_revocations TO cohivela_app;
ALTER TABLE token_revocations ENABLE ROW LEVEL SECURITY;
CREATE POLICY token_revocations_workspace ON token_revocations TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- Who disabled a principal and why; principals.disabled_at is set in the same
-- transaction and is what authentication and actor resolution read.
CREATE TABLE principal_disablements (
  workspace_id   uuid        NOT NULL,
  principal_id   uuid        NOT NULL,
  reason         text        NOT NULL,
  disabled_by    uuid        NOT NULL,
  disabler_kind  text        NOT NULL DEFAULT 'human',
  disabled_at    timestamptz NOT NULL,
  CONSTRAINT principal_disablements_pkey               PRIMARY KEY (workspace_id, principal_id),
  CONSTRAINT principal_disablements_reason_check       CHECK (octet_length(reason) BETWEEN 1 AND 8192),
  CONSTRAINT principal_disablements_disabler_kind_check CHECK (disabler_kind = 'human'),
  CONSTRAINT principal_disablements_principal_fk       FOREIGN KEY (workspace_id, principal_id)
    REFERENCES principals (workspace_id, id),
  CONSTRAINT principal_disablements_disabler_kind_fk   FOREIGN KEY (workspace_id, disabled_by, disabler_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON principal_disablements TO cohivela_app;
ALTER TABLE principal_disablements ENABLE ROW LEVEL SECURITY;
CREATE POLICY principal_disablements_workspace ON principal_disablements TO cohivela_app
  USING (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)
  WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid);

-- +goose Down
DROP TABLE principal_disablements;
DROP TABLE token_revocations;
DROP TABLE tokens;
DROP TABLE identities;
