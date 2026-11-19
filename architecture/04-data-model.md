# 4. Data model

PostgreSQL is the system of record. This page lists every M1 table, its keys and its owning module. Column lists show the important columns; the migrations are authoritative for the exact DDL.

## 4.1 Conventions

| Topic | Rule | Why |
|---|---|---|
| Names | `snake_case`, plural table names, singular column names | Readable SQL |
| Tenant column | Every tenant-owned table starts with `workspace_id uuid NOT NULL` | Invariant 6 |
| Aggregate roots | `id uuid PRIMARY KEY` (UUIDv7 from Go) **and** `UNIQUE (workspace_id, id)` as the target of composite foreign keys | A bare `id` can never link across workspaces |
| Immutable children | Natural composite primary key, e.g. `(workspace_id, decision_id, revision_no)` | Order and uniqueness are part of the meaning |
| Foreign keys | Always include `workspace_id`: `FOREIGN KEY (workspace_id, decision_id) REFERENCES decision_records (workspace_id, id)` | Cross-workspace links are rejected by the schema |
| Enumerations | `text` with a `CHECK (col IN (...))`, not PostgreSQL enums | Adding and removing values stays a simple migration |
| Text limits | `CHECK (char_length(col) BETWEEN 1 AND n)` mirroring the domain rules | The database rejects what the service should have rejected |
| Time | `timestamptz NOT NULL`, written from the injected Go clock in UTC, truncated to microseconds | Deterministic tests; matches `timestamptz` precision |
| Hashes | `bytea` with `CHECK (octet_length(col) = 32)` | SHA-256, never hex strings |
| Revision counters | `bigint` for mutable aggregates, `integer` for revision numbers of a record | — |
| Deletion | No `DELETE` in application code. Immutable tables have `UPDATE` and `DELETE` revoked from the application role | Invariant 2, enforced by grants |

## 4.2 Entity relationships

```mermaid
erDiagram
  workspaces ||--o{ principals : has
  workspaces ||--o{ tasks : has
  tasks ||--o{ task_transitions : logs
  tasks ||--o{ task_subjects : "depends on"
  workspaces ||--o{ decision_records : has
  decision_records ||--|{ decision_revisions : "1..n"
  decision_revisions ||--o{ decision_alternatives : lists
  decision_revisions ||--o{ revision_references : cites
  decision_revisions ||--o| human_decisions : "decided by (0..1)"
  decision_revisions ||--o| reproposal_matches : "flagged by (0..1)"
  workspaces ||--o{ dependencies : catalogs
  dependencies ||--o{ dependency_versions : "append-only"
  decision_records ||--o{ decision_dependencies : declares
  dependencies ||--o{ decision_dependencies : "declared by"
  decision_revisions ||--o{ validation_observations : "validated by"
  validation_observations ||--|{ validation_checks : "checked versions"
  dependency_versions ||--o{ validation_checks : "was checked"
  decision_records ||--o{ revalidation_items : routes
  revalidation_items ||--o{ revalidation_item_transitions : logs
  principals ||--o{ idempotency_keys : "scoped to"
```

## 4.3 `tenancy` module

**`workspaces`** — `id` PK, `slug` UNIQUE (`a-z0-9-`, 3–64), `name` (1–200 characters), `created_at`. Not tenant-owned: it *is* the tenant.

**`principals`** — `workspace_id`, `id`, `kind` (`human` | `agent` | `service`), `handle` (unique per workspace; the handle format of [§7.9](07-cross-cutting.md#79-limits)), `display_name` (1–200 characters), `disabled_at` (nullable), `created_at`.

- `PRIMARY KEY (id)`, `UNIQUE (workspace_id, id)`, `UNIQUE (workspace_id, handle)`.
- `UNIQUE (workspace_id, id, kind)`: the target for "this column must reference a **human**" (below).

**Server-mode credentials** (migration 00012; [§9.3](09-server-mode.md#93-identities-and-credentials)), all immutable, `INSERT` only:

- **`identities`** — PK `(workspace_id, issuer, subject)`, `UNIQUE (workspace_id, principal_id, issuer)`; `issuer` `https://`, at most 2,048 characters, in printable ASCII without spaces (`^https://[!-~]+$`, checked by the service; not built yet), which the `CHECK` `^https://[^\s]+$` accepts under any locale; `subject` 1–255 characters; the principal and `created_by` are humans, structural.
- **`tokens`** — PK `(id)`, `UNIQUE (workspace_id, id)`; `holder_kind` `agent` | `service` with a composite key to the principal's kind; `label` 1–200 characters; `secret_hash` 32 bytes (`SHA-256("cohivela.token.v1\n" ‖ secret)`); `expires_at` 1 to 365 days after `created_at`; `created_by` a human, structural.
- **`token_revocations`** — PK `(workspace_id, token_id)`, so a token is revoked once and no update can clear it; `revoked_by` a human, structural.
- **`principal_disablements`** — PK `(workspace_id, principal_id)`; `reason` 1–8,192 bytes; `disabled_by` a human, structural. Written in the same transaction that sets `principals.disabled_at`, which is what resolution and authentication read.

### Structural "humans only"

Tables whose rows only a human may create carry a constant kind column and reference the principal with it:

```sql
decided_by    uuid NOT NULL,
decider_kind  text NOT NULL DEFAULT 'human' CHECK (decider_kind = 'human'),
FOREIGN KEY (workspace_id, decided_by, decider_kind)
  REFERENCES principals (workspace_id, id, kind)
```

The service already returns `forbidden` for agents. This constraint is defense in depth: a bug, a hand-written SQL script or a narrower database role still cannot attribute a human decision to an agent. It is used on `human_decisions`, `validation_observations`, `decision_dependencies.declared_by`, `tasks.owner_id`, `decision_records.owner_id`, `revalidation_items.owner_id`, and on the credential tables `identities.principal_id` and `.created_by`, `tokens.created_by`, `token_revocations.revoked_by` and `principal_disablements.disabled_by`.

A principal's kind never changes after creation, so the constraint cannot be bypassed by changing the principal later. This is enforced by the service and by grants: the application role has **column-level** `UPDATE (display_name, disabled_at)` on `principals` and no table-level `UPDATE`. (Revoking `UPDATE (kind)` alone would have no effect while a table-level grant exists.)

## 4.4 `decision` module

**`decision_records`** — the aggregate root, one per subject.

| Column | Notes |
|---|---|
| `workspace_id`, `id` | PK `(id)`, `UNIQUE (workspace_id, id)` |
| `subject_key` | `UNIQUE (workspace_id, subject_key)` |
| `owner_id`, `owner_kind` | Human only, structural (§4.3) |
| `latest_revision_no` | `integer NOT NULL` ≥ 1 |
| `accepted_revision_no` | `integer NULL`; ≤ `latest_revision_no` |
| `created_by`, `created_at` | — |

`latest_revision_no` and `accepted_revision_no` are the only mutable columns. (Lifecycle and archive columns arrive with archiving, after M1.) They are always changed by a **conditional** `UPDATE … WHERE latest_revision_no = $expected`, which both serializes writers on the row and implements the expected-revision rule. They are written in the same transaction as the revision or the human decision they summarize.

`accepted_revision_no` is a cached pointer, so it is **bound structurally** to an `accept` decision and cannot be set without one:

```sql
accepted_revision_no  integer NULL,
accepted_outcome      text NOT NULL DEFAULT 'accept' CHECK (accepted_outcome = 'accept'),
FOREIGN KEY (workspace_id, id, accepted_revision_no, accepted_outcome)
  REFERENCES human_decisions (workspace_id, decision_id, revision_no, outcome)
  DEFERRABLE INITIALLY DEFERRED
```

The foreign key is checked at commit, because the record row is updated (to take the row lock) before the human decision row is inserted. With `accepted_revision_no` NULL the key is not checked (`MATCH SIMPLE`).

**`decision_revisions`** — immutable.

| Column | Notes |
|---|---|
| `workspace_id`, `decision_id`, `revision_no` | PK; FK `(workspace_id, decision_id)` → `decision_records` |
| `revision_no` | ≥ 1 |
| `title`, `context` | Length checks (context 1–8,192 bytes) |
| `chosen_option_key`, `chosen_summary`, `chosen_rationale` | Normalized key format (`option-key.v1`, ≤ 64), summary 1–500 characters, rationale 1–8,192 bytes |
| `reconsiders` (bool), `what_changed` | `CHECK (reconsiders = (what_changed IS NOT NULL))` and non-empty when present |
| `proposed_via` | `agent` \| `human` \| `import` |
| `author_id`, `created_at` | FK to principals |
| `content_hash` | 32 bytes; `UNIQUE (workspace_id, decision_id, revision_no, content_hash)` as the target for binding |

**`decision_alternatives`** — immutable. PK `(workspace_id, decision_id, revision_no, ordinal)` with `ordinal` 1–20; `option_key` (`UNIQUE` per revision), `summary`, `rejection_reason` (non-empty). FK to `decision_revisions`. That the chosen key differs from every alternative is checked by the service.

**`revision_references`** — immutable. PK `(workspace_id, decision_id, revision_no, ordinal)` with `ordinal` 1–20; `label`, `url` (`^https?://`, no white space, ≤ 2,048 characters). Stored as text, never fetched.

**`human_decisions`** — immutable.

| Column | Notes |
|---|---|
| `workspace_id`, `id` | PK `(id)` |
| `decision_id`, `revision_no`, `content_hash` | FK `(workspace_id, decision_id, revision_no, content_hash)` → `decision_revisions` — **the exact-content binding** |
| `outcome` | `accept` \| `reject` |
| `reason` | Required when `outcome = 'reject'` (CHECK) |
| `decided_by`, `decider_kind` | Human only, structural |
| `decided_at` | — |

`UNIQUE (workspace_id, decision_id, revision_no)`: at most one decision per revision. Combined with the conditional update on `decision_records`, two concurrent deciders produce exactly one row. `UNIQUE (workspace_id, decision_id, revision_no, outcome)` is the target of the accepted-pointer binding above.

**`reproposal_matches`** — immutable, at most one per revision. PK `(workspace_id, decision_id, revision_no)`; `option_key`, `acknowledged` (bool), `matched_revision_no` (an earlier revision of the same record, by foreign key), `matched_source` (`alternative` \| `rejected_revision`). It stores a *reference* to the earlier rejection, not a copy of its reason, so later permission rules apply to the reason at its source.

## 4.5 `validity` module

**`dependencies`** — the catalog of dependency keys. PK `(workspace_id, dependency_key)`; `dependency_key` has the same format CHECK as `subject_key`; `kind` (`contract`), `latest_seq` (`integer NOT NULL DEFAULT 0`), `created_at`.

Recording a version runs one upsert, `INSERT INTO dependencies … latest_seq = 1 ON CONFLICT DO UPDATE SET latest_seq = latest_seq + 1 RETURNING latest_seq`, so the first version also creates the key. The row lock serializes concurrent recorders of the same key, so sequence numbers have no gaps or duplicates and need no retry loop. Declaring a dependency also adds its key (with `latest_seq` 0) when it is new.

**`dependency_versions`** — immutable. PK `(workspace_id, dependency_key, seq)`; `version_label` (1–200 characters), `content_hash`, `observed_at`, `recorded_by`, `recorded_at`, `source` (`manual` \| `fixture`). The same hash may repeat under a new `seq`. `UNIQUE (workspace_id, dependency_key, seq, content_hash)` is the target for validation checks.

**`decision_dependencies`** — immutable in M1. PK `(workspace_id, decision_id, dependency_key)`; `declared_by` with `declarer_kind` (humans only, structural), `declared_at`. FKs to `decision_records` and `dependencies`. Undeclaring is not offered in M1 (see the [domain model](03-domain-model.md#34-validity-and-revalidation)).

**`validation_observations`** — immutable. `id` PK and `UNIQUE (workspace_id, id)` (the target of `validation_checks`); `workspace_id`, `decision_id`, `revision_no`, `content_hash` (FK to `decision_revisions`, same binding as human decisions), `accepted_outcome` (constant `'accept'`, FK `(workspace_id, decision_id, revision_no, accepted_outcome)` → `human_decisions`, so only a revision a human accepted can be validated), `result` (`supported` \| `uncertain` \| `unsupported`), `rationale`, `validated_by`, `validator_kind` (human only, structural), `validated_at`.

**`validation_checks`** — immutable. PK `(workspace_id, validation_id, dependency_key)`; `seq`, `content_hash`. FK `(workspace_id, dependency_key, seq, content_hash)` → `dependency_versions`, so a check can never disagree with the version it names.

**`revalidation_items`** — mutable state, logged.

| Column | Notes |
|---|---|
| `workspace_id`, `id` | PK `(id)`, `UNIQUE (workspace_id, id)` (the target of `revalidation_item_transitions`) |
| `decision_id`, `dependency_key` | FK `(workspace_id, decision_id, dependency_key)` → `decision_dependencies`: an item is always about a declared dependency |
| `accepted_revision_no` | The accepted revision the item was computed for (closing rule 1); FK to `decision_revisions` |
| `fingerprint` | 32 bytes. Partial unique index `UNIQUE (workspace_id, decision_id, fingerprint) WHERE state = 'open'` — deduplicates open items only, so a change that returns after its item closed opens a new one |
| `validated_seq` (nullable), `latest_seq` (nullable) | What was compared; NULL means "not checked" or "no version". Each is a FK to `dependency_versions` when set |
| `owner_id`, `owner_kind` | Routed to the record owner at creation; humans only, structural (§4.3) |
| `state` | `open` \| `resolved` \| `obsolete` |
| `opened_at`, `closed_at`, `close_rule` | `close_rule` ∈ `new_accepted_revision`, `validated`, `fingerprint_gone`. Checks: an open item has neither `closed_at` nor `close_rule`, a closed one has both; `resolved` only by `validated`, `obsolete` only by the other two rules |

An index on `validation_observations (workspace_id, decision_id, revision_no, validated_at DESC, id DESC)` serves the "latest validation" read of the scan and the brief.

The scan reads a record's open items `FOR UPDATE`, and closing is a conditional `UPDATE … WHERE id = $1 AND state = 'open'`. The scan runs at `REPEATABLE READ`, so if another scan closed an item after this scan's snapshot began, PostgreSQL raises a serialization failure (`40001`) rather than returning zero rows, and the record is retried from a fresh snapshot. The lock on read matters: without it, a scan whose snapshot predates a validation and the close of the item it answered would see the item open, find the open-item index free, and open a second item for a change already resolved.

**`revalidation_item_transitions`** — immutable log. PK `(workspace_id, item_id, to_state)`; `from_state`, `close_rule`, `actor_id`, `at`. An item has at most two rows: opened (`from_state` and `close_rule` NULL) and closed (from `open`, with the rule that matches the target state, checked).

## 4.6 `task` module

**`tasks`** — `id` PK, `workspace_id`, `title`, `objective`, `kind`, `state`, `owner_id` and `owner_kind` (human only, structural), `assignee_id` (nullable, any principal), `revision bigint NOT NULL DEFAULT 1` (≥ 1), `created_by`, `created_at`, `updated_at`. `UNIQUE (workspace_id, id)`. Every principal column is a composite foreign key to `principals`; there is no separate key to `workspaces`, because the owner key already requires a principal, and so a workspace, with the same `workspace_id`.

**`task_transitions`** — immutable. PK `(workspace_id, task_id, revision)`, where `revision` is the task's revision **after** the transition; `from_state` (NULL for the creation row), `to_state`, `reason` (nullable), `actor_id`, `at`. Creating a task writes the row for revision 1; the first move writes revision 2. The primary key makes "two transitions from the same revision" impossible even if the conditional update were forgotten. Two checks mirror the domain rules ([§3.5](03-domain-model.md#35-tasks)): `(revision = 1) = (from_state IS NULL)`, and a reason is present when the move blocks, cancels, reopens or goes from `in_review` back to `in_progress`.

**`task_subjects`** — immutable. PK `(workspace_id, task_id, subject_key)`; `subject_key` (subject-key format), `added_by`, `added_at`. `subject_key` is deliberately **not** a foreign key to `decision_records`: a task may depend on a subject nobody has decided yet, and the brief reports that as an omission.

## 4.7 Platform: `idempotency_keys`

PK `(workspace_id, principal_id, operation, key)`; `operation` (`a-z . _`, starting with a letter, up to 64 characters, e.g. `task.create`), `key` (the idempotency key format of [§7.9](07-cross-cutting.md#79-limits)), `request_hash` (32 bytes), `result_ref` (1–128 characters, e.g. a UUID or `decision_id:revision_no`; NULL only between the claim and the effect inside one transaction), `created_at`. FK `(workspace_id, principal_id)` → `principals`. `result_ref` is the only mutable column. See [cross-cutting](07-cross-cutting.md#74-idempotency). Rows are kept for at least 7 days. Server mode adds `cohivela maintenance prune-idempotency`, run by the operator with the owner role ([§9.7](09-server-mode.md#97-operations)); until then they are kept indefinitely.

## 4.8 Mutable columns

Everything not listed here is immutable after insert. Grants follow this list exactly.

| Table | Mutable columns |
|---|---|
| `principals` | `display_name`, `disabled_at` |
| `tasks` | `state`, `assignee_id`, `revision`, `updated_at` |
| `decision_records` | `latest_revision_no`, `accepted_revision_no` |
| `dependencies` | `latest_seq` |
| `revalidation_items` | `state`, `closed_at`, `close_rule` |
| `idempotency_keys` | `result_ref` |

## 4.9 Mapping database errors

Constraint violations are translated **by constraint name** in the owning module's `store.go`, because the same SQLSTATE means different things in different places. For example, a `23505` unique violation on `decision_records_subject_key` during a first proposal is a `revision_conflict` ("someone created this subject first"), while `23505` on `principals_handle` is a `conflict`, and a `23503` on the content-hash foreign key of `human_decisions` is a `revision_conflict` ("content changed"). Constraints are therefore always named explicitly in migrations.

`platform/postgres` provides only the fallback for unnamed cases: `23505` → `conflict`, `23503` / `23514` → `invalid`, `42501` (a grant or a row-level security policy refused the statement) → `forbidden`, `40001` / `40P01` → retry, connection errors → `unavailable`. A store reaching the fallback for a known constraint is a bug.

A violation of a humans-only key (for example `decision_records_owner_kind_fk` when the named owner is an agent) maps to `invalid` ("owner must be a human principal").

When a conditional update matches zero rows, the store re-reads the row inside the same transaction to classify the cause (`not_found` versus `revision_conflict` with the current value), rather than guessing.

## 4.10 Database roles and grants

| Role | Used by | Rights |
|---|---|---|
| `cohivela_owner` | `cohivela migrate` | Owns the schema; DDL |
| `cohivela_app` | CLI commands, `serve`, `worker` | `SELECT, INSERT` on all Cohivela tables; `SELECT` only on `goose_db_version`; **column-level** `UPDATE` only on the mutable columns in §4.8; no table-level `UPDATE`; no `DELETE`; no DDL |

Tests prove the negative cases: the application role cannot run DDL, cannot update or delete an immutable row, and cannot change `principals.kind`.

Row-level security policies keyed on `workspace_id` are enabled on every tenant table (migrations 00007 to 00011, [§9.5](09-server-mode.md#95-row-level-security)) and tested under the application role. Migration 00013 grants the application role `SELECT` on `goose_db_version`, so `serve` and `/readyz` can check the schema is current ([§9.2](09-server-mode.md#92-deployment)); it cannot change it.

### Creating the roles

Roles are cluster-level objects, so migrations cannot create them; migrations only grant to them.

- **Development:** the Compose init script (`deploy/dev/initdb/01-roles-and-databases.sql`) creates `cohivela_owner` and `cohivela_app` with development-only passwords, makes `cohivela_owner` the owner of both the development and test databases, and revokes `CONNECT` and `TEMPORARY` on them from `PUBLIC`, so the application role cannot create even temporary tables. The `.env.example` URLs point at the matching roles.
- **Self-hosting:** an operator guide (planned, before the first release) will give the exact `CREATE ROLE` and `GRANT CONNECT` statements to run once as a superuser before `cohivela migrate up`.
- **Tests:** `make test-db` runs `cohivela migrate up` against the test database with the owner URL **before** `go test`, then the tests connect with the application-role URL.

## 4.11 Migrations

- Goose SQL files, embedded in the binary, applied by `cohivela migrate up` with the owner role. The application never migrates on start.
- **One migrator at a time.** `migrate up` and `migrate status` hold a PostgreSQL session advisory lock (goose's fixed lock ID) for the whole run. A second migrator retries once per second for up to 60 seconds, then exits 1 with `unavailable`; it applies nothing.
- Goose records applied versions in its own table `goose_db_version`, created and owned by `cohivela_owner`. It is goose's schema, not Cohivela's, so the rules of §4.1 do not apply to it; the application role may only read it. Every connection Cohivela opens uses the session time zone UTC, so goose's `tstamp` (a `timestamp` without time zone, filled by `now()`) holds UTC and `migrate status` prints it with a `Z` suffix.
- File names: `NNNNN_<module>_<change>.sql`, e.g. `00002_decision_create_records.sql`. One module per migration; a migration on goose's own table names `migrations`, the package that runs goose (00013).
- **Forward-only.** An applied migration is never edited. Mistakes are fixed by a new migration. Down migrations are written for development convenience only and are not run in production.
- **Each migration runs in one transaction.** Statements that cannot (for example `CREATE INDEX CONCURRENTLY`) go in their own migration marked `-- +goose NO TRANSACTION`.
- **Breaking changes use expand → migrate → contract** across releases: add the new column, write both, backfill, switch reads, then drop the old one in a later release.
- Grants for every new table are part of the migration that creates it.
- A migration that changes an immutable table, an authority rule or a key needs a decision record.
