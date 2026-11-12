-- Idempotency keys: one claim per (workspace, principal, operation, key).
-- architecture/04-data-model.md §4.7; algorithm in architecture/07-cross-cutting.md §7.4.

-- +goose Up
CREATE TABLE idempotency_keys (
  workspace_id  uuid        NOT NULL,
  principal_id  uuid        NOT NULL,
  operation     text        NOT NULL,
  key           text        NOT NULL,
  request_hash  bytea       NOT NULL,
  -- NULL only between the claim and the effect, inside one transaction.
  result_ref    text        NULL,
  created_at    timestamptz NOT NULL,
  CONSTRAINT idempotency_keys_pkey               PRIMARY KEY (workspace_id, principal_id, operation, key),
  CONSTRAINT idempotency_keys_operation_check    CHECK (operation ~ '^[a-z][a-z._]{0,63}$'),
  -- 1 to 128 printable ASCII characters (§7.9).
  CONSTRAINT idempotency_keys_key_check          CHECK (key ~ '^[ -~]{1,128}$'),
  CONSTRAINT idempotency_keys_request_hash_check CHECK (octet_length(request_hash) = 32),
  CONSTRAINT idempotency_keys_result_ref_check   CHECK (char_length(result_ref) BETWEEN 1 AND 128),
  CONSTRAINT idempotency_keys_principal_fk       FOREIGN KEY (workspace_id, principal_id)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON idempotency_keys TO cohivela_app;
GRANT UPDATE (result_ref) ON idempotency_keys TO cohivela_app;

-- +goose Down
DROP TABLE idempotency_keys;
