-- Decision records, their immutable revisions, alternatives, references,
-- human decisions and re-proposal matches. architecture/04-data-model.md §4.4;
-- limits in architecture/07-cross-cutting.md §7.9.

-- +goose Up
CREATE TABLE decision_records (
  workspace_id          uuid        NOT NULL,
  id                    uuid        NOT NULL,
  subject_key           text        NOT NULL,
  owner_id              uuid        NOT NULL,
  owner_kind            text        NOT NULL DEFAULT 'human',
  latest_revision_no    integer     NOT NULL,
  -- Cached pointer, bound to an accept decision by decision_records_accepted_fk below.
  accepted_revision_no  integer     NULL,
  accepted_outcome      text        NOT NULL DEFAULT 'accept',
  created_by            uuid        NOT NULL,
  created_at            timestamptz NOT NULL,
  CONSTRAINT decision_records_pkey                 PRIMARY KEY (id),
  CONSTRAINT decision_records_workspace_id_id      UNIQUE (workspace_id, id),
  CONSTRAINT decision_records_subject_key          UNIQUE (workspace_id, subject_key),
  CONSTRAINT decision_records_subject_key_check    CHECK (subject_key ~ '^[a-z0-9._:/-]{1,128}$'),
  CONSTRAINT decision_records_owner_kind_check     CHECK (owner_kind = 'human'),
  CONSTRAINT decision_records_latest_check         CHECK (latest_revision_no >= 1),
  CONSTRAINT decision_records_accepted_check       CHECK (accepted_revision_no BETWEEN 1 AND latest_revision_no),
  CONSTRAINT decision_records_accepted_outcome_check CHECK (accepted_outcome = 'accept'),
  -- Humans only, structural (§4.3).
  CONSTRAINT decision_records_owner_kind_fk        FOREIGN KEY (workspace_id, owner_id, owner_kind)
    REFERENCES principals (workspace_id, id, kind),
  CONSTRAINT decision_records_created_by_fk        FOREIGN KEY (workspace_id, created_by)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON decision_records TO cohivela_app;
GRANT UPDATE (latest_revision_no, accepted_revision_no) ON decision_records TO cohivela_app;

CREATE TABLE decision_revisions (
  workspace_id       uuid        NOT NULL,
  decision_id        uuid        NOT NULL,
  revision_no        integer     NOT NULL,
  title              text        NOT NULL,
  context            text        NOT NULL,
  chosen_option_key  text        NOT NULL,
  chosen_summary     text        NOT NULL,
  chosen_rationale   text        NOT NULL,
  reconsiders        boolean     NOT NULL,
  what_changed       text        NULL,
  proposed_via       text        NOT NULL,
  author_id          uuid        NOT NULL,
  created_at         timestamptz NOT NULL,
  content_hash       bytea       NOT NULL,
  CONSTRAINT decision_revisions_pkey                PRIMARY KEY (workspace_id, decision_id, revision_no),
  -- Target of the exact-content binding of human decisions and validations (§4.4).
  CONSTRAINT decision_revisions_content_hash        UNIQUE (workspace_id, decision_id, revision_no, content_hash),
  CONSTRAINT decision_revisions_revision_no_check   CHECK (revision_no >= 1),
  CONSTRAINT decision_revisions_title_check         CHECK (char_length(title) BETWEEN 1 AND 200),
  CONSTRAINT decision_revisions_context_check       CHECK (octet_length(context) BETWEEN 1 AND 8192),
  CONSTRAINT decision_revisions_chosen_key_check    CHECK (chosen_option_key ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(chosen_option_key) <= 64),
  CONSTRAINT decision_revisions_chosen_summary_check CHECK (char_length(chosen_summary) BETWEEN 1 AND 500),
  CONSTRAINT decision_revisions_rationale_check     CHECK (octet_length(chosen_rationale) BETWEEN 1 AND 8192),
  CONSTRAINT decision_revisions_what_changed_check  CHECK (octet_length(what_changed) BETWEEN 1 AND 8192),
  CONSTRAINT decision_revisions_reconsiders_check   CHECK (reconsiders = (what_changed IS NOT NULL)),
  CONSTRAINT decision_revisions_proposed_via_check  CHECK (proposed_via IN ('agent', 'human', 'import')),
  CONSTRAINT decision_revisions_content_hash_check  CHECK (octet_length(content_hash) = 32),
  CONSTRAINT decision_revisions_record_fk           FOREIGN KEY (workspace_id, decision_id)
    REFERENCES decision_records (workspace_id, id),
  CONSTRAINT decision_revisions_author_fk           FOREIGN KEY (workspace_id, author_id)
    REFERENCES principals (workspace_id, id)
);
GRANT SELECT, INSERT ON decision_revisions TO cohivela_app;

CREATE TABLE decision_alternatives (
  workspace_id      uuid    NOT NULL,
  decision_id       uuid    NOT NULL,
  revision_no       integer NOT NULL,
  ordinal           integer NOT NULL,
  option_key        text    NOT NULL,
  summary           text    NOT NULL,
  rejection_reason  text    NOT NULL,
  CONSTRAINT decision_alternatives_pkey          PRIMARY KEY (workspace_id, decision_id, revision_no, ordinal),
  CONSTRAINT decision_alternatives_option_key    UNIQUE (workspace_id, decision_id, revision_no, option_key),
  CONSTRAINT decision_alternatives_ordinal_check CHECK (ordinal BETWEEN 1 AND 20),
  CONSTRAINT decision_alternatives_key_check     CHECK (option_key ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(option_key) <= 64),
  CONSTRAINT decision_alternatives_summary_check CHECK (char_length(summary) BETWEEN 1 AND 500),
  CONSTRAINT decision_alternatives_reason_check  CHECK (octet_length(rejection_reason) BETWEEN 1 AND 8192),
  CONSTRAINT decision_alternatives_revision_fk   FOREIGN KEY (workspace_id, decision_id, revision_no)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no)
);
GRANT SELECT, INSERT ON decision_alternatives TO cohivela_app;

CREATE TABLE revision_references (
  workspace_id  uuid    NOT NULL,
  decision_id   uuid    NOT NULL,
  revision_no   integer NOT NULL,
  ordinal       integer NOT NULL,
  label         text    NOT NULL,
  -- Stored as text and never fetched; http(s) only, so a client that renders
  -- it as a link cannot be handed a javascript: or data: URL.
  url           text    NOT NULL,
  CONSTRAINT revision_references_pkey          PRIMARY KEY (workspace_id, decision_id, revision_no, ordinal),
  CONSTRAINT revision_references_ordinal_check CHECK (ordinal BETWEEN 1 AND 20),
  CONSTRAINT revision_references_label_check   CHECK (char_length(label) BETWEEN 1 AND 200),
  CONSTRAINT revision_references_url_check     CHECK (url ~ '^https?://[^\s]+$' AND char_length(url) <= 2048),
  CONSTRAINT revision_references_revision_fk   FOREIGN KEY (workspace_id, decision_id, revision_no)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no)
);
GRANT SELECT, INSERT ON revision_references TO cohivela_app;

CREATE TABLE human_decisions (
  workspace_id  uuid        NOT NULL,
  id            uuid        NOT NULL,
  decision_id   uuid        NOT NULL,
  revision_no   integer     NOT NULL,
  content_hash  bytea       NOT NULL,
  outcome       text        NOT NULL,
  reason        text        NULL,
  decided_by    uuid        NOT NULL,
  decider_kind  text        NOT NULL DEFAULT 'human',
  decided_at    timestamptz NOT NULL,
  CONSTRAINT human_decisions_pkey               PRIMARY KEY (id),
  -- At most one decision per revision.
  CONSTRAINT human_decisions_revision           UNIQUE (workspace_id, decision_id, revision_no),
  -- Target of the accepted-pointer binding on decision_records.
  CONSTRAINT human_decisions_revision_outcome   UNIQUE (workspace_id, decision_id, revision_no, outcome),
  CONSTRAINT human_decisions_outcome_check      CHECK (outcome IN ('accept', 'reject')),
  CONSTRAINT human_decisions_reason_check       CHECK (octet_length(reason) BETWEEN 1 AND 8192),
  CONSTRAINT human_decisions_reject_reason_check CHECK (outcome = 'accept' OR reason IS NOT NULL),
  CONSTRAINT human_decisions_decider_kind_check CHECK (decider_kind = 'human'),
  CONSTRAINT human_decisions_content_hash_check CHECK (octet_length(content_hash) = 32),
  -- The exact-content binding: the decision names the hash the human reviewed (invariant 4).
  CONSTRAINT human_decisions_revision_fk        FOREIGN KEY (workspace_id, decision_id, revision_no, content_hash)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no, content_hash),
  CONSTRAINT human_decisions_decider_kind_fk    FOREIGN KEY (workspace_id, decided_by, decider_kind)
    REFERENCES principals (workspace_id, id, kind)
);
GRANT SELECT, INSERT ON human_decisions TO cohivela_app;

-- Checked at commit: the record row is updated (taking its lock) before the
-- human decision it points at is inserted (§4.4).
ALTER TABLE decision_records ADD CONSTRAINT decision_records_accepted_fk
  FOREIGN KEY (workspace_id, id, accepted_revision_no, accepted_outcome)
  REFERENCES human_decisions (workspace_id, decision_id, revision_no, outcome)
  DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE reproposal_matches (
  workspace_id         uuid    NOT NULL,
  decision_id          uuid    NOT NULL,
  revision_no          integer NOT NULL,
  option_key           text    NOT NULL,
  acknowledged         boolean NOT NULL,
  -- A reference to the earlier rejection, never a copy of its reason (SQL-KEY-10).
  matched_revision_no  integer NOT NULL,
  matched_source       text    NOT NULL,
  CONSTRAINT reproposal_matches_pkey           PRIMARY KEY (workspace_id, decision_id, revision_no),
  CONSTRAINT reproposal_matches_key_check      CHECK (option_key ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(option_key) <= 64),
  CONSTRAINT reproposal_matches_matched_check  CHECK (matched_revision_no BETWEEN 1 AND revision_no - 1),
  CONSTRAINT reproposal_matches_source_check   CHECK (matched_source IN ('alternative', 'rejected_revision')),
  CONSTRAINT reproposal_matches_revision_fk    FOREIGN KEY (workspace_id, decision_id, revision_no)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no),
  CONSTRAINT reproposal_matches_matched_fk     FOREIGN KEY (workspace_id, decision_id, matched_revision_no)
    REFERENCES decision_revisions (workspace_id, decision_id, revision_no)
);
GRANT SELECT, INSERT ON reproposal_matches TO cohivela_app;

-- +goose Down
DROP TABLE reproposal_matches;
ALTER TABLE decision_records DROP CONSTRAINT decision_records_accepted_fk;
DROP TABLE human_decisions;
DROP TABLE revision_references;
DROP TABLE decision_alternatives;
DROP TABLE decision_revisions;
DROP TABLE decision_records;
