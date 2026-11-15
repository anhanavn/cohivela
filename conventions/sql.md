# SQL and migration conventions

These rules cover the PostgreSQL schema, the SQL in each module's `store.go` and `read.go`, transactions, locking, error mapping, grants, migrations and indexes. They turn the [data model](../architecture/04-data-model.md), the [concurrency and idempotency design](../architecture/07-cross-cutting.md#73-concurrency) and the [transaction map](../architecture/08-system-design.md#89-lld-4--transaction-map) into checks a reviewer can apply to a diff. Where this page and the architecture disagree, the architecture wins and this page is fixed. Rule IDs, severities and the change process are defined in the [conventions README](README.md).

**Status.** No linter or CI job checks these rules yet; review does, helped by tests: `internal/platform/migrations` tests file names and searches migrations for several forbidden patterns (enum types, function defaults, referential actions, table-level or destructive grants, role statements), and each module's `schema_test.go` fails when a constraint on one of the tables it lists has no violating case (or a stated exemption), or when the application role's grants on those tables differ from §4.8. A new table is added to its module's lists by hand; review checks that. Existing today: `platform/errs`, `platform/idempotency` with the `idempotency_keys` table, the transaction helpers `postgres.InTx`, `InReadTx` and `InSnapshotTx`, the `postgres.DBTX` interface, the fallback mapping `postgres.Classify`, the `cohivela migrate` command, `internal/platform/migrations` with embedded goose migrations, the owner and test-owner URLs (`COHIVELA_MIGRATE_DATABASE_URL`, `COHIVELA_TEST_MIGRATE_DATABASE_URL`), the `cohivela_owner` and `cohivela_app` roles and the role-separated development URLs. Rules that depend on them apply from the change that introduces them.

## SCHEMA — Tables, columns and constraints

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-SCHEMA-01 | Table and column names are `snake_case`; tables are plural, columns singular. | minor | One readable style across modules ([data model §4.1](../architecture/04-data-model.md#41-conventions)). |
| SQL-SCHEMA-02 | Every primary key, unique, foreign key and check constraint, and every index, is created with an explicit name (`CONSTRAINT <name> …`, `CREATE INDEX <name> …`). `NOT NULL` needs no name. | major | Stores map errors by constraint name ([§4.9](../architecture/04-data-model.md#49-mapping-database-errors)); a generated name is not a stable contract. |
| SQL-SCHEMA-03 | Names follow the pattern below, start with the table name, are unique in the schema and are at most 63 bytes. | minor | `PgError.ConstraintName` carries the name alone; PostgreSQL truncates longer identifiers, and a truncated name would not match the Go constant. |
| SQL-SCHEMA-04 | Enumerations are `text` with a named `CHECK (col IN (…))`; never `CREATE TYPE … AS ENUM`. | minor | Adding or removing a value stays a simple migration (§4.1). |
| SQL-SCHEMA-05 | Instants are `timestamptz`; never `timestamp` without time zone, epoch numbers or text. | major | Stored in UTC with microsecond precision, matching the Go clock ([§7.6](../architecture/07-cross-cutting.md#76-time-and-identifiers)). |
| SQL-SCHEMA-06 | Hashes are `bytea` with a named `CHECK (octet_length(col) = 32)`; never hex or base64 text. | major | SHA-256 stored as 32 raw bytes ([§7.5](../architecture/07-cross-cutting.md#75-content-hashing)); PostgreSQL `bytea` has no length modifier, so the check is the length rule. |
| SQL-SCHEMA-07 | Every free-text column has a named length check with the limit from [§7.9](../architecture/07-cross-cutting.md#79-limits) or the data model (for example `workspaces.slug` 3–64): `char_length` for short fields (keys, titles), `octet_length` for long text. A text column without a documented limit adds one to §7.9 or the data model in the same pull request. Columns already restricted by an `IN (…)` or equality `CHECK` (SQL-SCHEMA-04, SQL-KEY-06) need no separate length check. | major | The database rejects what the service should already have rejected; a documented limit makes the check reviewable. |
| SQL-SCHEMA-08 | Columns are `NOT NULL` unless NULL has a meaning stated in the data model (for example `validated_seq` NULL = "not checked"). | major | Invariant 5: missing data is explicit, never an accidental NULL. |
| SQL-SCHEMA-09 | Single-row rules are `CHECK` constraints, as the data model specifies them (for example `reconsiders = (what_changed IS NOT NULL)`, a reason required when `outcome = 'reject'`). | major | Defense in depth for rules the service already enforces. |
| SQL-SCHEMA-10 | No non-constant column defaults: identifiers are UUIDv7 and timestamps come from Go; no `DEFAULT now()`, `CURRENT_TIMESTAMP`, `gen_random_uuid()`, `uuidv7()` or any other function call. Constant defaults (`DEFAULT 'human'`, `DEFAULT 0`) are allowed. | major | IDs and times come from the injected generator and clock ([ADR-0008](../architecture/decisions/0008-uuidv7-generated-in-go.md), §7.6), so tests are deterministic. |
| SQL-SCHEMA-11 | `tasks.revision` is `bigint`; `latest_revision_no`, `accepted_revision_no`, `revision_no`, `seq` and `latest_seq` are `integer`, as the data model specifies. A column that stores one of these values in another table uses the same type. | minor | Matches §4.1, §4.4–§4.6 and the Go types (`int64` / `int`). |
| SQL-SCHEMA-12 | Constraints are enforced: never declare one `NOT ENFORCED`, and a constraint added `NOT VALID` is validated by a later migration. | major | An unenforced constraint looks like a guarantee and is not one. |
| SQL-SCHEMA-13 | No triggers, rules or stored functions. Row-level security policies are allowed: they are declarative expressions, like a `CHECK` ([ADR-0015](../architecture/decisions/0015-row-level-security-by-workspace.md)). Behavior lives in Go services and in declarative constraints and grants; a need for one requires a decision record. | major | Every query and rule stays visible in review next to the invariant it implements ([ADR-0012](../architecture/decisions/0012-sql-without-orm.md)). |
| SQL-SCHEMA-14 | No column stores a state the [independent-states table](../architecture/03-domain-model.md#38-independent-states) marks derived (revision status, validity). The only cached pointer is `decision_records.accepted_revision_no`, with its structural binding to an `accept` decision ([§4.4](../architecture/04-data-model.md#44-decision-module)). | major | A stored copy of a derived state can disagree with its source; the binding makes the one cache impossible without its decision ([§3.2](../architecture/03-domain-model.md#32-decision-records-and-revisions), [§3.4](../architecture/03-domain-model.md#34-validity-and-revalidation)). |
| SQL-SCHEMA-15 | Every tenant table enables row-level security (a new table in the migration that creates it; the existing ones in migrations 00007 to 00011), with exactly one policy `<table>_workspace` for `cohivela_app`: `USING` and `WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)`. The one exception is `workspaces`: `workspaces_read` (`SELECT`, any row) and `workspaces_insert` (`id` equals the setting). Transactions use the `postgres` helpers, which set the workspace first. | blocker | A forgotten filter returns nothing instead of another workspace's rows ([ADR-0015](../architecture/decisions/0015-row-level-security-by-workspace.md)); `TestIntegrationEveryTenantTableHasRowLevelSecurity` checks the catalog. |

Name patterns (SQL-SCHEMA-03). The unique and foreign key forms follow the examples in [§4.9](../architecture/04-data-model.md#49-mapping-database-errors).

| Object | Pattern | Example |
|---|---|---|
| Primary key | `<table>_pkey` | `tasks_pkey` |
| Unique | `<table>_<columns after workspace_id>`; the tenant target `UNIQUE (workspace_id, id)` is `<table>_workspace_id_id` | `principals_handle`, `decision_records_subject_key` |
| Foreign key | `<table>_<column or purpose>_fk` | `decision_records_owner_kind_fk` |
| Check | `<table>_<column or purpose>_check` | `principals_kind_check` |
| Index (incl. partial unique) | `<table>_<columns or purpose>_idx` | `revalidation_items_open_fingerprint_idx` |

Illustrative table (the [data model](../architecture/04-data-model.md#43-tenancy-module) and the migration are authoritative; columns elided):

```sql
-- +goose Up
CREATE TABLE principals (
  workspace_id  uuid        NOT NULL,
  id            uuid        NOT NULL,
  kind          text        NOT NULL,
  handle        text        NOT NULL,
  -- … display_name, disabled_at
  created_at    timestamptz NOT NULL,
  CONSTRAINT principals_pkey            PRIMARY KEY (id),
  CONSTRAINT principals_workspace_id_id UNIQUE (workspace_id, id),
  CONSTRAINT principals_handle          UNIQUE (workspace_id, handle),
  CONSTRAINT principals_id_kind         UNIQUE (workspace_id, id, kind),
  CONSTRAINT principals_kind_check      CHECK (kind IN ('human', 'agent', 'service')),
  -- … length checks on text columns
  CONSTRAINT principals_workspace_fk    FOREIGN KEY (workspace_id) REFERENCES workspaces (id)
);
GRANT SELECT, INSERT ON principals TO cohivela_app;
GRANT UPDATE (display_name, disabled_at) ON principals TO cohivela_app;
```

How to check: read every `CREATE TABLE` / `ALTER TABLE` in the diff against the matching section of `architecture/04-data-model.md`; every constraint and index line carries a name; search the diff for `AS ENUM`, `timestamp ` without `tz`, `DEFAULT now()`, `CURRENT_TIMESTAMP`, `gen_random_uuid`, `uuidv7(`, `NOT ENFORCED`, `CREATE TRIGGER`, `CREATE FUNCTION`, and `DEFAULT` followed by anything other than a literal; every free-text and hash column has its check, and a new text limit appears in §7.9 or the data model; no new column holds a revision status or validity state.

## KEY — Tenant keys and references

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-KEY-01 | Every tenant-owned table has `workspace_id uuid NOT NULL` as its first column. Only `workspaces` is exempt. | blocker | Invariant 6 ([ADR-0007](../architecture/decisions/0007-tenant-isolation-composite-keys.md)). |
| SQL-KEY-02 | A table whose data-model key is `id` (aggregate roots, `human_decisions`, `validation_observations`, `revalidation_items`) has `PRIMARY KEY (id)` (a `uuid` generated in Go). An aggregate root, and any table that a composite foreign key references by `id` (for example `validation_observations`, `revalidation_items`), also has `UNIQUE (workspace_id, id)` as that key's target. | blocker | A bare `id` can never link across workspaces (§4.1). |
| SQL-KEY-03 | A table whose data-model key is composite has exactly that primary key, starting with `workspace_id` and the parent key (for example `(workspace_id, decision_id, revision_no)`). Tables are classified by the key the data model lists, not by their role. | major | Order and uniqueness are part of the meaning; the key also makes duplicates impossible without application checks. |
| SQL-KEY-04 | Every foreign key between tenant tables includes `workspace_id` and references a primary key or unique constraint that includes it. | blocker | Cross-workspace links are rejected by the schema, even if code forgets a filter. |
| SQL-KEY-05 | A binding to exact content references `(workspace_id, decision_id, revision_no, content_hash)` of `decision_revisions` (or `(…, seq, content_hash)` of `dependency_versions`), as the data model specifies. | blocker | Invariant 4: a decision or validation can never point at content other than what was reviewed. |
| SQL-KEY-06 | A column that only a human may fill uses the structural humans-only key of [§4.3](../architecture/04-data-model.md#structural-humans-only): a constant `<role>_kind text NOT NULL DEFAULT 'human' CHECK (<role>_kind = 'human')` and a foreign key `(workspace_id, <col>, <role>_kind)` to `principals (workspace_id, id, kind)`. It is used exactly on the columns §4.3 lists. | blocker | Invariant 1, defense in depth: a bug or hand-written script still cannot attribute a human act to an agent. |
| SQL-KEY-07 | Foreign keys are `NOT DEFERRABLE` (the default) unless the data model documents the deferral; today only the accepted-pointer key on `decision_records` is `DEFERRABLE INITIALLY DEFERRED`. | major | A deferred key fails at `COMMIT`, outside any store, and reaches only the fallback error mapping ([§8.10](../architecture/08-system-design.md#810-lld-5--error-flow)). |
| SQL-KEY-08 | Foreign keys use the default `NO ACTION`; never `ON DELETE` / `ON UPDATE` `CASCADE`, `SET NULL` or `SET DEFAULT`. | major | Rows are never deleted and keys never change; a cascade would silently rewrite history. |
| SQL-KEY-09 | A column that refers to another row is a foreign key, unless the data model states why not (for example `task_subjects.subject_key`). Foreign keys to another module's tables are allowed. | major | References are checked by the database; a foreign key is a schema constraint, not a write to the other module's table ([§2.4](../architecture/02-modules.md#24-how-modules-communicate)). |
| SQL-KEY-10 | A row derived from other rows (for example `reproposal_matches`, `revalidation_items`) refers to its source by key and never copies the source's content (titles, summaries, rationales, reasons). | major | Invariant 9: permission rules apply to content at its source, and a copy would escape them ([§4.4](../architecture/04-data-model.md#44-decision-module)). |

How to check: for each new table, find `workspace_id` first, the PK/unique pair or natural PK, and that every `FOREIGN KEY (…)` begins with `workspace_id`; compare every humans-only column and every `DEFERRABLE` against §4.3 and §4.4; search the diff for `ON DELETE` and `ON UPDATE`; a table filled from other rows holds keys, not their text columns.

## QRY — Queries

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-QRY-01 | Values are passed only as parameters (`$1`, `$2`, …). SQL text is a constant; never built with `fmt.Sprintf`, `+` or `strings.Builder` from any value. | blocker | SQL injection; untrusted text is data ([§7.1](../architecture/07-cross-cutting.md#71-trust-model)). |
| SQL-QRY-02 | Every statement that reads or updates a tenant table (`SELECT`, `UPDATE`, `INSERT … SELECT`, subqueries, each joined table) filters by `workspace_id = $n` from the actor, joins between tenant tables join on `workspace_id` too, and every `INSERT` sets `workspace_id` from the actor. The only exceptions are the slug lookup of actor resolution (`tenancy.ResolveActor`, in `postgres.InUnscopedReadTx`, reading `workspaces` only), after which `principals` is filtered by that workspace's ID, and `workspace create`, which uses the workspace ID it just generated. | blocker | The first layer of isolation; row-level security is the second ([§7.2](../architecture/07-cross-cutting.md#72-tenant-isolation)), and a missing filter shows up as missing rows, not as another workspace's rows. |
| SQL-QRY-03 | Store and read functions take the workspace ID as their first argument after the transaction, with the same two exceptions as SQL-QRY-02 (the lookup by slug during actor resolution, and `workspace create` passing the ID it generated). | major | Makes the filter hard to forget (§7.2). |
| SQL-QRY-04 | A module's SQL touches only the tables it owns ([§2.2](../architecture/02-modules.md#22-domain-modules)), including read-only queries, joins and subqueries. Data of another module comes from its exported read functions. | major | Module boundaries; for example, `decision` must never read `validity` tables (invariant 3). |
| SQL-QRY-05 | Application SQL on module tables lives only in the owning module's `store.go` and `read.go` (`idempotency_keys`: `platform/idempotency`). Exempt: migration files, session or server queries in `platform/postgres` that read no table (for example `SHOW server_version`, `SELECT current_user`) or only the system catalogs (the role check of `postgres.CheckAppRole`), the read of `goose_db_version` in `platform/migrations` (`CheckCurrent`), and `_test.go` files within what [testing](testing.md) TEST-DB-08 and TEST-CONC-04 allow. | minor | Every query is found in one place per module ([§2.5](../architecture/02-modules.md#25-inside-a-module)). |
| SQL-QRY-06 | `SELECT` and `INSERT` name their columns explicitly; no `SELECT *`, no `INSERT` without a column list, no `RETURNING *`. | major | A new column must not silently change what a `Scan` receives. |
| SQL-QRY-07 | A query that can return more than one row has an `ORDER BY` that ends with a unique key (tie-breaker); `LIMIT` is never used without it. | major | Output, briefs and `--json` lists are deterministic and testable. |
| SQL-QRY-08 | Application SQL contains no `DELETE` and no `TRUNCATE`. | blocker | Invariant 2; the application role has no `DELETE` right ([§4.10](../architecture/04-data-model.md#410-database-roles-and-grants)). The planned M3 `idempotency_keys` cleanup ([§4.7](../architecture/04-data-model.md#47-platform-idempotency_keys)) needs a decision record that amends §4.10 first. |
| SQL-QRY-09 | Application SQL never calls `now()`, `CURRENT_TIMESTAMP`, `CURRENT_DATE`, `LOCALTIMESTAMP`, `transaction_timestamp()`, `statement_timestamp()`, `clock_timestamp()`, `random()`, `gen_random_uuid()`, `uuidv7()` or any other clock, random or ID function; times and IDs are parameters from the injected clock and generator. | major | Deterministic tests; one source of time ([§7.6](../architecture/07-cross-cutting.md#76-time-and-identifiers)). |
| SQL-QRY-10 | Application code runs no DDL (`CREATE`, `ALTER`, `DROP`, `GRANT`). Schema changes happen only in migrations. | blocker | The application never migrates; the application role has no DDL rights. |
| SQL-QRY-11 | Every `UPDATE … SET` (and any `ON CONFLICT DO UPDATE SET`) in application SQL sets only columns that [§4.8](../architecture/04-data-model.md#48-mutable-columns) lists as mutable for that table. A new mutable column is added to §4.8 and granted first (SQL-GRANT-02). | blocker | Invariant 2. Tests connect as `cohivela_app`, so an `UPDATE` of a column without a grant fails with `42501`; review still checks the intent. |

How to check: search the diff for `Sprintf`, string concatenation near SQL, `SELECT *`, `RETURNING *`, `DELETE`, `TRUNCATE`, `now()`, `CURRENT_`, `LOCALTIMESTAMP`, `_timestamp(`, `random(`, `gen_random_uuid`, `uuidv7(`; compare the `SET` list of every `UPDATE` and `DO UPDATE` with the table's row in §4.8; for each SQL statement, find `workspace_id = $` on every tenant table it reads or writes, confirm every table belongs to the module (ownership table in `architecture/02-modules.md` §2.2), and confirm multi-row queries end their `ORDER BY` with a unique key.

## TX — Transactions

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-TX-01 | In non-test code, transactions are opened only through `postgres.InTx`, `postgres.InReadTx` or `postgres.InSnapshotTx` (each takes the workspace and sets it first, for row-level security), or `postgres.InUnscopedReadTx` for `tenancy`'s slug lookup and nothing else, and only by a module's service; never `pool.Begin`, `BeginTx` or a `BEGIN` statement elsewhere. Exempt: the helper implementations in `platform/postgres`; the migration runner in `platform/migrations`, where goose opens one transaction per migration (SQL-MIG-05); and `_test.go` files, which may open a transaction directly on a test connection to force an interleaving ([testing](testing.md) TEST-CONC-04). | major | The helpers own isolation, retry on `40001` / `40P01`, and rollback ([§8.7](../architecture/08-system-design.md#87-lld-2--types-per-module)). |
| SQL-TX-02 | The isolation level follows the [transaction map](../architecture/08-system-design.md#89-lld-4--transaction-map): writes use `InTx` (`READ COMMITTED`); `brief`, `show` and `list` use `InReadTx` (`REPEATABLE READ, READ ONLY`); the revalidation scan lists records with `InReadTx`, then processes each record in its own `InSnapshotTx`; only resolving a workspace slug uses `InUnscopedReadTx` (`REPEATABLE READ, READ ONLY`, no workspace). `SERIALIZABLE` is not used without a decision record. | major | The conditional updates are correct under `READ COMMITTED`; multi-module reads need one snapshot ([ADR-0009](../architecture/decisions/0009-optimistic-concurrency-and-idempotency.md)). |
| SQL-TX-03 | The function passed to a helper makes no network, model, file or other external call and writes nothing outside the transaction (no stdout, files or external state). Logging the outcome happens after the helper returns. | blocker | The helpers re-run the whole function on retry; an outside effect would happen twice, and a transaction would be held across a slow call. |
| SQL-TX-04 | The function is safe to re-run: a variable captured from outside is either reset at the start of each attempt or assigned once at its end, never accumulated across attempts. | major | A retried attempt must not see results left by the failed one. |
| SQL-TX-05 | Transactions are short: one operation, with exactly the locks §8.9 lists for it; no user interaction, sleeps or loops over a whole workspace inside one transaction. | major | Long transactions hold row locks and old snapshots; the scan is one transaction per record for this reason. |
| SQL-TX-06 | Atomicity across modules is achieved by passing the transaction (`postgres.DBTX`) to the other module's exported function; never the pool. A function that receives a `DBTX` never begins, commits or rolls back. | major | One transaction, one owner ([§2.4](../architecture/02-modules.md#24-how-modules-communicate)). |
| SQL-TX-07 | A state change and the rows that record it (transition log rows, the idempotency `result_ref`) are written in the same transaction. | blocker | Either both exist or neither does; a state without its log row is lost history. |
| SQL-TX-08 | Every statement inside the function uses the `ctx` the service was called with; never `context.Background()` or `context.TODO()`. | major | Cancellation and deadlines from the adapter must reach the database. |

Example (SQL-TX-04). A read uses `InReadTx` (SQL-TX-02), which retries like the other helpers:

```go
// Bad: after a retry, items still holds rows appended by the failed attempt.
var items []Item
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    for _, id := range ids {
        it, err := s.store.item(ctx, tx, ws, id)
        if err != nil {
            return err
        }
        items = append(items, it)
    }
    return nil
})
```

```go
// Good: reset the captured variable at the start of each attempt.
var items []Item
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    items = items[:0]
    // … same loop …
    return nil
})
```

```go
// Good: build a local result and assign it once at the end.
var items []Item
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    got := make([]Item, 0, len(ids))
    // … same loop, appending to got …
    items = got
    return nil
})
```

How to check: search non-test files outside `platform/postgres` and `platform/migrations` in the diff for `Begin(`, `BeginTx(` and `BEGIN`, and all files for `context.Background`, `context.TODO`; for each `In*Tx` call, compare the helper with the operation's row in §8.9, read the function body for HTTP clients, model clients, file or stdout writes, and captured variables that are appended to without being reset.

## LOCK — Concurrency, locks and idempotency

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-LOCK-01 | A versioned row (`tasks`, `decision_records`) is changed only by a conditional `UPDATE … WHERE workspace_id = $ AND <key> = $ AND <revision column> = $expected`; when the change creates a new revision, the same statement advances the counter. | blocker | Invariant 7: no last-writer-wins; the update also takes the row lock that serializes writers ([§7.3](../architecture/07-cross-cutting.md#73-concurrency)). |
| SQL-LOCK-02 | When a conditional update affects zero rows (`CommandTag.RowsAffected() == 0`), the store re-reads the row in the same transaction to classify the cause: `not_found`, or `revision_conflict` carrying the current value. It never guesses. | major | The caller needs the current revision to retry correctly ([§4.9](../architecture/04-data-model.md#49-mapping-database-errors)). |
| SQL-LOCK-03 | Reads that a write depends on (rejected options, declared dependencies, latest versions) run after the lock is taken, in the same transaction. | blocker | Otherwise a concurrent writer can change the facts between the check and the write ([§5.2](../architecture/05-flows.md#52-propose-a-revision-agent)). |
| SQL-LOCK-04 | Explicit locks (`FOR UPDATE`, `FOR SHARE`, `LOCK TABLE`, advisory locks, `SKIP LOCKED`) are used only where the [transaction map](../architecture/08-system-design.md#89-lld-4--transaction-map) and the [flows](../architecture/05-flows.md) list them; any other needs a design change first. | major | Every lock is part of a reviewed concurrency argument ([§8.9](../architecture/08-system-design.md#89-lld-4--transaction-map)). |
| SQL-LOCK-05 | When one transaction locks several rows of a table, it locks them in a deterministic order (`ORDER BY` the key). | minor | Deadlocks are retried, but each retry costs a full attempt. |
| SQL-LOCK-06 | An operation that takes an idempotency key performs its effect (the conditional update and all inserts) inside the `effect` function passed to `idempotency.Do`, within its transaction ([§2.4](../architecture/02-modules.md#24-how-modules-communicate)); nothing writes the effect outside that callback, and nothing re-implements the claim. | blocker | Claim first, effect second, one transaction: concurrent duplicates return the original result ([§7.4](../architecture/07-cross-cutting.md#74-idempotency)). |
| SQL-LOCK-07 | Uniqueness is decided by a constraint or unique index (`INSERT … ON CONFLICT DO NOTHING`, or the mapped violation), never by a `SELECT` before the `INSERT`. | major | Check-then-insert races under `READ COMMITTED`. |
| SQL-LOCK-08 | Gap-free per-key numbers come from the locked parent row (`UPDATE … SET latest_seq = latest_seq + 1 … RETURNING latest_seq`, `latest_revision_no + 1`); never `SELECT max(…) + 1` or a PostgreSQL sequence. | major | The row lock serializes writers, so numbers have no gaps or duplicates and need no retry loop ([§4.5](../architecture/04-data-model.md#45-validity-module)). |

Example (SQL-LOCK-01, SQL-LOCK-02):

```sql
-- $1 workspace_id, $2 task id, $3 expected revision, $4 new state, $5 now
UPDATE tasks
SET state = $4, revision = revision + 1, updated_at = $5
WHERE workspace_id = $1 AND id = $2 AND revision = $3;

-- Zero rows: classify inside the same transaction.
-- No row → not_found; a row → revision_conflict with the current revision.
SELECT revision FROM tasks WHERE workspace_id = $1 AND id = $2;
```

How to check: every `UPDATE` of a versioned table has the expected-revision predicate and is followed by a `RowsAffected` check with a re-read; every `FOR SHARE` / `FOR UPDATE` / advisory lock appears in §8.9 or §5; for operations listed in §7.4, every write of the effect sits inside the `idempotency.Do` callback; search for `max(` and `nextval`. Each mechanism has a test with two committing connections (see [testing](testing.md)).

## ERR — Mapping database errors

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-ERR-01 | Violations of a named constraint (`23505`, `23503`, `23514`) are mapped to an `errs` kind by constraint name in the owning module's `store.go`, as [§4.9](../architecture/04-data-model.md#49-mapping-database-errors) specifies (for example `decision_records_subject_key` → `revision_conflict`, `principals_handle` → `conflict`, a humans-only key → `invalid`). | major | The same SQLSTATE means different things in different places. |
| SQL-ERR-02 | The fallback in `platform/postgres` (`23505` → `conflict`, `23503` / `23514` → `invalid`, connection errors → `unavailable`) handles only unnamed or unexpected cases. A known constraint reaching the fallback is a bug. The one accepted exception is the deferred accepted-pointer key, which fails at `COMMIT`. | major | Precise kinds and exit codes for every expected violation ([§8.10](../architecture/08-system-design.md#810-lld-5--error-flow)). |
| SQL-ERR-03 | Stores keep the cause when they wrap: the error chain still contains the `*pgconn.PgError` (`errs.E(…, err)` or `%w`). Stores do not catch or translate `40001` / `40P01`. | major | The transaction helpers find retryable errors with `errors.As`; a dropped cause disables retry ([§7.3](../architecture/07-cross-cutting.md#73-concurrency)). |
| SQL-ERR-04 | A constraint name used in Go is declared once as a constant in the store and matches the migration exactly; it is compared with `PgError.ConstraintName`, never by matching message text. | minor | Messages are not a contract; names are. |
| SQL-ERR-05 | A row that a workspace-filtered lookup does not find, including one that exists in another workspace, is reported as `not_found`, never `forbidden` (`errors.Is(err, pgx.ErrNoRows)` → `not_found`). | blocker | Existence must not leak across workspaces ([§7.2](../architecture/07-cross-cutting.md#72-tenant-isolation)). |
| SQL-ERR-06 | `PgError.Message`, `Detail`, `Where` and `InternalQuery` (and `err.Error()` of a database error, which includes `Message`) are never copied into `errs.Error.Detail`, user messages or logs; log the SQLSTATE and constraint name instead. `errs.Error.Detail` holds identifiers and conflicting values only. | major | PostgreSQL puts input and row values there (for example "invalid input syntax for type uuid: …", "Failing row contains …"); logs and errors never carry content ([§7.8](../architecture/07-cross-cutting.md#78-logging-and-observability)). |

How to check: for every new constraint in the diff, find its name in a `store.go` mapping (or a stated reason it cannot fire); check that wrapped database errors keep `err`; search for `.Detail`, `.Message`, `.Where`, `.InternalQuery`, `err.Error()` and `strings.Contains(err.Error()` near database errors; check that zero-row lookups map to `not_found`.

## GRANT — Roles and privileges

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-GRANT-01 | Each new table is granted to `cohivela_app` explicitly, per table: `SELECT, INSERT` only. No `GRANT ALL`, no `ALTER DEFAULT PRIVILEGES`. | major | Grants follow §4.8 exactly; a default privilege would silently grant rights on future tables. |
| SQL-GRANT-02 | `UPDATE` is granted only column by column, and only on the columns listed in [§4.8](../architecture/04-data-model.md#48-mutable-columns); never table-level `UPDATE`. A new mutable column updates §4.8 in the same pull request. | blocker | Invariant 2 enforced by grants; a table-level `UPDATE` also overrides any column-level revoke (§4.3). |
| SQL-GRANT-03 | No role used by the application is granted `DELETE`, `TRUNCATE`, `REFERENCES` or `TRIGGER`. | blocker | Rows are never deleted; schema rights stay with `cohivela_owner`. |
| SQL-GRANT-04 | Grants for a new table or column are in the same migration that creates it. | major | No window in which the table exists with the wrong rights (§4.11). |
| SQL-GRANT-05 | *Retired.* The `cohivela_agent` role is not created: agents reach the database only through `cohivela serve` ([ADR-0017](../architecture/decisions/0017-http-api-v1-and-api-clients.md)). | — | Kept so the ID is not reused. |
| SQL-GRANT-06 | Migrations never `CREATE ROLE`, `ALTER ROLE` or set passwords; they only grant to existing roles. | major | Roles are cluster-level objects created outside migrations; no credentials in the repository. |
| SQL-GRANT-07 | A migration that adds or changes a grant comes with the role negative tests [testing](testing.md) TEST-NEG-06 requires, in the same pull request. | major | A grant that is not tested is not known to work ([§4.10](../architecture/04-data-model.md#410-database-roles-and-grants)); TEST-NEG-06 owns the list of cases. |

How to check: search the migration for `GRANT`, `REVOKE`, `DEFAULT PRIVILEGES`, `ROLE`; every `GRANT UPDATE` names columns, and each column appears in §4.8; no `DELETE` or `ALL`; the pull request adds the cases TEST-NEG-06 requires.

## MIG — Migrations

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-MIG-01 | Migrations are goose SQL files embedded in `internal/platform/migrations`, named `NNNNN_<module>_<change>.sql` with the next five-digit number, for example `00002_decision_create_records.sql`; a migration on goose's own table names `migrations`. | minor | Ordered, greppable history (§4.11). |
| SQL-MIG-02 | One migration changes the tables of one owning module only. | minor | Ownership stays visible; a module's schema can be read from its own files. |
| SQL-MIG-03 | A migration merged to `develop` is never edited, renamed or deleted; mistakes are fixed by a new migration. | blocker | Databases that already applied it would silently differ from new ones. |
| SQL-MIG-04 | Migrations are forward-only in production. A `-- +goose Down` section is for development convenience only and is never relied on to undo a release. | minor | Down migrations of immutable data cannot restore what an up migration discarded. |
| SQL-MIG-05 | Each migration runs in one transaction (goose's default). A statement that cannot, such as `CREATE INDEX CONCURRENTLY`, goes in its own migration marked `-- +goose NO TRANSACTION`, containing only such statements. | major | A partly applied migration leaves the schema in a state no code was written for. |
| SQL-MIG-06 | Breaking changes use expand → migrate → contract across releases: add the new column or table, write both, backfill, switch reads, and drop the old one in a later release. A released binary's columns are never renamed or dropped in the same release. | major | The previous binary keeps working while the new schema is applied. |
| SQL-MIG-07 | Every constraint the migration adds (check, unique, foreign key, humans-only key) comes with the violating test [testing](testing.md) TEST-NEG-05 requires, in the same pull request. | major | A constraint that is not tested is not known to exist; TEST-NEG-05 owns what the test asserts. |
| SQL-MIG-08 | A migration that alters an existing immutable table, an existing key or foreign key, a grant on an existing table, or a humans-only key links an accepted decision record in the pull request. A migration that creates a table exactly as the data model already specifies needs none. | blocker | These implement invariants 1, 2 and 6 ([§4.11](../architecture/04-data-model.md#411-migrations)). |
| SQL-MIG-09 | The pull request updates `architecture/04-data-model.md` when it adds or changes a table, key, constraint or mutable column. | major | The data model is the reviewed contract; grants follow §4.8 exactly. |
| SQL-MIG-10 | Migrations are applied only by `cohivela migrate up` with the owner role (`COHIVELA_MIGRATE_DATABASE_URL`; for the test database, `COHIVELA_TEST_MIGRATE_DATABASE_URL`, run by `make test-db` before `go test`); the application never migrates on start. | major | Only the owner role has DDL rights ([§7.7](../architecture/07-cross-cutting.md#77-configuration)). |
| SQL-MIG-11 | Migrations contain no seed or fixture data, credentials or environment-specific names. | major | The same files run on every database; test data belongs to tests. |

How to check: list the migration files in the diff — new files only, correct next number, one module each; no existing migration modified (`git diff --name-status` shows only `A` for migration files); `NO TRANSACTION` files contain only non-transactional statements; each new constraint has the test TEST-NEG-05 requires; `architecture/04-data-model.md` changed in the same pull request when keys or columns changed.

## IDX — Indexes

| ID | Rule | Severity | Why |
|---|---|---|---|
| SQL-IDX-01 | A foreign key whose columns a query filters or joins on is served by an index (see SQL-IDX-02); no index is added only because a foreign key exists. | minor | A referencing-side index pays off for queries, or when a referenced row is deleted or its key changes; here rows are never deleted and keys never change (SQL-KEY-08). |
| SQL-IDX-02 | Every lookup path a query uses (`WHERE`, join and `ORDER BY` columns) is served by an index that starts with `workspace_id`. | minor | Tenant queries always filter by workspace first. |
| SQL-IDX-03 | Any other index has a comment in its migration naming the query it serves; indexes without a current query are not added. | minor | Every index costs write time and space. |
| SQL-IDX-04 | Partial and unique indexes are used only as the data model specifies them (for example the open-item fingerprint index on `revalidation_items`). | major | They carry correctness rules (deduplication), not only speed. |

How to check: for each new query, find an index whose leading columns match its filter and join columns (composite primary keys starting with `workspace_id` and the parent key often already do); run `EXPLAIN` for a new query against the local database when unsure; every extra index has a comment naming its query.
