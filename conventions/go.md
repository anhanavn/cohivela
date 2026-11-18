# Go conventions

These rules apply to every Go file in the repository. They turn the [architecture](../architecture/README.md) into rules for package layout, naming, service APIs, errors, context, concurrency, time and IDs, logging, CLI output, security, comments, dependencies and formatting. Where a rule and the architecture disagree, the architecture wins and this file is fixed. Rule IDs, severities and how findings are reported are defined in the [conventions README](README.md). SQL text and migrations are covered by [sql.md](sql.md) (`SQL-`), tests by [testing.md](testing.md) (`TEST-`) and the review process by the `REV-` rules listed in the [conventions README](README.md#documents). When a rule here and a rule in another document cover the same defect, one of them owns it and the other only cites its ID with the same severity.

**What is enforced by tools today:** `make check` runs `gofmt -l` (`fmt-check`), `go vet ./...` and `go test ./...` with the test database URL cleared, so database tests skip and passing `make check` says nothing about persistence code. `make test-db` runs all tests with `-race` and `COHIVELA_REQUIRE_DB=1`. Both run locally, and the CI workflow (`.github/workflows/ci.yml`) runs both on pushes and pull requests. The architecture test `internal/archtest`, linters beyond `go vet` and a `go mod tidy` check are planned, not enforced yet. Until they exist, review checks every rule below.

**Terms:** a *domain module* is a package listed in [02 §2.2](../architecture/02-modules.md#22-domain-modules) (`tenancy`, `task`, `decision`, `validity`, `brief`, later `intake`, `search`). An *adapter* is a package under `internal/adapter/`. *Platform* is `internal/platform/*`. The *edge* is `cmd/cohivela` plus the adapters.

## LAYOUT — Packages and files

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-LAYOUT-01 | All Go code lives under `internal/`, except the entry point `cmd/cohivela` and the end-to-end tests in `test/e2e` (test code only), and follows the repository layout in [02 §2.8](../architecture/02-modules.md#28-repository-layout). There is no `pkg/`. | major | The public interfaces are the CLI, MCP and HTTP, not a Go library. The go command rejects imports of `internal/` packages from code outside this module. |
| GO-LAYOUT-02 | `cmd/cohivela` stays thin: signals, environment, stdout and stderr, exit codes, and dispatch to an adapter. It has no SQL and no domain rules. | major | Entry points know only about the process ([02 §2.1](../architecture/02-modules.md#21-layers)). |
| GO-LAYOUT-03 | A domain module is one package, `internal/<module>`, with files split by role: `<module>.go` and `rules.go` hold types and pure rules with no I/O; `service.go` holds the application service; `store.go` holds unexported SQL on the module's own tables; `read.go` holds exported read functions that take a `postgres.DBTX`. | minor | Each concern has exactly one place to look ([02 §2.5](../architecture/02-modules.md#25-inside-a-module), ADR-0004). |
| GO-LAYOUT-04 | SQL appears only where [sql.md](sql.md) SQL-QRY-05 allows it; that rule owns the file list and its exemptions. | minor | Every query is reviewed next to the owner of its tables; one rule keeps one severity and one exemption list. |
| GO-LAYOUT-05 | `platform/*` never imports a domain module, an adapter or `app`. | major | Platform has no business meaning ([08 §8.6](../architecture/08-system-design.md#86-lld-1--go-packages-and-imports)). |
| GO-LAYOUT-06 | A domain module never imports an adapter, `app` or `cmd`. | major | Rules must not depend on how they are called. |
| GO-LAYOUT-07 | Only adapters import transport libraries (`net/http`, the MCP SDK). | major | Transports are adapter concerns ([02 §2.7](../architecture/02-modules.md#27-enforcing-the-boundaries)). |
| GO-LAYOUT-08 | A domain module imports another domain module only along the allowed edges: `brief → task, decision, validity`, `validity → decision`, and any module `→ tenancy`. | major | `decision` never depends on `validity`, so validity cannot influence whether a decision is accepted (invariant 3). |
| GO-LAYOUT-09 | Adapters never import `platform/postgres` or `platform/idempotency`. They import domain modules only for input, result and error types, and for `tenancy` to resolve handles, parse tokens and read the internal reason of a failed authentication. Adapters never construct services; `internal/app` does, and so do the module's own tests. | major | Adapters reach the database only through services. |
| GO-LAYOUT-10 | Modules communicate only by calling each other's exported functions. Work that must be atomic or read one snapshot passes the caller's transaction as a `postgres.DBTX`. There are no in-memory event buses, callbacks between modules or shared repositories. A domain module never passes a `*pgxpool.Pool` to another domain module's function; it passes its transaction. A function that receives a `DBTX` never begins, commits or rolls back; the caller that opened the transaction owns it. | major | Control flow stays visible and every transaction has one owner ([02 §2.4](../architecture/02-modules.md#24-how-modules-communicate)). |
| GO-LAYOUT-11 | A new domain module, platform package or adapter is added to [02](../architecture/02-modules.md), and to [08 §8.6](../architecture/08-system-design.md#86-lld-1--go-packages-and-imports) when imports change, before any code. | major | Module boundaries and table ownership are design changes (CONTRIBUTING §8). |
| GO-LAYOUT-12 | Shared test helpers live in a `<package>test` subpackage, such as `internal/platform/postgres/postgrestest`, and only `_test.go` files import them. | minor | Code that exists only for tests, and the environment variables it reads, stays out of the binary. |

How to check: compare every changed `import` block against GO-LAYOUT-05 to 09. Check that new files in a module match a role from GO-LAYOUT-03. Search the diff for SQL keywords and check each hit against SQL-QRY-05. `internal/archtest` (planned, not enforced yet) will fail the build on a forbidden import.

## NAME — Naming

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-NAME-01 | Package names are short, lowercase, a single word and the same as the directory name. Never use `util`, `common`, `helpers`, `models`, `types` or `base`. | minor | A package name should say what the package provides. |
| GO-NAME-02 | Exported names do not repeat the package name: write `decision.Service` and `task.State`, not `decision.DecisionService`. | minor | Callers always read the name with its package qualifier. |
| GO-NAME-03 | Initialisms keep one case throughout the name: `ID`, `URL`, `JSON`, `SQL`, `HTTP`, `MCP`, `UUID`. Write `WorkspaceID`, `dbURL` and `envDatabaseURL`, never `Id` or `Url`. | minor | Go convention; the names stay consistent and easy to search. |
| GO-NAME-04 | Domain identifiers use the names in [08 §8.7](../architecture/08-system-design.md#87-lld-2--types-per-module) and the [glossary](../architecture/glossary.md), such as `SubjectKey`, `RevisionNo`, `ContentHash`, `ExpectedLatestRevision` and `IdempotencyKey`. Do not invent synonyms. | minor | Code, columns, JSON and documents share these names. A synonym hides that two things are the same. |
| GO-NAME-05 | Receivers are one or two letters, the same for every method of a type, and never `this` or `self` (`s *Service`). A type's methods use either all pointer receivers or all value receivers. | minor | Go code review guidance. |
| GO-NAME-06 | Sentinel error variables are named `ErrXxx` (`postgres.ErrInvalidConfig`). Error types are named `XxxError`, except `errs.Error`. | minor | Readers recognize errors at a glance. |
| GO-NAME-07 | An enumeration is a named string type. Its values are the snake_case spelling used in storage and JSON (`"in_progress"`). Its constants start with the type name (`task.StateInProgress`, `tenancy.KindHuman`), unless §8.7 names them otherwise (`errs.NotFound`). | minor | One spelling everywhere, and the constants group together in `go doc`. |
| GO-NAME-08 | Constants and variables use mixedCaps (`doctorTimeout`), never `ALL_CAPS`. File names are lowercase, with underscores between words (`service_test.go`). A file name never ends in a GOOS or GOARCH suffix (`_linux`, `_js`, `_arm64`, …) unless that build constraint is intended, and ends in `_test` only for test files. | minor | Go convention; those suffixes add an implicit build constraint, so the file silently drops out of other builds. |
| GO-NAME-09 | Field accessors have no `Get` prefix. Constructors are named `New` or `NewXxx`. Service operation names come from §8.7: `task.Service.Get` is an operation, not an accessor. | minor | Go convention, and the architecture names stay authoritative. |

How to check: read every new exported identifier in the diff against §8.7, the glossary and the rules above.

## API — Service and module contracts

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-API-01 | A state-changing service method has the shape `func (s *Service) Op(ctx context.Context, actor tenancy.Actor, in OpInput) (OpResult, error)`. The input and result type names in §8.7 are authoritative (for example `DecideInput` and `ProposeResult`). A method with no result returns only `error`, and a read method may take plain parameters (`Get(ctx, actor, id)`). The bootstrap `tenancy.CreateWorkspace`, `tenancy.ResolveActor`, `tenancy.AuthenticateToken` and `tenancy.AuthenticateIdentity` are the only methods without an actor: they produce one. | major | Every adapter can treat services the same way ([02 §2.6](../architecture/02-modules.md#26-the-application-service-contract)). |
| GO-API-02 | The actor is an explicit parameter resolved by the adapter. A service never reads identity from the environment, from flags or from `context.Context`. | blocker | Authority must come from one visible place ([07 §7.1](../architecture/07-cross-cutting.md#71-trust-model)). |
| GO-API-03 | Services refer to existing principals by ID, never by handle. The only exceptions are `tenancy`'s resolution methods (`ResolveActor`, `PrincipalByHandle`), which take a handle, and `AddPrincipal` and `CreateWorkspace`, which take the handle of the principal they create. Adapters resolve `--as`, `--owner` and `--assignee` through `tenancy` before they call any other service. | major | Services stay independent of the transport ([06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-API-04 | A write to a versioned target is conditional on the value the caller last saw, carried in the input field that [07 §7.3](../architecture/07-cross-cutting.md#73-concurrency) and §8.7 define: `task.Transition` carries `ExpectedRevision` (`tasks.revision`); `decision.Propose` carries `ExpectedLatestRevision` (`decision_records.latest_revision_no`); `decision.Decide` binds `RevisionNo` and `ContentHash` ([05 §5.3](../architecture/05-flows.md#53-accept-or-reject-a-revision-human)); `validity.Validate` binds `RevisionNo`, `ContentHash` and a `Seq` per checked dependency ([05 §5.5](../architecture/05-flows.md#55-validate-a-decision-human)). Dependency sequences (`dependency record`, serialized by a row lock) and revalidation items (closed by `WHERE state = 'open'`) follow 07 §7.3 and take no expected value. | blocker | Invariant 7: no last-writer-wins. |
| GO-API-05 | Every operation listed in [07 §7.4](../architecture/07-cross-cutting.md#74-idempotency) carries an `IdempotencyKey` and runs its effect through `idempotency.Do` inside the effect's own transaction. The request hash (tag `cohivela.request.<operation>.v1`) covers every input that affects the outcome, including expected revisions and defaults already resolved, except a default taken from the clock, which is hashed as omitted so that a retry matches ([07 §7.4](../architecture/07-cross-cutting.md#74-idempotency)). | blocker | Invariant 7: a retried request has the same effect once, and a reused key with a different request returns `idempotency_conflict`. |
| GO-API-06 | A mutation runs its checks in the order of [02 §2.6](../architecture/02-modules.md#26-the-application-service-contract). 1. Validate the input shape (`errs.Invalid`), without touching the database. 2. Call `tenancy.RequireKind` (`errs.Forbidden`). 3. Open the transaction and claim the idempotency key, when the operation takes one. 4. Read and write the target only through queries filtered by the actor's workspace, so a target in another workspace yields `errs.NotFound` and no effect; the write is the conditional update (`errs.RevisionConflict` when zero rows match). 5. Commit. 6. Log identifiers and the outcome. | major | Errors are predictable, and the response never reveals whether something exists in another workspace ([02 §2.6](../architecture/02-modules.md#26-the-application-service-contract)). |
| GO-API-07 | The result of a write to a versioned target carries the new revision number. | major | The caller can make the next write without reading again. |
| GO-API-08 | Pure rules (state machines, normalization, derivation, building the struct to hash) are plain functions over plain types. They take no `context.Context`, clock, ID generator or database. | major | They can be tested exhaustively with table tests, and their signatures prove they are pure (ADR-0004). |
| GO-API-09 | Only the service checks authority, opens transactions, and calls the clock and the ID generator. `store.go` and `read.go` receive IDs and times as arguments. | major | [02 §2.5](../architecture/02-modules.md#25-inside-a-module), rule 2. |
| GO-API-10 | Store and read functions take `(ctx, tx, workspaceID, …)`: the transaction comes right after `ctx`, then the workspace. The only exceptions are the two of SQL-QRY-02: the lookup of a workspace by slug during actor resolution (`tenancy.ResolveActor`), which runs before a workspace ID is known, and `workspace create`, which passes the workspace ID it just generated. Exported read functions for other modules live in `read.go`. This rule owns the argument order; SQL-QRY-03 cites it. | major | A workspace filter is harder to forget when the workspace is always the first argument ([07 §7.2](../architecture/07-cross-cutting.md#72-tenant-isolation)). |
| GO-API-11 | Optional IDs, instants and numbers are pointers (`*uuid.UUID`, `*time.Time`, `*int`), as in §8.7. Optional free text may use `""` for absent only when an empty value is invalid when present (the column is NULL when absent and checked non-empty, such as `Reason` and `WhatChanged`). A zero number, `false` or a zero `time.Time` never stands for absent unless the architecture gives it that meaning (`ExpectedLatestRevision = 0`). The empty string is never a valid enumeration value. | major | Invariant 5: missing data is explicit. |
| GO-API-12 | A module's exported identifiers are its contract with other modules and adapters. Export only what another package needs, and treat a change to an exported signature as an interface change. | minor | Unexported code can change freely; exported code has callers ([02 §2.5](../architecture/02-modules.md#25-inside-a-module), rule 4). |
| GO-API-13 | Exported service and read signatures expose no `pgx` types except the transaction parameter (`postgres.DBTX`, `pgx.Tx`) and the pool in constructors. A `*pgconn.PgError` may stay in an error chain as the cause ([08 §8.7](../architecture/08-system-design.md#87-lld-2--types-per-module), GO-ERR-04), but adapters never inspect it: they map only `errs` kinds. | major | Adapters never know SQL ([02 §2.1](../architecture/02-modules.md#21-layers)). |
| GO-API-14 | A service gets its dependencies (pool, clock, ID generator, configuration, logger) through a constructor that only `internal/app` and the module's own tests call. A service keeps no per-request state in its fields. | major | One service value serves every call, so a per-request field would be a data race. |
| GO-API-15 | Interfaces are small. The shared ones are the platform contracts in §8.7 (`postgres.DBTX`, `clock.Clock`, `ids.Generator`). Add another interface only when there is a second implementation or a test seam. | minor | An interface with a single implementation adds indirection and gives no flexibility in return. |
| GO-API-16 | No code computes or changes one independent state of [03 §3.8](../architecture/03-domain-model.md#38-independent-states) (revision status, record lifecycle, validity, revalidation item state, task state) from the value of another. For example, a task transition never reads or writes decision or validity state, and validity never decides whether a revision is accepted. Each state uses only the inputs its section of 03 defines (validity and revalidation items read the record's accepted revision and its validations, [03 §3.4](../architecture/03-domain-model.md#34-validity-and-revalidation)). | blocker | Invariant 3: "No code path computes one dimension from another" (03 §3.8). A brief shows the states side by side; it never merges them. |

```go
// The application service contract (02 §2.6).
func (s *Service) Decide(ctx context.Context, actor tenancy.Actor, in DecideInput) (DecideResult, error)

// A read function another module calls inside its own transaction (08 §8.7).
func ViewBySubject(ctx context.Context, tx postgres.DBTX, workspaceID uuid.UUID, subject string) (View, error)
```

How to check: compare each new or changed exported signature with §2.6 and §8.7. For each mutation, follow the check order of GO-API-06 and find the condition GO-API-04 names for its target and the `idempotency.Do` call. Confirm that no zero value stands for "absent" except where GO-API-11 allows it. For GO-API-16, check that code which sets or derives one state of 03 §3.8 reads no other state of that table beyond the inputs 03 defines for it.

## ERR — Errors

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-ERR-01 | Wrap a returned error with context and `%w`, for example `fmt.Errorf("query server version: %w", err)`. Drop a cause only when it may contain a secret. In that case, wrap a sentinel instead and explain why in a comment, as `postgres.Open` does. | major | The chain stays inspectable with `errors.Is` and `errors.As`, and secrets stay out ([07 §7.7](../architecture/07-cross-cutting.md#77-configuration)). |
| GO-ERR-02 | Every error a service returns wraps exactly one `errs` kind, built with `errs.E(kind, op, detail, cause)`. | major | Adapters map kinds to exit codes, HTTP statuses and MCP results ([06 §6.4](../architecture/06-interfaces.md#64-error-model)). |
| GO-ERR-03 | Inspect errors with `errors.Is`, `errors.As`, `errors.AsType` or `errs.KindOf`. Never compare `err.Error()` text, never use `strings.Contains` on a message, and never use `==` against a sentinel. | major | Messages are not a contract, and `==` fails on wrapped errors. |
| GO-ERR-04 | Keep the cause. Pass the original error as the cause of `errs.E`, or wrap it with `%w`. Never format it into a new error with `%v`, `%s` or `err.Error()`. | major | `InTx` finds SQLSTATE `40001` and `40P01` with `errors.As` on `*pgconn.PgError`. A flattened cause turns a retryable conflict into a failure ([07 §7.3](../architecture/07-cross-cutting.md#73-concurrency)). |
| GO-ERR-05 | A target in another workspace is reported as `errs.NotFound`, never as `errs.Forbidden`, at every layer. This rule owns the kind; SQL-ERR-05 cites it for the store's `pgx.ErrNoRows` mapping. | blocker | Existence must not leak across workspaces ([07 §7.2](../architecture/07-cross-cutting.md#72-tenant-isolation)). |
| GO-ERR-06 | Error messages and `errs.Error.Detail` contain only identifiers and conflicting values (`latest_revision=4`). They never contain content (titles, context, rationales, reasons, references), secrets, connection strings, SQL arguments, or text from a `*pgconn.PgError`: its `Message`, `Detail`, `Hint`, `Where` and `InternalQuery` fields, or its `Error()` text, which includes `Message`. These can echo input values or query text (SQLSTATE `22P02` quotes the rejected value in `Message`). Subject, option and dependency keys count as content per GO-LOG-03 until [07 §7.10](../architecture/07-cross-cutting.md#710-known-limits-to-close-later) decides; use record IDs in `Detail`. The edge prints the kind, `Op` and `Detail` of the `errs.Error`, never the text of its cause chain. This rule owns the ban for errors (GO-LOG-02 for logs); SQL-ERR-06 cites both. | blocker | Errors reach stderr, logs, JSON output and MCP results (invariant 9, [06 §6.4](../architecture/06-interfaces.md#64-error-model)). |
| GO-ERR-07 | A store maps PostgreSQL errors as SQL-ERR-01 and SQL-ERR-02 define; those rules own constraint-name mapping and its one accepted fallback case. | major | One owner for the mapping, so the exception for the deferred accepted-pointer key is stated once. |
| GO-ERR-08 | A conditional update that matches zero rows is classified as SQL-LOCK-02 defines (re-read in the same transaction, then `errs.NotFound` or `errs.RevisionConflict` with the current value). | major | The caller needs the real reason and the current value to retry ([04 §4.9](../architecture/04-data-model.md#49-mapping-database-errors)); SQL-LOCK-02 owns the rule. |
| GO-ERR-09 | Do not `panic` for an expected failure such as bad input, a missing row, a conflict or an unavailable database. `panic` is allowed only for a programmer error that cannot depend on input, such as `regexp.MustCompile` on a constant pattern at package initialization. Domain code never calls `recover`. | major | An expected failure needs an error kind and an exit code, not a crash. |
| GO-ERR-10 | Handle an error once: either return it, wrapped, or log it and deal with it, never both. The edge (CLI, MCP) reports it. | minor | Logging an error and also returning it produces duplicate, noisy log lines. |
| GO-ERR-11 | Never discard an error silently. An ignored error (`_ =`, or a call whose error is unchecked) is allowed only for best-effort cleanup, such as closing after a failure, a deferred `tx.Rollback` or a test cleanup. | major | A lost error is lost data or a hidden failure. |
| GO-ERR-12 | Error strings are lowercase, have no trailing punctuation and name the action that failed (`connect: …`), with no "failed to" and no "error:". `errs.Error.Op` has the form `"<package>.<Method>"` (`"decision.Decide"`). | minor | Wrapped messages read as one chain, such as `decision.Decide: insert revision: …`. |

```go
// Good: the cause stays in the chain, so InTx can still find a 40001 and retry.
return errs.E(errs.Unavailable, "decision.Decide", nil, err)

// Bad: %v flattens the cause; errors.As and the retry stop working.
return errs.E(errs.Unavailable, "decision.Decide", nil, fmt.Errorf("insert: %v", err))
```

How to check: search the diff for `%v` or `%s` with an error, `err.Error()`, `strings.Contains(err`, `panic(`, `recover(` and `_ =`. For each new `errs.E`, check the kind against [06 §6.4](../architecture/06-interfaces.md#64-error-model) and [05 §5.8](../architecture/05-flows.md#58-failure-behavior-summary), and check that every `Detail` value is an identifier or a conflicting value, not a key or text from a `*pgconn.PgError`. For each store, check its mapping against SQL-ERR-01, SQL-ERR-02 and SQL-LOCK-02.

## CTX — Context

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-CTX-01 | A function that does I/O or blocks, or calls one that does, takes `ctx context.Context` as its first parameter. | major | Cancellation and deadlines flow from the edge ([02 §2.6](../architecture/02-modules.md#26-the-application-service-contract)). |
| GO-CTX-02 | Never store a `context.Context` in a struct field. Pass it to each call. | major | A stored context outlives the request it belonged to. |
| GO-CTX-03 | Never pass the transaction, the actor or any required input through context values. They are explicit parameters. | major | ADR-0004 rejects a transaction carried implicitly in a context, and 02 §2.6 makes the actor explicit. |
| GO-CTX-04 | `context.Background()` and `context.TODO()` appear only in `main` and in tests. Every other context derives from the caller's `ctx`. | major | The signal cancellation set up in `main` must reach every query. |
| GO-CTX-05 | Deadlines are set at the edge with `context.WithTimeout`, a named `time.Duration` constant and `defer cancel()`. Services and stores add no deadlines of their own unless the architecture specifies one. | minor | Each operation has one deadline, set by the caller that knows the budget (see `doctorTimeout`). |
| GO-CTX-06 | Long loops and blocking waits honor cancellation. Check `ctx.Err()` between iterations, for example per record in the revalidation scan, and include `<-ctx.Done()` in every blocking `select`. | major | Ctrl-C and timeouts must stop work promptly. |

How to check: review the signatures of new I/O functions. Search the diff for `context.Background`, `context.TODO`, `context.WithValue` and struct fields of type `context.Context`. `go vet` (`lostcancel`) reports a cancel function that is never called.

## CONC — Concurrency

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-CONC-01 | Domain modules, services and stores start no goroutines. The M1 core is synchronous, and asynchronous work arrives as durable jobs (M3). A goroutine anywhere else needs a comment that explains why. | major | In-process asynchronous work does not survive a crash ([02 §2.4](../architecture/02-modules.md#24-how-modules-communicate)). |
| GO-CONC-02 | Every goroutine has an owner that waits for it to exit (`sync.WaitGroup`, including `WaitGroup.Go`) and stops it through `ctx`. No fire-and-forget goroutines. | major | A goroutine without an owner leaks, or writes after its caller has returned. |
| GO-CONC-03 | No mutable package-level state. Package variables are limited to sentinel errors and values that are never written after initialization. The pool, clock, ID generator and configuration are passed in. | major | Global state couples tests together and causes data races. |
| GO-CONC-04 | Correctness across processes never relies on in-process locks. Concurrent writes are serialized by the database mechanisms in [07 §7.3](../architecture/07-cross-cutting.md#73-concurrency): conditional updates, unique constraints and row locks. | blocker | Several processes share one database, and a `sync.Mutex` protects nothing between them (invariant 7). |
| GO-CONC-05 | A function passed to `InTx`, `InReadTx`, `InSnapshotTx` or `InUnscopedReadTx` is safe to run again: it makes no network calls, makes no writes outside the transaction and accumulates nothing into outer variables. Assign results; do not append to them. | major | The helpers retry the whole function on `40001` and `40P01` ([07 §7.3](../architecture/07-cross-cutting.md#73-concurrency)). |
| GO-CONC-06 | One goroutine at a time uses a given `pgx.Tx` or `pgx.Conn`. Only the `*pgxpool.Pool` is shared. | major | pgx documents `Conn` as not safe for concurrent use. |
| GO-CONC-07 | Code is race-free under `go test -race`. `make test-db` runs every test with it. | major | A data race is undefined behavior. |

```go
// Bad: a retried fn appends the same rows twice.
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    items = append(items, found...)
    return nil
})

// Good: build the result inside fn and assign it, so each attempt starts clean.
err := postgres.InReadTx(ctx, s.pool, actor.WorkspaceID, func(tx pgx.Tx) error {
    got, err := listOpenItems(ctx, tx, ws)
    if err != nil {
        return err
    }
    items = got
    return nil
})
```

How to check: search the diff for `go ` statements, `sync.Mutex` and package-level `var`. Read every closure passed to a transaction helper for writes to outer variables and for calls that leave the process. Confirm that the `make test-db` output in the pull request shows `-race`.

## TIME — Time and identifiers

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-TIME-01 | Services get the current time from an injected `clock.Clock` and new IDs from an injected `ids.Generator`. `time.Now()`, `uuid.New()` and `uuid.NewV7()` appear only in `platform/clock`, `platform/ids` and tests, and in tests only within TEST-GEN-08 (wall clock) and TEST-DB-07 (IDs). `time.Since` is allowed only to measure a duration for a log line. | major | Tests control the time and IDs the code sees and can assert them ([07 §7.6](../architecture/07-cross-cutting.md#76-time-and-identifiers), ADR-0008). |
| GO-TIME-02 | Instants are `time.Time` in UTC, truncated to microseconds. A time that comes from input (such as `observed_at`) is normalized with `.UTC().Truncate(time.Microsecond)` before it is validated, hashed, compared or stored. A `timestamptz` scanned from PostgreSQL is already UTC, because `postgres.Open` registers the codec with `ScanLocation` UTC; every connection that reaches a server must therefore come from `postgres.Open` (a pool from `pgxpool.New` or `pgx.Connect` scans in `time.Local`). The codec covers `timestamptz` columns only; a `timestamptz[]` column would need its own registration. | major | Truncation matches `timestamptz` precision, so a stored instant is `Equal` to the one that was hashed ([04 §4.1](../architecture/04-data-model.md#41-conventions)); converting to UTC keeps its JSON encoding, and therefore its hash, the same after a round trip. |
| GO-TIME-03 | `observed_at` (when something was true in the world, supplied by the caller) and `recorded_at` (when Cohivela learned it, always taken from the clock) are separate fields. An omitted `observed_at` is hashed as omitted ([07 §7.4](../architecture/07-cross-cutting.md#74-idempotency)); the service resolves the default from the clock once, after hashing, and stores and returns that value. | major | Provenance (invariant 2) and stable idempotency hashes ([07 §7.4](../architecture/07-cross-cutting.md#74-idempotency)). |
| GO-TIME-04 | Compare instants with `Equal`, `Before` and `After`, never with `==`. | major | `==` also compares the location and the monotonic clock reading. |
| GO-TIME-05 | Durations are `time.Duration` values with named constants (`doctorTimeout = 5 * time.Second`), never bare integers in an implied unit. | minor | The unit is part of the type. |
| GO-TIME-06 | A schedule shown to users (from M3) stores an IANA zone name and loads it with `time.LoadLocation`, never a fixed offset. | major | A fixed offset gives the wrong local time once daylight saving time changes. |

```go
observedAt := in.ObservedAt.UTC().Truncate(time.Microsecond) // before validating, hashing or storing
```

How to check: search the diff for `time.Now`, `time.Since`, `uuid.New` and `uuid.NewV7`, and for `==` between `time.Time` values. Follow every time taken from input through the UTC and truncation step, and check that every pool or connection that reaches a server is built by `postgres.Open`.

## LOG — Logging

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-LOG-01 | Logs use `log/slog` with the JSON handler on the `stderr` writer given to `run` (`slog.NewJSONHandler(stderr, …)`), never on `os.Stderr` directly (GO-CLI-05). The level comes from `COHIVELA_LOG_LEVEL` (`debug`, `info` by default, `warn`, `error`). Never use `log`, `fmt.Print*` or a third-party logger for logging. | major | stdout is reserved for command output and, from M2, the MCP protocol ([07 §7.8](../architecture/07-cross-cutting.md#78-logging-and-observability)). |
| GO-LOG-02 | Logs never contain content (titles, context, rationales, reasons, what changed, references), secrets, tokens, connection strings, SQL arguments or any text field of a `*pgconn.PgError` (`Message`, `Detail`, `Hint`, `Where`, `InternalQuery`, or its `Error()` text), at any level including `debug`. Log the error kind, SQLSTATE and constraint name instead. This rule owns the ban for logs (GO-ERR-06 for errors). | blocker | Logs are copied and kept outside the permission model (invariant 9). |
| GO-LOG-03 | Treat subject, option and dependency keys as content and do not log them; log the record's UUID instead. This holds until [07 §7.10](../architecture/07-cross-cutting.md#710-known-limits-to-close-later) decides how keys are classified. | major | A key can contain a sensitive name, and the architecture leaves its classification open. |
| GO-LOG-04 | A log line carries identifiers and classes only: operation, workspace and record IDs, actor ID and kind, outcome, error kind, duration. Every line of one operation shares one ID attribute: `request_id` for an HTTP request (the value of `X-Request-Id`). A fixed-vocabulary word such as `failure_reason` is a class, not content. | minor | Lines can be correlated without exposing any content. |
| GO-LOG-05 | Log with a constant message and attributes (`slog.String`, `slog.Int64`, `slog.Duration` or key-value pairs), with snake_case keys. Never format values into the message. | minor | Keys stay searchable, and `go vet` (`slog`) catches key-value pairs that do not match. |
| GO-LOG-06 | Only the command that runs a long-lived process configures the logger, once per `run`: today `serve` in `adapter/cli` builds one `*slog.Logger` on the `stderr` writer it is given and passes it to `adapter/httpapi` through its constructor. No other package creates its own handler, calls `slog.SetDefault`, or logs through the default logger (`slog.Info`, `slog.Default()`). | minor | Every process has one output format and one level, with no global logger state (GO-CONC-03), so tests that call `run` in parallel capture their own logs. |

How to check: search the diff for `slog.`, `log.`, `fmt.Print`, `os.Stdout` and `os.Stderr`; a `slog.Info`, `slog.SetDefault` or `slog.New…Handler` outside the entry point is a finding. For each logged attribute, confirm that it is an identifier, a class, a count or a duration.

## CLI — Command-line interface

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-CLI-01 | stdout carries only the command's result: text, or exactly one JSON document with `--json`. Diagnostics, progress and logs go to stderr. In `cohivela mcp`, stdout carries only the protocol. A key the CLI generates for an omitted `--idempotency-key` ([06 §6.1](../architecture/06-interfaces.md#61-cli)) is printed without breaking this rule: as part of the result (a field of the JSON document), or on stderr. 06 §6.1 does not yet say which, and must say so before the first command that generates a key. | major | Scripts and the MCP client parse stdout ([06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-CLI-02 | The exit code comes from the error kind through a single mapping. 0 is success. 1 is a runtime failure (`unavailable` or an unexpected error). 2 is a usage or configuration error, including `invalid`. 3 is a conflict (`revision_conflict`, `idempotency_conflict`, `conflict`). 4 is `forbidden`. 5 is `not_found`. 6 is `unauthenticated` (server mode, [ADR-0016](../architecture/decisions/0016-unauthenticated-error-kind.md)). Codes are named constants. A released code never changes meaning, and a new code needs an architecture change. | major | Exit codes are a public contract ([06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-CLI-03 | An error prints as `cohivela: <code>: <message>` on stderr, where `<code>` is the error kind ([06 §6.4](../architecture/06-interfaces.md#64-error-model)), `usage` for a usage error that has no kind, or `internal` for an unexpected error that has no kind (exit 1). With `--json`, it is also written to stdout as `{"schema": "cohivela.error.v1", "error": {"code": "...", "message": "...", "details": {...}}}`. For an error that carries an `errs.Error`, the code is its kind and the message and details come from its `Op` and `Detail`, never from the text of its cause chain (GO-ERR-06). | major | Scripts get a single parse path ([06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-CLI-04 | `--json` output comes from a dedicated output struct with explicit snake_case `json` tags and a `"schema": "cohivela.<thing>.v1"` field. Domain types are never marshaled directly. Adding a field is compatible. Renaming or removing a field, or changing what it means, needs a new schema version and a `CHANGELOG.md` entry. Text output is not a contract. | major | Refactoring a domain type must not change the public JSON ([06 §6.5](../architecture/06-interfaces.md#65-compatibility)). |
| GO-CLI-05 | The CLI is driven through `run(ctx, args, getenv, stdout, stderr) int` and writes only to the writers it is given. Only `main` touches `os.Args`, `os.Getenv`, `os.Stdout` and `os.Stderr`. Test code and `<package>test` helpers may read the test variables of [07 §7.7](../architecture/07-cross-cutting.md#77-configuration) with `os.Getenv`. | minor | CLI tests drive `run`, and end-to-end tests drive `cli.Run`, directly ([07 §7.11](../architecture/07-cross-cutting.md#711-testing-strategy)). |
| GO-CLI-06 | Only `main` calls `os.Exit`, and only after `run` has returned, so deferred cleanup such as `pool.Close()` has already run. | major | `os.Exit` skips deferred calls ([08 §8.8](../architecture/08-system-design.md#88-lld-3--request-lifecycle)). |
| GO-CLI-07 | Configuration comes from `COHIVELA_*` environment variables listed in [07 §7.7](../architecture/07-cross-cutting.md#77-configuration). They are read once at start-up by `platform/config`, and the settings the invoked command uses (the "Used by" column of 07 §7.7) are validated before that command does any work: by `platform/config`, and for `serve` by `httpapi.ParseSettings`. A missing or malformed required setting exits with code 2 and does not echo the value. | major | Fail fast, and never print a value that may contain a credential. |
| GO-CLI-08 | Command names, flags, environment variables and output follow [06 §6.1](../architecture/06-interfaces.md#61-cli) and [07 §7.7](../architecture/07-cross-cutting.md#77-configuration). Adding or changing one updates those pages in the same pull request and follows CONTRIBUTING §8. | major | These are public interfaces. |

How to check: in the tests or in the pull request evidence, run the command once successfully and once with a failure, both with `--json`. stdout must parse as a single JSON document with a `schema` field, plus `error` on failure. stderr must carry the diagnostic. The exit code must match the error kind. Then search the diff for `os.Exit`, `os.Stdout`, `os.Stderr` and `os.Getenv` outside `main` (test code may read only the test variables).

## SEC — Security

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-SEC-01 | Secrets (connection URLs, passwords, tokens) never appear in output, logs, error messages, panics or test failure messages. When a library error may echo a secret, replace it with a message that wraps a sentinel, as `postgres.Open` does. | blocker | Credentials leak through diagnostics ([07 §7.7](../architecture/07-cross-cutting.md#77-configuration)). |
| GO-SEC-02 | Untrusted input is data. This covers revision text, references, imported Markdown, and anything an agent or a tool call sends. It is stored and shown, but never interpreted as instructions, permissions or approvals, never executed, and never concatenated into SQL. | blocker | Invariant 1 ([07 §7.1](../architecture/07-cross-cutting.md#71-trust-model)). |
| GO-SEC-03 | Only code decides authority, from the resolved actor (`tenancy.RequireKind` and the state rules). Input text, tool descriptions and flags other than the actor never decide it. | blocker | Invariant 1: model output may propose but never grants rights. |
| GO-SEC-04 | The core opens no network connection except to PostgreSQL. It never fetches references or URLs and calls no model (ADR-0013). It sends no telemetry unless an operator explicitly enables it, and never includes content ([07 §7.8](../architecture/07-cross-cutting.md#78-logging-and-observability); no such feature exists yet). Any other outbound connection needs a decision record. | blocker | [07 §7.1](../architecture/07-cross-cutting.md#71-trust-model), [07 §7.8](../architecture/07-cross-cutting.md#78-logging-and-observability), ADR-0013. |
| GO-SEC-05 | The service validates input before it hashes or stores anything. Text must be valid UTF-8 (`utf8.ValidString`) and contain no NUL. Short fields are limited in characters (`utf8.RuneCountInString`), long text in bytes (`len`), and lists by count, all as given in [07 §7.9](../architecture/07-cross-cutting.md#79-limits). A violation returns `errs.Invalid`. | major | Limits hold before the database has to reject anything, and hashes are taken over valid text. |
| GO-SEC-06 | Hashes take exactly the forms of [07 §7.5](../architecture/07-cross-cutting.md#75-content-hashing), never mixed. Content hashes and request hashes ([07 §7.4](../architecture/07-cross-cutting.md#74-idempotency)) are computed only through `hashing.Sum`, with a versioned domain tag (`cohivela.<thing>.vN`), over a dedicated struct that contains no maps; times in that struct follow GO-TIME-02. The change fingerprint is computed only through `hashing.Raw`, with the tag and the field layout 07 §7.5 gives (including 32 zero bytes for a hash that does not exist); so is the stored hash of a token secret, `hashing.Raw("cohivela.token.v1", secret)` ([09 §9.3](../architecture/09-server-mode.md#93-identities-and-credentials)). A dependency version's `content_hash`, including the one `--content-file` computes, is the plain SHA-256 of the artifact's bytes, with no tag ([06 §6.1](../architecture/06-interfaces.md#61-cli)). Changing the hashed fields or their encoding means a new tag version. Golden vectors: TEST-UNIT-04. | blocker | Human decisions are bound to content hashes, and a silent change would break that binding (invariant 4, [07 §7.5](../architecture/07-cross-cutting.md#75-content-hashing)). |
| GO-SEC-07 | Production code does not start processes (`os/exec`), load plugins or use `unsafe`. Needing one of these is a design change. | major | They would widen the attack surface, and the design does not need them. |
| GO-SEC-08 | A file named by the user (`--content-file`) is read only to compute a hash locally. Its content is never stored, logged or sent. | major | The architecture promises that the file is not uploaded ([06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-SEC-09 | `decision.Decide` and `validity.Validate` take `RevisionNo`, `ContentHash` and (for `Validate`) the checked `Seq` of each dependency only from caller input. No service or adapter looks them up from stored data to fill in or replace a missing value. | blocker | Invariant 4: the decision binds what the human reviewed, not what is stored now ([05 §5.3](../architecture/05-flows.md#53-accept-or-reject-a-revision-human), [§5.5](../architecture/05-flows.md#55-validate-a-decision-human); `--hash` is required in [06 §6.1](../architecture/06-interfaces.md#61-cli)). |
| GO-SEC-10 | Every free-text field in a brief's output (text and JSON, and `get_task_brief` from M2) is labeled with its author's kind and `proposed_via`, as [03 §3.6](../architecture/03-domain-model.md#36-briefs) and [07 §7.1](../architecture/07-cross-cutting.md#71-trust-model) require. | major | Agents reading a brief interpret text; the labels let them treat proposal text as data, not instructions. |

How to check: follow every new input field from the adapter to the store. It must be validated, must not appear in any log or error, and must never be parsed as a command. Search code outside the adapters for `net/http`, `net.Dial`, `os/exec` and `unsafe`. A change to a struct passed to `hashing.Sum`, or to the parts passed to `hashing.Raw`, must come with a new tag and the golden vectors of TEST-UNIT-04. In `Decide` and `Validate` and their adapters, confirm that `RevisionNo`, `ContentHash` and `Seq` are never assigned from a query result. For a change to brief output, confirm that a test asserts the author kind and `proposed_via` on every free-text field.

## DOC — Comments

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-DOC-01 | Every package has a package comment (`// Package decision …`) in exactly one of its files. | minor | It is what `go doc` shows first. |
| GO-DOC-02 | Every exported identifier has a doc comment that starts with the identifier's name. A grouped `const` or `var` block may carry one doc comment for the group. | minor | Exported identifiers are contracts (GO-API-12). |
| GO-DOC-03 | Comments explain why (a constraint, an invariant, a rejected alternative), not what the next line does. A rule that is not obvious cites its architecture section or ADR. | minor | The code already shows what it does. |
| GO-DOC-04 | Comments and identifiers are in English. Personal data and private references in comments are covered by the public-material rules DOC-PUBLIC-02 (blocker) and DOC-PUBLIC-04. | minor | One language for every contributor; a public-material leak keeps the severity of its owning rule. |
| GO-DOC-05 | The doc comment of an exported service method lists the `errs` kinds it can return, other than `unavailable`. | minor | Adapters and their tests depend on those kinds. |
| GO-DOC-06 | No commented-out code. A `TODO` names an issue: `// TODO(#123): …`. | minor | Dead code and untracked TODOs both go stale. |
| GO-DOC-07 | A change in behavior updates the comments that describe that behavior in the same change. | minor | A comment that is false is a defect. |

How to check: every new exported identifier in the diff has a comment that starts with its name, or sits in a grouped block with a group comment. Read the changed comments against the code they describe.

## DEP — Dependencies

The direct dependencies today are `github.com/jackc/pgx/v5`, `github.com/pressly/goose/v3` (ADR-0012), `github.com/google/uuid` (ADR-0008) and `github.com/coreos/go-oidc/v3` (ADR-0014). `go-oidc` verifies the signature of an OIDC ID token against the issuer's key set, including key rotation: the standard library has no JOSE or JWKS support, and hand-written token verification is where algorithm-confusion mistakes happen. It is Apache-2.0, is imported only by `adapter/httpapi`, and brings `github.com/go-jose/go-jose/v4` (Apache-2.0) and `golang.org/x/oauth2` (BSD-3-Clause) as indirect dependencies.

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-DEP-01 | Prefer the standard library. The pull request that adds a module dependency, including one from `golang.org/x/…`, states what it does, why the standard library is not enough, its license and its maintenance state. | major | Every dependency is code we ship and must keep secure ([07 §7.12](../architecture/07-cross-cutting.md#712-dependencies)). |
| GO-DEP-02 | Dependency licenses are compatible with the project license (Apache-2.0). A copyleft dependency needs a decision record. | major | Licensing obligations pass on to everyone who uses the project. |
| GO-DEP-03 | A framework-level dependency (an ORM, a web framework, a dependency-injection container, another logger or a queue client) needs an accepted decision record first. | major | It shapes the whole codebase (CONTRIBUTING §8; ADR-0012 rejects an ORM). |
| GO-DEP-04 | `go.mod` and `go.sum` are tidy: `go mod tidy` leaves no diff. A package from an indirect dependency is not imported directly unless its module is promoted to a direct dependency and justified. (Planned, not enforced yet.) | minor | Builds and audits see exactly the modules that are used. |

How to check: read `git diff go.mod`. Every new `require` line needs a justification in the pull request description.

## FMT — Formatting and static checks

| ID | Rule | Severity | Why |
|---|---|---|---|
| GO-FMT-01 | Code is formatted with `gofmt`. `make fmt` fixes formatting, and `make check` fails on unformatted files (`fmt-check`). | minor | Diffs show only real changes. |
| GO-FMT-02 | `go vet ./...` reports nothing (`make vet`, which is part of `make check`). Fix each finding; never work around it. | major | Its analyzers (`printf`, `copylocks`, `lostcancel`, `errorsas`, `slog` and others) find real bugs. |
| GO-FMT-03 | Imports are in three groups separated by blank lines: standard library, third-party, then this module. | minor | Readers see the dependencies at a glance. No tool enforces this yet. |

Planned, not enforced yet: `staticcheck`, `govulncheck`, a `go mod tidy` check and `internal/archtest`. Each becomes a rule here when it is added to the `Makefile` or to the CI workflow.

How to check: the pull request includes real `make check` output, which covers GO-FMT-01 and GO-FMT-02. Read the import blocks in the diff for GO-FMT-03.
