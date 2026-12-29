# 2. Modules

The core is a **modular monolith**: one codebase and one process, split into modules with hard ownership rules. This page defines the modules, what each owns, and the only ways they may talk to each other.

## 2.1 Layers

```mermaid
flowchart TB
  subgraph L1["Entry points — cmd/"]
    main["cmd/cohivela<br/>signals, load config, exit"]
  end
  subgraph L2["Adapters — internal/adapter/*"]
    cli["cli"]
    mcp["mcp (1.0)"]
    http["httpapi (1.0)"]
    client["client (1.0)"]
    login["login (1.0)"]
  end
  subgraph L3["Composition root — internal/app"]
    app["app.New: builds services from config, pool, clock, ids"]
  end
  subgraph L4["Domain modules — internal/{module}"]
    tenancy["tenancy"]
    task["task"]
    decision["decision"]
    validity["validity"]
    brief["brief"]
  end
  subgraph L5["Platform — internal/platform/*"]
    postgres["postgres"]
    errs["errs"]
    ids["ids"]
    clock["clock"]
    hashing["hashing"]
    idem["idempotency"]
    migrations["migrations"]
  end

  main --> cli
  main --> mcp
  cli --> app
  cli --> http
  cli --> client
  cli --> login
  mcp --> client
  http --> app
  app --> L4
  L4 --> L5
```

| Layer | Knows about | Never knows about |
|---|---|---|
| **Entry point** (`cmd/cohivela`) | Process concerns: signals, environment, stdout/stderr, exit codes | SQL, domain rules |
| **Adapters** | Transport formats: flags, MCP tool schemas, HTTP JSON. Resolve handles to principal IDs through `tenancy`, build the module's input types, call the service, and translate a domain error to a transport error. `client` and `login` call no service: they are the client side of the HTTP API and of the OIDC provider ([§9.6](09-server-mode.md#96-clients)); both are built | SQL, business rules |
| **Composition root** (`internal/app`) | How to build every service and what each needs | Transport formats |
| **Domain modules** | Their own rules, their own tables, other modules' exported APIs | Transports, other modules' tables |
| **Platform** | Technical building blocks with no business meaning | Any domain module |

**Dependency rule:** imports point downward only. A platform package never imports a domain module. A domain module never imports an adapter. The architecture test of §2.7 checks the forbidden edges of [08 §8.6](08-system-design.md#86-lld-1--go-packages-and-imports); review checks the rest of this rule.

## 2.2 Domain modules

| Module | Owns (tables) | Responsibility | Exports | Milestone |
|---|---|---|---|---|
| `tenancy` | `workspaces`, `principals`, `identities`, `tokens`, `token_revocations`, `principal_disablements` | Workspaces, principals (human / agent / service), resolving an `Actor`, kind-based authority checks; server-mode credentials: identities, issued tokens, revocations, disabling principals, and authenticating a token or an identity to an `Actor` | `Service`, `Actor`, `Kind`, `RequireKind` | M1 |
| `task` | `tasks`, `task_transitions`, `task_subjects` | Native tasks, the task state machine, the subjects a task depends on | `Service`, `State`, `SubjectsOf(tx, …)`, `GetTx(tx, …)` | M1 |
| `decision` | `decision_records`, `decision_revisions`, `decision_alternatives`, `revision_references`, `human_decisions`, `reproposal_matches` | Decision records, immutable revisions with alternatives, exact-revision human decisions, re-proposal detection, reconsideration | `Service`, `Revision`, `Status`, read functions taking a transaction | M1 |
| `validity` | `dependencies`, `dependency_versions`, `decision_dependencies`, `validation_observations`, `validation_checks`, `revalidation_items`, `revalidation_item_transitions` | Declared dependencies, recorded versions, human validations, derived validity, the revalidation scan and routed items | `Service`, `State`, `Assess(tx, …)` | M1 |
| `brief` | none (read model) | Composes a task brief from `task`, `decision` and `validity` in one consistent snapshot | `Service`, `Brief` | M1 |
| `intake` | `import_batches` *(planned)* | Import Markdown ADR / spec decisions as candidate revisions labeled "human attestation (imported)" | `Service` | M2 |
| `search` | full-text indexes on owned modules' tables *(planned)* | Lexical search over decisions the reader may read | `Service` | M2 |

Later modules (`job`, `outbox`, `schedule`, `artifact`) are listed in the [overview](01-overview.md#16-runtime-shape) and are designed when their milestone starts. Identities and tokens for server mode belong to `tenancy` ([§9.3](09-server-mode.md#93-identities-and-credentials)).

### Why these boundaries

- **`decision` and `validity` are separate** because they change for different reasons. A decision changes when people change their minds; validity changes when the world (a contract, an API) changes. Keeping validity separate also keeps invariant 3 visible in code: knowledge status lives in one module, validity in another, and nothing can merge them by accident.
- **`brief` owns no tables** because a brief is a view. If it stored anything, it could disagree with its sources.
- **`task` does not know about decisions.** It stores subject keys as plain strings. This keeps tasks reusable for later workflows (support briefs, research tasks) without importing decision logic.

## 2.3 Platform packages

| Package | Purpose |
|---|---|
| `platform/postgres` | Open a pool, run a function in a transaction scoped to a workspace (`InTx`, `InReadTx`, `InSnapshotTx`; `InUnscopedReadTx` only to resolve a slug; see [system design §8.7](08-system-design.md#87-lld-2--types-per-module)), the `DBTX` interface, constraint-name helpers, and the **fallback** mapping of PostgreSQL error codes to `errs` (modules map their own named constraints first; see the [data model](04-data-model.md#49-mapping-database-errors)) |
| `platform/errs` | The domain error kinds (`Invalid`, `NotFound`, `Forbidden`, `RevisionConflict`, `IdempotencyConflict`, `Conflict`, `Unavailable`) and helpers to wrap and test them |
| `platform/ids` | `Generator` interface; UUIDv7 in production. Unit tests of pure code may use a deterministic sequence; database tests use real UUIDv7 because the shared test database is never truncated |
| `platform/clock` | `Clock` interface; UTC, truncated to microseconds; a fixed or stepping clock in tests |
| `platform/hashing` | Domain-tagged SHA-256 of canonical bytes ([cross-cutting](07-cross-cutting.md#75-content-hashing)) |
| `platform/idempotency` | The `idempotency_keys` table and `Do(ctx, tx, scope, requestHash, now, effect)` ([cross-cutting](07-cross-cutting.md#74-idempotency)) |
| `platform/migrations` | Embedded SQL migrations and the goose runner |
| `platform/config` | Reading and validating environment configuration; never logs values |
| `platform/text` | Free-text rules of [§7.9](07-cross-cutting.md#79-limits): UTF-8 without NUL, character and byte limits, shared rule names |

`platform/idempotency` owns a table even though it is a platform package. It has no business meaning (it stores hashes and result references only), and every module needs it inside its own transaction.

## 2.4 How modules communicate

There are exactly three allowed ways. Anything else is a design change.

### (a) Calling another module's exported service

A module may call another module's exported functions. It may **never** run SQL against another module's tables, even read-only. A foreign key from one module's table to another's is allowed: it is a schema constraint, not a write.

### (b) Joining the caller's transaction

When an operation must be atomic across modules, the calling service opens the transaction and passes it to the other module's exported function, which takes a `postgres.DBTX` as a parameter:

```go
// decision module, inside Decide: one transaction for the human decision,
// the record update and the idempotency row.
err := postgres.InTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    id, replayed, err := idempotency.DoID(ctx, tx, scope, reqHash, now, func() (uuid.UUID, error) {
        // ... decision's own SQL on its own tables; returns the new decision's ID ...
    })
    // ... use id / replayed / err ...
})
```

```go
// brief module: one read-only snapshot across three modules.
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    t, err := task.GetTx(ctx, tx, ws, taskID)
    // ...
    subjects, err := task.SubjectsOf(ctx, tx, ws, taskID)
    // ...
    view, err := decision.ViewBySubject(ctx, tx, ws, subject)
    // ...
    state, err := validity.Assess(ctx, tx, ws, view.Record.ID, view.Record.AcceptedRevisionNo)
    // ...
})
```

`InReadTx` runs at `REPEATABLE READ, READ ONLY`, so a brief never mixes rows from before and after a concurrent write.

### (c) Durable jobs and the outbox *(M3, planned)*

Work that must survive a crash, retry later or reach an external system is written as a row in the same transaction as the state change, then processed by the worker. Until M3, nothing in the core is asynchronous: the revalidation scan is an explicit command.

### What is not allowed

- In-memory event buses or callbacks between modules. They hide control flow and do not survive a crash.
- A module reading another module's tables "just for a report". Use or add an exported read function.
- Passing `*pgxpool.Pool` into another module's function. Pass the transaction.

## 2.5 Inside a module

One Go package per module, with files split by role:

```
internal/decision/
  decision.go       // types, constants, pure rules; no I/O
  rules.go          // state derivation, normalization, validation; no I/O
  service.go        // application service: actor checks, transactions, orchestration
  store.go          // SQL for this module's tables; unexported
  read.go           // exported read functions taking a DBTX, for other modules
  decision_test.go  // unit tests of pure rules
  service_test.go   // integration tests against PostgreSQL
```

**Rules inside a module:**

1. Pure rules (state machines, normalization, derivation) are plain functions over plain types. They take no `context.Context`, no clock and no database, so they are tested exhaustively with table tests.
2. The service is the only place that checks authority, opens transactions and calls the clock and the ID generator.
3. SQL lives in `store.go` and `read.go`, is parameterized and never built from untrusted strings.
4. Exported types are the module's contract. Unexported types can change freely.

**Why one package, not three per module** (`domain`, `app`, `store`): Go packages are the unit of encapsulation, and at this size three packages per module add import ceremony without stronger guarantees. Purity of the rules is guaranteed by their signatures and by review. Revisit when a module exceeds about 3,000 lines ([ADR-0004](decisions/0004-module-boundaries.md)).

## 2.6 The application service contract

Every state-changing service method follows the same shape, so every adapter can treat them alike:

```go
func (s *Service) Decide(ctx context.Context, actor tenancy.Actor, in DecideInput) (DecideResult, error)
```

- **`ctx` first.** Cancellation and deadlines flow from the adapter.
- **`actor` explicit.** The service never reads identity from the environment or the context; the adapter resolves it ([cross-cutting](07-cross-cutting.md#71-trust-model)).
- **Input struct** contains `ExpectedRevision` where the target is versioned and `IdempotencyKey` where the operation creates something.
- **Result** (a result struct or the updated aggregate, as listed in [08 §8.7](08-system-design.md#87-lld-2--types-per-module)) contains the new revision number where the target is versioned, so the caller can chain the next write.
- **Errors** wrap an `errs` kind with `%w`, so adapters map them with `errors.Is` without parsing strings.

Order of checks inside a mutation:

1. Validate input shape (`errs.Invalid`). No database access yet.
2. Check the actor's kind for the operation (`errs.Forbidden`).
3. Open the transaction and claim the idempotency key, when the operation takes one. The key's scope includes the actor's workspace, so a claim never touches another workspace.
4. Read and write the target through queries filtered by the actor's workspace: a target in another workspace is simply not found (`errs.NotFound`), so existence never leaks. The write is the conditional update (`errs.RevisionConflict` when zero rows match).
5. Commit. Log the identifier and the outcome, never the content.

## 2.7 Enforcing the boundaries

`internal/archtest` runs with `go test ./...`, needs no database, and fails on an import that [08 §8.6](08-system-design.md#86-lld-1--go-packages-and-imports) or GO-LAYOUT-05 to 09, 12 or 13 of the [Go conventions](../conventions/go.md#layout--packages-and-files) forbid ([TEST-ARCH-01 to 03](../conventions/testing.md#arch--architecture-tests)). The test sees only which package imports which: what a package does with an import is checked in review. [ADR-0020](decisions/0020-import-rules-for-test-files.md) (*Proposed*) says how the rules apply to test files and helpers.

| Rule | Enforcement |
|---|---|
| Imports point downward | `internal/archtest` parses the source files and fails on a forbidden edge of 08 §8.6. An upward import that §8.6 does not list, such as `app` importing an adapter, is left to code review |
| Platform never imports a domain module | Same test |
| Only `adapter/cli` imports `adapter/login`, so `mcp` can never read a stored login *(`login` is built, `mcp` is not)* | Same test, whose rules for `mcp` apply from its first file |
| A module does not query another module's tables | Code review, helped by the ownership table in §2.2. (Scanning SQL literals automatically is deferred until the module count makes review unreliable) |
| Only adapters import transport libraries (MCP SDK, `net/http`) | Same test |
| Only `app` constructs services; adapters use a domain module only as GO-LAYOUT-09 allows | Code review |
| Mutations use expected revisions and idempotency | Integration tests per operation, including concurrent ones |

## 2.8 Repository layout

```
cmd/cohivela/              entry point: main, run (signals, environment, streams)
internal/
  adapter/cli/             command parsing, output formatting and exit codes (M1)
  adapter/wire/            the versioned JSON documents adapters print, the request documents of the HTTP API (request.go) and the parsing both adapters share (parse.go: a hex hash, a token's lifetime; OnlyRevision: one revision of a record); imported by adapters only
  adapter/mcp/             MCP tools over stdio, a client of the API (1.0, designed)
  adapter/httpapi/         HTTP API and OIDC ID-token verification with go-oidc (1.0: every route of 09 §9.4, errors, limits, agent-token and ID-token authentication, step-up)
  adapter/httpapi/httpapitest/ test helper: a fake OIDC issuer (discovery document, JWKS, minted ID tokens, the endpoints of a login) and the table of ID tokens for the verifiers of adapter/httpapi and adapter/login
  adapter/client/          HTTP client of the API, for the CLI's remote mode and MCP; knows no login (1.0)
  adapter/login/           OIDC login, stored login and its renewal, for the CLI only (1.0: the login flow, the stored login, its renewal, the logout and step-up; `adapter/cli` calls them)
  app/                     composition root
  tenancy/ task/ decision/ validity/ brief/
  platform/
    postgres/ errs/ ids/ clock/ hashing/ idempotency/ migrations/ config/ text/
    postgres/postgrestest/ test helpers: database URLs, pools, schema and grant checks
    clock/clocktest/       stepping clock for tests
  tenancy/tenancytest/     test helper: fresh workspace and principals through the service
  archtest/                import rules of 08 §8.6 as a test
test/e2e/                  end-to-end scenario through cli.Run (test code only)
architecture/              this design
conventions/               coding, SQL, testing, documentation and review rules
deploy/dev/                local development database setup
```
