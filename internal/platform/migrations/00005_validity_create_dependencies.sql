-- Declared dependencies, recorded dependency versions and human validations.
-- architecture/04-data-model.md §4.5; limits in architecture/07-cross-cutting.md §7.9.
-- Revalidation items arrive with the scan.

-- +goose Up
CREATE TABLE dependencies (
  workspace_id    uuid        NOT NULL,
  dependency_key  text        NOT NULL,
  kind            text        NOT NULL DEFAULT 'contract',
  -- Advanced by UPDATE … RETURNING under the row lock: gap-free sequences (SQL-LOCK-08).
  latest_seq      integer     NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL,
  CONSTRAINT dependencies_pkey             PRIMARY KEY (workspace_id, dependency_key),
  CONSTRAINT dependencies_key_check        CHECK (dependency_key ~ '^[a-z0-9._:/-]{1,128}$'),
  CONSTRAINT dependencies_kind_check       CHECK (kind IN ('contract')),
  CONSTRAINT dependencies_latest_seq_check CHECK (latest_seq >= 0),
  CONSTRAINT dependencies_workspace_fk     FOREIGN KEY (workspace_id) REFERENCES workspaces (id)
);
GRANT SELECT, INSERT ON dependencies TO cohivela_app;
GRANT UPDATE (latest_seq) ON dependencies TO cohivela_app;

CREATE TABLE dependency_versions (
  workspace_id    uuid        NOT NULL,
  dependency_key  text        NOT NULL,
  seq             integer     NOT NULL,
  version_label   text        NOT NULL,
  -- Plain SHA-256 of the external artifact (§7.5). The same hash may repeat under a new seq.
  content_hash    bytea       NOT NULL,
  observed_at     timestamptz NOT NULL,
  recorded_by     uuid        NOT NULL,
  recorded_at     timestamptz NOT NULL,
  source          text        NOT NULL,
  CONSTRAINT dependency_versions_pkey               PRIMARY KEY (workspace_id, dependency_key, seq),
  -- Target of the exact-version binding of validation checks (§4.5).
  CONSTRAINT dependency_versions_content_hash       UNIQUE (workspace_id, dependency_key, seq, content_hash),
  CONSTRAINT dependency_versions_seq_check          CHECK (seq >= 1),
  CONSTRAINT dependency_versions_label_check        CHECK (char_length(version_label) BETWEEN 1 AND 200),
  CONSTRAINT dependency_versions_content_hash_check CHECK (octet_length(content_hash) = 32),
  CONSTRAINT dependency_versions_source_check       CHECK (source IN ('manual', 'fixture')),
  CONSTRAINT dependency_versions_dependency_fk      FOREIGN KEY (workspace_id, dependency_key)
    REFERENCES dependencies (workspace_id, dependency_key),
  CONSTRAINT dependency_versions_recorded_by_fk     FOREIGN KEY (workspace_id, recorded_by)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON dependency_versions TO cohivela_app;

CREATE TABLE decision_dependencies (
  workspace_id    uuid        NOT NULL,
  decision_id     uuid        NOT NULL,
  dependency_key  text        NOT NULL,
  declared_by     uuid        NOT NULL,
  declarer_kind   text        NOT NULL DEFAULT 'human',
  declared_at     timestamptz NOT NULL,
  CONSTRAINT decision_dependencies_pkey               PRIMARY KEY (workspace_id, decision_id, dependency_key),
  CONSTRAINT decision_dependencies_declarer_kind_check CHECK (declarer_kind = 'human'),
  CONSTRAINT decision_dependencies_record_fk          FOREIGN KEY (workspace_id, decision_id)
    REFERENCES decision_records (workspace_id, id),
  CONSTRAINT decision_dependencies_dependency_fk      FOREIGN KEY (workspace_id, dependency_key)
    REFERENCES dependencies (workspace_id, dependency_key),
  -- Humans only, structural (§4.3).
  CONSTRAINT decision_dependencies_declarer_kind_fk   FOREIGN KEY (workspace_id, declared_by, declarer_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON decision_dependencies TO cohivela_app;

CREATE TABLE validation_observations (
  workspace_id      uuid        NOT NULL,
  id                uuid        NOT NULL,
  decision_id       uuid        NOT NULL,
  revision_no       integer     NOT NULL,
  content_hash      bytea       NOT NULL,
  -- Constant, so the revision_fk below can require an accept decision on the revision.
  accepted_outcome  text        NOT NULL DEFAULT 'accept',
  result            text        NOT NULL,
  rationale         text        NOT NULL,
  validated_by      uuid        NOT NULL,
  validator_kind    text        NOT NULL DEFAULT 'human',
  validated_at      timestamptz NOT NULL,
  CONSTRAINT validation_observations_pkey                 PRIMARY KEY (id),
  -- Target of validation_checks.
  CONSTRAINT validation_observations_workspace_id_id      UNIQUE (workspace_id, id),
  CONSTRAINT validation_observations_accepted_outcome_check CHECK (accepted_outcome = 'accept'),
  CONSTRAINT validation_observations_result_check         CHECK (result IN ('supported', 'uncertain', 'unsupported')),
  CONSTRAINT validation_observations_rationale_check      CHECK (octet_length(rationale) BETWEEN 1 AND 8192),
  CONSTRAINT validation_observations_validator_kind_check CHECK (validator_kind = 'human'),
  CONSTRAINT validation_observations_content_hash_check   CHECK (octet_length(content_hash) = 32),
  -- The exact-content binding, as for human decisions (invariant 4).
  CONSTRAINT validation_observations_revision_fk          FOREIGN KEY (workspace_id, decision_id, revision_no, content_hash)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no, content_hash),
  -- Only a revision a human accepted can be validated.
  CONSTRAINT validation_observations_accepted_fk          FOREIGN KEY (workspace_id, decision_id, revision_no, accepted_outcome)
    REFERENCES human_decisions (workspace_id, decision_id, revision_no, outcome),
  -- Humans only, structural (§4.3).
  CONSTRAINT validation_observations_validator_kind_fk    FOREIGN KEY (workspace_id, validated_by, validator_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON validation_observations TO cohivela_app;

CREATE TABLE validation_checks (
  workspace_id    uuid    NOT NULL,
  validation_id   uuid    NOT NULL,
  dependency_key  text    NOT NULL,
  seq             integer NOT NULL,
  content_hash    bytea   NOT NULL,
  CONSTRAINT validation_checks_pkey          PRIMARY KEY (workspace_id, validation_id, dependency_key),
  CONSTRAINT validation_checks_validation_fk FOREIGN KEY (workspace_id, validation_id)
    REFERENCES validation_observations (workspace_id, id),
  -- The exact-version binding: a check can never disagree with the version it names.
  CONSTRAINT validation_checks_version_fk    FOREIGN KEY (workspace_id, dependency_key, seq, content_hash)
    REFERENCES dependency_versions (workspace_id, dependency_key, seq, content_hash)
);
GRANT SELECT, INSERT ON validation_checks TO cohivela_app;

-- +goose Down
DROP TABLE validation_checks;
DROP TABLE validation_observations;
DROP TABLE decision_dependencies;
DROP TABLE dependency_versions;
DROP TABLE dependencies;
