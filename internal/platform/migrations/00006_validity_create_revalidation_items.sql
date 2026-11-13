-- Revalidation items, routed by the scan, and their transition log.
-- architecture/04-data-model.md §4.5; closing rules in
-- architecture/03-domain-model.md §3.4.

-- +goose Up
-- Serves the "latest validation of the accepted revision" read of the scan
-- and of Assess: ORDER BY validated_at DESC, id DESC LIMIT 1.
CREATE INDEX validation_observations_latest
  ON validation_observations (workspace_id, decision_id, revision_no, validated_at DESC, id DESC);

CREATE TABLE revalidation_items (
  workspace_id          uuid        NOT NULL,
  id                    uuid        NOT NULL,
  decision_id           uuid        NOT NULL,
  dependency_key        text        NOT NULL,
  -- The accepted revision the item was computed for (closing rule 1).
  accepted_revision_no  integer     NOT NULL,
  fingerprint           bytea       NOT NULL,
  -- What was compared; NULL means "not checked" or "no version recorded".
  validated_seq         integer     NULL,
  latest_seq            integer     NULL,
  owner_id              uuid        NOT NULL,
  owner_kind            text        NOT NULL DEFAULT 'human',
  state                 text        NOT NULL DEFAULT 'open',
  opened_at             timestamptz NOT NULL,
  closed_at             timestamptz NULL,
  close_rule            text        NULL,
  CONSTRAINT revalidation_items_pkey               PRIMARY KEY (id),
  -- Target of revalidation_item_transitions.
  CONSTRAINT revalidation_items_workspace_id_id    UNIQUE (workspace_id, id),
  CONSTRAINT revalidation_items_fingerprint_check  CHECK (octet_length(fingerprint) = 32),
  CONSTRAINT revalidation_items_owner_kind_check   CHECK (owner_kind = 'human'),
  CONSTRAINT revalidation_items_state_check        CHECK (state IN ('open', 'resolved', 'obsolete')),
  -- A closed item has its time and its rule; resolved only by a validation.
  CONSTRAINT revalidation_items_closed_check       CHECK ((state = 'open') = (closed_at IS NULL) AND (state = 'open') = (close_rule IS NULL)),
  CONSTRAINT revalidation_items_close_rule_check   CHECK (
    (state <> 'resolved' OR close_rule = 'validated') AND
    (state <> 'obsolete' OR close_rule IN ('new_accepted_revision', 'fingerprint_gone'))),
  CONSTRAINT revalidation_items_declaration_fk     FOREIGN KEY (workspace_id, decision_id, dependency_key)
    REFERENCES decision_dependencies (workspace_id, decision_id, dependency_key),
  CONSTRAINT revalidation_items_revision_fk        FOREIGN KEY (workspace_id, decision_id, accepted_revision_no)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no),
  CONSTRAINT revalidation_items_validated_seq_fk   FOREIGN KEY (workspace_id, dependency_key, validated_seq)
    REFERENCES dependency_versions (workspace_id, dependency_key, seq),
  CONSTRAINT revalidation_items_latest_seq_fk      FOREIGN KEY (workspace_id, dependency_key, latest_seq)
    REFERENCES dependency_versions (workspace_id, dependency_key, seq),
  -- Humans only, structural (§4.3): items are routed to the record owner.
  CONSTRAINT revalidation_items_owner_kind_fk      FOREIGN KEY (workspace_id, owner_id, owner_kind)
    REFERENCES principals (workspace_id, id, kind)
);
-- Deduplicates open items only, so a change that returns after its item
-- closed opens a new one (§4.5).
CREATE UNIQUE INDEX revalidation_items_open_fingerprint
  ON revalidation_items (workspace_id, decision_id, fingerprint) WHERE state = 'open';
GRANT SELECT, INSERT ON revalidation_items TO cohivela_app;
GRANT UPDATE (state, closed_at, close_rule) ON revalidation_items TO cohivela_app;

CREATE TABLE revalidation_item_transitions (
  workspace_id  uuid        NOT NULL,
  item_id       uuid        NOT NULL,
  to_state      text        NOT NULL,
  from_state    text        NULL,
  close_rule    text        NULL,
  actor_id      uuid        NOT NULL,
  at            timestamptz NOT NULL,
  -- At most two rows per item: opened and closed.
  CONSTRAINT revalidation_item_transitions_pkey        PRIMARY KEY (workspace_id, item_id, to_state),
  CONSTRAINT revalidation_item_transitions_state_check CHECK (
    (to_state = 'open' AND from_state IS NULL AND close_rule IS NULL) OR
    (to_state = 'resolved' AND from_state = 'open' AND close_rule = 'validated') OR
    (to_state = 'obsolete' AND from_state = 'open' AND close_rule IN ('new_accepted_revision', 'fingerprint_gone'))),
  CONSTRAINT revalidation_item_transitions_item_fk     FOREIGN KEY (workspace_id, item_id)
    REFERENCES revalidation_items (workspace_id, id),
  CONSTRAINT revalidation_item_transitions_actor_fk    FOREIGN KEY (workspace_id, actor_id)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON revalidation_item_transitions TO cohivela_app;

-- +goose Down
DROP TABLE revalidation_item_transitions;
DROP TABLE revalidation_items;
DROP INDEX validation_observations_latest;
