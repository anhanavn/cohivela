# Testing conventions

These rules say how Cohivela is tested and what evidence a change must carry: how tests are written, which behaviors must have a test, how database and concurrency tests run, and what a pull request shows to prove its tests ran. They implement the [testing strategy](../architecture/07-cross-cutting.md#711-testing-strategy) of the architecture; where the two disagree, the architecture wins. Rule IDs, severities and how to change a rule are defined in the [conventions README](README.md).

## What exists today

Rules that depend on something not built yet are marked *(planned, not enforced yet)*. A rule that cites an item listed as Planned below is enforced as soon as that item lands, whether or not the rule repeats the mark.

| Item | Status |
|---|---|
| `make check` (`gofmt` check, `go vet ./...`, `go test ./...`) | Exists |
| `make test-db` (`cohivela migrate up` on the test database with the owner URL, then `COHIVELA_REQUIRE_DB=1 go test -race -count=1 -p 4 -parallel 4 ./...`; the last two flags are `DB_TEST_FLAGS` in the `Makefile`, shared with `make test-integration` and `make test-e2e`) | Exists |
| `postgrestest.URL` (application role), `postgrestest.OwnerURL` (owner role, migration tests only), `postgrestest.Pool`, `postgrestest.RequirePgError`, `postgrestest.ClosedAddr`, `postgrestest.SilentAddr` | Exist in `internal/platform/postgres/postgrestest` |
| Schema test helpers `postgrestest.RunViolations`, `RunAllowed`, `InRollbackTx`, `RequireConstraintsCovered`, `RequireAppGrants`; `postgrestest.Context` (test deadline) and `postgrestest.Race` (start barrier) | Exist; used by each module's `schema_test.go` |
| `COHIVELA_TEST_DATABASE_URL`, `COHIVELA_TEST_MIGRATE_DATABASE_URL`, `COHIVELA_REQUIRE_DB` | Read by `postgrestest.URL` and `postgrestest.OwnerURL` |
| Test database `cohivela_test`, roles `cohivela_owner` and `cohivela_app` | Created by `deploy/dev/initdb/01-roles-and-databases.sql` |
| `postgres.Open`, `postgres.ServerVersion` | Exist in `internal/platform/postgres` |
| Transaction helpers `InTx`, `InReadTx`, `InSnapshotTx` (scoped to a workspace) and `InUnscopedReadTx` (slug lookup) | Exist in `internal/platform/postgres`, with `postgres.DBTX` and the fallback mapping `postgres.Classify` |
| Fresh-workspace helper ([02 §2.8](../architecture/02-modules.md#28-repository-layout) lists it under `tenancy/tenancytest`) | Exists as `tenancytest.NewEnv` and `Env.Workspace` / `Env.Principal` in `internal/tenancy/tenancytest`; it creates rows through `tenancy`'s service (TEST-DB-05) |
| Fake OIDC issuer ([02 §2.8](../architecture/02-modules.md#28-repository-layout) lists it under `adapter/httpapi/httpapitest`) | Exists as `httpapitest.NewIssuer` in `internal/adapter/httpapi/httpapitest`: a TLS test server with a discovery document and a JWKS, `Mint` for correct or deliberately broken ID tokens, `Rotate`, `Override`, and request counters; tests pass its `Transport()` to the code under test, and only `_test.go` files import it (GO-LAYOUT-12) |
| Row-level security (migrations 00007–00011; catalog test, isolation test in `test/e2e`); `postgrestest.In` for scoped assertion queries | Exists |
| Server-mode credentials (identities, tokens, revocations, disablements; `tenancy` operations and CLI commands) | Exist |
| `cohivela serve`: settings and TLS rules, role and schema checks, routing, error mapping, limits, logging, shutdown, agent-token and OIDC ID-token authentication with issuer discovery, the step-up check, and every route of [09 §9.4](../architecture/09-server-mode.md#94-requests-and-errors) (`adapter/httpapi`; request documents and shared parsing in `adapter/wire`) | Exists |
| `workspace create` with `--first-human-issuer` and `--first-human-subject` | Exists |
| The clients of [09 §9.6](../architecture/09-server-mode.md#96-clients): the CLI's remote mode, `cohivela login`, MCP | Designed, not built |
| `platform/errs` (kinds, `errs.KindOf`) | Exists |
| `platform/hashing` (`Sum`, `Raw`, golden vectors), `platform/idempotency` (`Do`, `CheckKey`) | Exist; `principal add`, `task create`, `task subject add`, `decision propose`, `decision accept` / `reject`, `dependency declare`, `dependency record`, `validation record`, `principal disable`, `identity link` and `token issue` take keys |
| `platform/clock` (fixed or stepping clock for tests), `platform/ids` (`Generator`; UUIDv7 in production, also used by database tests); `github.com/google/uuid` | Exist (`clock.System`, `clocktest.Stepping`, `ids.UUIDv7`) |
| `tenancy` and `task` services, with their tables | Exist |
| `decision` service (`Propose`, `Decide`, `Show`) with its tables | Exists |
| `validity` service (`Declare`, `RecordVersion`, `Validate`, `Scan`, `ListItems`; `Assess`, `OpenItems`) with its tables | Exists |
| `brief` service (`Get`, pure `Build`) | Exists |
| CLI commands of 06 §6.1 with `--json` output (`internal/adapter/cli`, documents in `internal/adapter/wire`); end-to-end scenarios in `test/e2e`, through the CLI and over the HTTP API | Exist |
| `internal/archtest` | Planned |
| Continuous integration workflow (`.github/workflows/ci.yml`: `make check` and `make test-db` on PostgreSQL 18, on pull requests and on pushes to `main`, `develop` and the `feature/`, `fix/` and `docs/` branches) | Exists |

## GEN — General

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-GEN-01 | A function tested with more than one input uses a table: a slice of cases with a `name` field, each run with `t.Run(tt.name, …)`. | minor | One place to add a case; a failure names its case. |
| TEST-GEN-02 | Test and case names state the behavior and its expected outcome as a phrase (`"unknown command is a usage error"`), never `case1`, `ok` or `error`. | minor | The name is the specification a reader and a reviewer check against. |
| TEST-GEN-03 | Every helper that takes a `testing.TB` (preferred over `*testing.T`) calls `t.Helper()` as its first statement. | minor | A failure then points at the caller's line, not the helper's. |
| TEST-GEN-04 | Failure messages name what was checked, then got, then want (`exit code = %d, want %d`); use `t.Fatalf` only when the rest of the test cannot run meaningfully, `t.Errorf` otherwise. | nit | One failing run reports every broken expectation, in a format everyone reads the same way. |
| TEST-GEN-05 | Tests are independent: no order dependence and no shared mutable package state; each passes alone (`-run`) and with all others. | major | Order-dependent tests hide bugs and break when run in parallel. |
| TEST-GEN-06 | A test that shares no process-global state calls `t.Parallel()`; a test that calls `t.Setenv` or changes other process-global state must not. | nit | Database tests are designed to run in parallel; `t.Setenv` cannot be used in parallel tests. |
| TEST-GEN-07 | Never `time.Sleep` to wait for another goroutine, connection or transaction; synchronize with channels, `sync.WaitGroup` or database state. Bounded polling of an observable condition is allowed only when no event exists (for example a goroutine count or `pg_blocking_pids`); a short fixed sleep between attempts of such a poll, which has an explicit deadline, is the only allowed `time.Sleep`. | major | Sleeps make tests slow when generous and flaky when not. |
| TEST-GEN-08 | Code under test gets time and IDs from an injected fixed or stepping `clock.Clock` and an `ids.Generator`, never from `time.Now()` or a UUID call inside it; a test reads the wall clock only to measure its own elapsed time. | major | Behavior that depends on time or IDs must be reproducible ([time and identifiers](../architecture/07-cross-cutting.md#76-time-and-identifiers)). |
| TEST-GEN-09 | Every test that does I/O bounds it with a context deadline of a few seconds. | minor | A hang then fails one test quickly instead of the whole binary at `go test`'s 10-minute default timeout. |
| TEST-GEN-10 | Configuration reaches code under test through parameters (for example the `getenv` parameter of `run`); tests never call `os.Setenv` or `t.Setenv` to configure it. `postgrestest.URL` reading the test URL is the exception. | minor | The process environment is global: it leaks between tests and prevents parallelism. |
| TEST-GEN-11 | Network failure tests use `postgrestest.ClosedAddr` (connection refused) or `postgrestest.SilentAddr` (accepts, never answers); never a fixed port, a remote host or DNS. | major | Results then do not depend on the machine, the network or what else is running. |
| TEST-GEN-12 | Tests use the standard `testing` package; no assertion, mocking or fixture library is added without the dependency justification of [CONTRIBUTING §8](../CONTRIBUTING.md#8-changes-that-need-extra-care). | minor | The standard library is enough, and every dependency is a cost ([dependencies](../architecture/07-cross-cutting.md#712-dependencies)). |
| TEST-GEN-13 | Test data is synthetic: no real names, email addresses, customer content, tokens or credentials. Secret-shaped values are unique canary markers or the local development values from `compose.yaml`. | blocker | The repository is public; fixtures are copied and quoted. |
| TEST-GEN-14 | Every resource a test opens is released with `defer` or `t.Cleanup`: pools, connections, listeners, files. | minor | A leaked pool keeps background goroutines and connections alive and disturbs later tests. |

How to check: in each new `_test.go`, look for the case table and `t.Run`, `t.Helper()` in helpers, `time.Sleep` (allowed only between attempts of a poll loop with an explicit deadline), `time.Now`, `os.Setenv`/`t.Setenv`, literal host:port strings, new imports in `go.mod`, real-looking personal data or secrets, and unclosed pools or listeners.

## UNIT — Pure rules

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-UNIT-01 | Pure rules (state machines, normalization, derivation, re-proposal matching, input limits) are tested in `<module>_test.go` with no database, context, clock or network. | minor | Pure rules take none of these ([inside a module](../architecture/02-modules.md#25-inside-a-module)), so their tests are fast and exhaustive. |
| TEST-UNIT-02 | A state machine test enumerates the full product of from-state × to-state × actor kind × reason (empty and non-empty), including from = to, and checks each against an expected table written out in the test, never derived from the production transition table. | major | A missed illegal transition breaks authority (human-only moves), and some transitions require a reason ([tasks](../architecture/03-domain-model.md#35-tasks)); a test that reuses the production table proves nothing. |
| TEST-UNIT-03 | Every row of every derivation table in the architecture has at least one case, plus a precedence case wherever two rows could match the same input. | major | The tables are ordered ([validity state](../architecture/03-domain-model.md#validity-state-derived) is "checked in this order"); a wrong order is a wrong state. |
| TEST-UNIT-04 | Content hashes, change fingerprints (including the fixed marker for a missing hash), request hashes and option-key normalization have golden vectors: fixed input, expected output written as a literal, never computed by the code under test. | major | An encoder or library change must not alter stored hashes silently ([testing strategy](../architecture/07-cross-cutting.md#711-testing-strategy)). |
| TEST-UNIT-05 | Golden vectors include inputs the encoding treats specially: `<`, `>` and `&` (HTML escaping is disabled), U+2028 and U+2029 (which `encoding/json` still writes as `\u2028` and `\u2029` with `SetEscapeHTML(false)`), non-ASCII text, empty optional fields, and list order. | minor | These are exactly the inputs a change of encoder or encoder setting would hash differently ([content hashing](../architecture/07-cross-cutting.md#75-content-hashing)). |
| TEST-UNIT-06 | An existing golden vector is never edited. Changing what is hashed or how keys are normalized adds a new tag version with new vectors, and the old vectors keep passing. | blocker | Stored hashes bind human decisions (invariant 4); silently changing them unbinds every stored decision. |
| TEST-UNIT-07 | Every input limit is tested at its boundary: the limit passes, one more fails with `invalid`; character limits with multi-byte characters, byte limits with multi-byte text; invalid UTF-8 and NUL are rejected. | major | Characters and bytes differ for non-ASCII text, and service and database checks must agree ([limits](../architecture/07-cross-cutting.md#79-limits)). |

Exhaustive state machine test, shape only (TEST-UNIT-02):

```go
// expected is written out by hand in this test file. It must not be built from the
// transition table the production code uses, or the test cannot disagree with it.
for _, from := range allStates {
	for _, to := range allStates {
		for _, kind := range allKinds {
			for _, reason := range []string{"", "r"} {
				err := CheckTransition(from, to, kind, reason)
				want := expected[transition{from, to, kind, reason != ""}] // true means allowed
				if got := err == nil; got != want {
					t.Errorf("%s -> %s as %s, reason %q: allowed = %t, want %t (err %v)", from, to, kind, reason, got, want, err)
				}
				// Denied cases also assert the error kind (TEST-NEG-03).
			}
		}
	}
}
```

Golden vector (TEST-UNIT-04):

```go
// Bad: the expected value comes from the code under test, so any change passes.
want := hashing.Sum(tag, in)

// Good: the expected bytes were computed once, reviewed, and frozen as a literal.
const want = "…64 hex characters…"
```

How to check: for a new or changed state, derivation row, hashed field, normalization or limit, find the matching test case; confirm state machine tests loop over all states, kinds and both reason cases; confirm golden vectors are hex literals and that no existing literal was changed in the diff.

## DB — Database tests

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-DB-01 | Persistence code (`store.go`, `read.go`, services, `platform/postgres`) is tested against real PostgreSQL 18; no mocks, fakes or in-memory substitutes for pgx or SQL. One exception: a test of how an adapter maps a database refusal that no test role can cause, such as a grant that refuses a credential's lookup (SQLSTATE `42501`), may run the real driver, `postgres.Classify` and the services against a protocol-level fake server that answers every statement with that error (`failingDatabase` in `internal/adapter/httpapi/auth_test.go`). It tests only the mapping of the error, never persistence behavior, so it replaces neither pgx nor SQL; its URL is its own loopback address, never a real database's, and its cleanup closes its listener and connections and waits for its goroutines (GO-CONC-02). A comment on the fake says why no real role can cause the refusal. | major | Constraints, grants, locks and isolation levels are the behavior under test; a mock has none of them. |
| TEST-DB-02 | A database test gets its URLs only from `postgrestest` helpers (today only `postgrestest.URL(t)`), each of which skips when its variable is unset and fails when `COHIVELA_REQUIRE_DB=1`; no other `t.Skip` in a database test. | major | `make test-db` turns only that skip into a failure, and prints no skips without `-v`; any other skip hides silently. |
| TEST-DB-03 | Tests never read `COHIVELA_DATABASE_URL` or any other non-test URL from the process environment (`make` exports it from `.env`) and never connect to the development database; the only database URL a test uses comes from `postgrestest`, passed to code under test as a parameter or, in CLI tests, under the name `COHIVELA_DATABASE_URL` in the fake `getenv`. | major | Test runs must never change development data. |
| TEST-DB-04 | Database tests pass under `make test-db`, which adds `-race`, `-count=1`, `-p 4` and `-parallel 4`. | major | pgxpool runs background goroutines, and cached results are not runs. `go test`'s defaults for `-p` and `-parallel` are the CPU count and every package shares one test database with `max_connections` 100, so the fixed values bound how many packages and tests run at once; without them that number grows with the CPU count and PostgreSQL can refuse connections (SQLSTATE `53300`). pgxpool's own maximum, `max(4, NumCPU)`, still grows with the CPU count, which matters only to a test that holds many connections at once; none does today. |
| TEST-DB-05 | Each test creates its own workspace through `tenancy`'s service (TEST-DB-08), never with a raw `INSERT` into `workspaces`, with a slug made from a full fresh UUID string (36 characters of `a-z0-9-`, within the 3–64 slug limit), never from a prefix of one; every row it writes belongs to that workspace. A shared helper that does this is classified like the package that holds it (TEST-ARCH-02), so a helper in a platform package cannot call `tenancy` (GO-LAYOUT-05). | major | Tests then share one database, run in parallel and commit, without seeing each other ([tenant isolation](../architecture/07-cross-cutting.md#72-tenant-isolation)); a prefix can repeat between parallel tests because a UUIDv7 begins with its timestamp. |
| TEST-DB-06 | Tests never `TRUNCATE`, `DELETE` or `DROP` in the shared test database, except a role negative test (TEST-NEG-06) that runs the statement as a restricted role and asserts it fails with SQLSTATE `42501` (`insufficient_privilege`); tests never assume the database is empty, and assertions count only rows of the test's own workspace. | major | Other tests run concurrently, and the application role has no `DELETE`. |
| TEST-DB-07 | Database tests inject the production UUIDv7 generator through `ids.Generator` and assert the IDs that operations return, never IDs fixed in advance; a deterministic generator is for unit tests of pure code only. One exception: a rollback test may wrap the production generator so that one call repeats an ID the test itself created in its workspace, to force a key violation after earlier writes of the same transaction, and says so in a comment. | major | The shared test database is never truncated, so a repeating sequence would collide with rows from earlier runs ([time and identifiers](../architecture/07-cross-cutting.md#76-time-and-identifiers), [ADR-0008](../architecture/decisions/0008-uuidv7-generated-in-go.md)). |
| TEST-DB-08 | Setup data is created through the owning module's service or exported functions. Raw SQL in tests is limited to `SELECT` for assertions, role negative tests (TEST-NEG-06), constraint tests a service cannot reach (TEST-NEG-05), and the transaction a test holds open to force an interleaving (TEST-CONC-04); in-package tests may call unexported store functions for the same purposes. Raw SQL runs inside a workspace, as row-level security requires: assertions through `postgrestest.In(pool, ws)`, schema-test statements with the workspace ID as `$1`. | minor | Raw inserts bypass validation and hashing and create states the system cannot reach; the exceptions are the cases that test the layers below the service. |
| TEST-DB-09 | Service tests connect as the application role (`cohivela_app`) through `COHIVELA_TEST_DATABASE_URL`, never as the owner or a superuser; the schema is migrated once before `go test` with the owner URL `COHIVELA_TEST_MIGRATE_DATABASE_URL`. | major | A superuser ignores grants, so a missing grant would pass every test and fail in production. |
| TEST-DB-10 | A test that needs PostgreSQL is named `TestIntegration<Behavior>`. | minor | Readers and `-run` filters can tell database tests apart; existing tests follow it. |

How to check: in the diff, confirm database tests get URLs only from `postgrestest` and no test reads `COHIVELA_DATABASE_URL` from the environment; search for `t.Skip`, `TRUNCATE`, `DELETE` and `DROP` (allowed only in a role negative test asserting `42501`), hard-coded UUIDs or a deterministic ID generator (the one allowed wrapper is TEST-DB-07's, which repeats an ID the test created in its own workspace), and raw `INSERT`/`UPDATE` (allowed only in the TEST-DB-08 exceptions); confirm each test creates its own workspace through `tenancy`'s service with a slug from a full fresh UUID; confirm every `Makefile` target that runs database tests passes `$(DB_TEST_FLAGS)` (TEST-DB-04); confirm the pull request shows `make test-db` output (TEST-EVID-02).

## CONC — Concurrency

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-CONC-01 | Every state-changing operation ([ADR-0009](../architecture/decisions/0009-optimistic-concurrency-and-idempotency.md)) has a test in which two real connections, in separate transactions, both try to commit the conflicting operation; together these tests cover every mechanism in the [concurrency table](../architecture/07-cross-cutting.md#73-concurrency), every conditional write and every unique constraint used as a guard (for example the workspace slug). | major | Expected-revision, lock and guard rules only show their behavior under real concurrent commits. |
| TEST-CONC-02 | A concurrency test asserts the winner's result is intact and the documented outcome of its mechanism: for a conditional write or guard, exactly one effect (rows counted in the test's workspace) and the loser's documented error kind; for an idempotent replay or an `ON CONFLICT DO NOTHING` guard, one row and the identical result for both calls; for an ordering mechanism (`FOR SHARE`, a row lock), a committed state that matches one serial order of the two operations. | major | "One call succeeded" can pass while both wrote. |
| TEST-CONC-03 | Each operation that takes an idempotency key has a test where two concurrent calls with the same key produce one effect and the same result, and a test where the same key with a different request returns `idempotency_conflict` and writes nothing; and a scope test where the same key, used by a second principal of a kind allowed to perform the operation, or by the same principal for another operation that takes a key, performs a separate effect and returns no `idempotency_conflict`. | major | Required by [idempotency](../architecture/07-cross-cutting.md#74-idempotency); keys are scoped by `(workspace_id, principal_id, operation, key)`, and a scope missing the principal or the operation passes every other test. |
| TEST-CONC-04 | Both attempts start from a barrier and the assertions hold for every interleaving. When a specific interleaving matters (for example the second writer blocked on the first writer's row lock), force it: keep test-held transaction A open after its write, start B, poll `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))` with A's backend PID (`tx.Conn().PgConn().PID()`) until it is true, bounded per TEST-GEN-07, then commit A. | major | Otherwise the test may never exercise the race it claims to cover; when B is a service call, only A's PID is known to the test. |
| TEST-CONC-05 | The transaction helpers `InTx`, `InReadTx`, `InSnapshotTx` and `InUnscopedReadTx` have tests showing that a `40001` or `40P01` in the returned error chain re-runs the function, also when wrapped in an `errs.Error`; the tests count the calls of `fn`, assert the exact number of calls when every attempt fails (the bound in [system design §8.7](../architecture/08-system-design.md#87-lld-2--types-per-module)) and that exhausted retries return `unavailable`, and assert that any other error (for example `23505`, or an `errs` kind with no `40001`/`40P01` cause) returns after exactly one call. | major | A store that drops the cause disables the retry silently, and an unbounded loop or a retry of every error would pass a weaker test; retries happen on serialization failures and deadlocks only ([ADR-0009](../architecture/decisions/0009-optimistic-concurrency-and-idempotency.md)). |

Barrier shape (TEST-CONC-04):

```go
start := make(chan struct{})
results := make([]error, 2)
var wg sync.WaitGroup
for i := range 2 {
	wg.Go(func() {
		<-start
		// Same expected revision, different idempotency keys: a race, not a replay.
		_, results[i] = svc.Propose(ctx, actor, inputs[i]) // each call runs its own transaction
	})
}
close(start)
wg.Wait()
// Then: exactly one nil error, the other of kind revision_conflict, one new revision row.
```

How to check: for every new state-changing operation, conditional `UPDATE`, unique constraint used as a guard, lock, or idempotent operation, find a test with two goroutines or two transactions, a barrier or forced interleaving, and assertions on row counts and the outcome TEST-CONC-02 requires for that mechanism; for the transaction helpers, find the call count assertions.

## NEG — Negative and authority tests

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-NEG-01 | Every module has at least one cross-workspace negative test, and every operation that takes a target identifier or key has one: with valid input and an actor whose kind may perform the operation, a target in another workspace returns `not_found` (never `forbidden`) and changes nothing in either workspace. Row-level security now hides other workspaces even when a filter is missing, so these tests no longer exercise the `workspace_id` filters; review checks them (SQL-QRY-02). | blocker | ./architecture/07-cross-cutting.md#72-tenant-isolation)); input shape and actor kind are checked before the workspace ([check order](../architecture/02-modules.md#26-the-application-service-contract)). |
| TEST-NEG-02 | Every cell the [authority matrix](../architecture/03-domain-model.md#37-authority-matrix) denies to the `agent` or `service` kind has a test in which a principal of that kind attempts the operation and gets `forbidden` with nothing changed, except workspace creation, which takes no actor ([system design §8.7](../architecture/08-system-design.md#87-lld-2--types-per-module)) and so has no case. | blocker | Only humans decide (invariant 1); the matrix requires a test for every denied agent cell, and a service is denied the human-only cells too (adding a principal, moving a task to `done` or `cancelled` or reopening it, accepting, rejecting, declaring, validating). |
| TEST-NEG-03 | Every error kind a service operation can return has a test asserting it with `errs.KindOf` or `errors.Is`, never by matching message text. | major | Adapters map kinds, never messages ([error model](../architecture/06-interfaces.md#64-error-model)), so kinds are the contract. |
| TEST-NEG-04 | Every failure test asserts that nothing was written: no new rows, revision unchanged, idempotency key not claimed. | major | Every failure in the [failure summary](../architecture/05-flows.md#58-failure-behavior-summary) promises no state change. |
| TEST-NEG-05 | Every named constraint has a test that violates it. A constraint reachable through a service asserts the error kind its store maps it to (a humans-only key named with an agent maps to `invalid`); a constraint the service cannot reach, because its validation or authority check rejects the input first, is violated with raw SQL (TEST-DB-08) and the test asserts the SQLSTATE and the constraint name (SQL-MIG-07). | major | Constraints are mapped by name ([mapping database errors](../architecture/04-data-model.md#49-mapping-database-errors)); an unmapped one reaches the fallback, which is a bug, and a defense-in-depth constraint is only proven by violating it directly. |
| TEST-NEG-06 | Database role negative tests run under each role: the application role cannot run DDL, cannot update or delete an immutable row and cannot change `principals.kind`. A new table or grant adds its cases. | major | Grants are how immutability is enforced in the database ([roles and grants](../architecture/04-data-model.md#410-database-roles-and-grants)). |
| TEST-NEG-07 | Code that handles a connection URL or other credential has a test that passes a unique canary password through every failure path and asserts it appears in no error, stdout or stderr. | major | Connection URLs are never printed, logged or included in errors, including parser errors that echo input ([configuration](../architecture/07-cross-cutting.md#77-configuration)). |
| TEST-NEG-08 | Service tests put a unique canary in every content field the operation takes (titles, summaries, rationales, reasons, references) and assert that it appears in no error message, no `errs.Error` `Detail` value and, where the code under test logs, no output of a `slog` handler writing to a test buffer, on success and on every failure path. *(Services do not log yet; the log part applies when they do.)* | major | Errors and logs carry identifiers only, never content ([error model](../architecture/06-interfaces.md#64-error-model), [logging](../architecture/07-cross-cutting.md#78-logging-and-observability), [error flow](../architecture/08-system-design.md#810-lld-5--error-flow)); a reviewer cannot see a leak from a diff without this test. |
| TEST-NEG-09 | A disabled principal (`disabled_at` set) is refused by `tenancy.ResolveActor`: the test asserts an error, no `Actor`, and no state change, and asserts the error kind once the architecture names it. The kind is `not_found`, the same as for an unknown handle ([§3.1](../architecture/03-domain-model.md#31-workspaces-principals-and-actors)); authenticating a disabled principal's token or identity is `unauthenticated`. | blocker | A disabled principal cannot act ([workspaces, principals and actors](../architecture/03-domain-model.md#31-workspaces-principals-and-actors)); actor resolution selects only principals that are not disabled ([system design §8.8](../architecture/08-system-design.md#88-lld-3--request-lifecycle)). |
| TEST-NEG-10 | The stored login has a test for each refusal of [09 §9.6, Stored login](../architecture/09-server-mode.md#stored-login): a symbolic link in place of the directory, the file and the lock, group or other permission bits, another owner (through an injected user ID), a file that is not regular, too large or truncated, and another server URL, issuer or client ID. Each asserts the rule, that nothing was sent and that the file is unchanged. Tests assert the modes of what is created, that a failure before the rename leaves the old file, that concurrent renewals through separate open locks make one request to the provider, and that canary values for every token, code and verifier appear in no output and no error. The directory is the test's own (`t.TempDir`), never the user's. *(Planned, not enforced yet: the stored login does not exist.)* | blocker | The file holds a person's login; a weak check gives it to another user, and a double renewal can end it. |

How to check: for each new service operation, list the error kinds it can return and find one test per kind; find the cross-workspace case and, for every cell the matrix denies, the agent and service cases; for actor resolution, find the disabled-principal case; confirm failure tests re-read state; for new constraints and grants, find the violating test; for code that touches a URL or secret, find the credential canary assertion; for code that takes content, find the content canary assertion.

## E2E — End to end through the CLI and the HTTP API

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-E2E-01 | CLI tests run in process and never build or execute the binary: `cmd/cohivela` tests drive `run(ctx, args, getenv, stdout, stderr)` with a fake `getenv`, and end-to-end tests in `test/e2e` drive `cli.Run` with a `config.Config`, or *(not built)* `cli.RunWith`, which also takes what a test replaces (the clock, the transport to the issuer, the configuration directory and whether stderr is a terminal); all with in-memory writers. | minor | Fast, parallel-safe, and independent of the real environment. |
| TEST-E2E-02 | Every CLI test asserts the exit code, stdout and stderr; a stream expected to be empty is asserted empty. | major | Exit codes, stdout and the error line are public contract ([CLI output](../architecture/06-interfaces.md#output)). |
| TEST-E2E-03 | Each error kind is tested to produce its exit code from the [exit code table](../architecture/06-interfaces.md#exit-codes) and the stderr line `cohivela: <code>: <message>`; with `--json`, the error document on stdout is asserted too. | major | Scripts rely on these values, which never change meaning once released. |
| TEST-E2E-04 | A success document from `--json` is decoded with `encoding/json` in the test and its `schema` field asserted ([compatibility](../architecture/06-interfaces.md#65-compatibility)); an error document is decoded and its `error.code` asserted; JSON is never compared by substring. | minor | The JSON shape is versioned public contract; substrings miss shape changes. |
| TEST-E2E-05 | The M1 scenario ([§5.1](../architecture/05-flows.md#51-the-end-to-end-scenario-m1)) is one test in `test/e2e` that runs every step through `cli.Run` against the test database, asserting outputs and exit codes, including the not-acknowledged flag and the reconsideration. | major | It proves the milestone story works through the real interface, not only per service. |
| TEST-E2E-06 | A test of a route through the whole handler runs in process on an `httptest` server, against real PostgreSQL (TEST-DB-01), with the fake issuer of `internal/adapter/httpapi/httpapitest` when the test needs an issuer. The whole handler is `httpapi.NewHandler`, `httpapi.New(…).Handler()`, or `handlerFor` over the production table plus routes that exist only in tests (the step-up probe of [§9.3](../architecture/09-server-mode.md#93-identities-and-credentials)). Tests of `serve` itself (start-up and settings, in the CLI adapter) and `httpapi`'s own `Serve` tests may listen on `127.0.0.1:0`. In-package tests of one layer may use `newAPI` or `handlerFor` with fakes and no database. Never the built binary, a fixed port or a real OIDC provider. | minor | Fast and parallel-safe like TEST-E2E-01, and independent of the network (TEST-GEN-11). |
| TEST-E2E-07 | A test of an HTTP route asserts the status, decodes the body with `encoding/json` and asserts `schema` for a success, or `error.code` and, where the design names one, `details.rule` for an error; a 401 also asserts `WWW-Authenticate: Bearer` and its fixed body of [§9.4](../architecture/09-server-mode.md#94-requests-and-errors): the generic body, or the `recent_login_required` body for a stale login. JSON is never compared by substring. *(Not enforced yet for some older tests of `GET /me` and of authentication in `internal/adapter/httpapi/integration_test.go`, which match substrings.)* | major | Statuses and documents are the public HTTP contract, versioned like the CLI's ([compatibility](../architecture/06-interfaces.md#65-compatibility)). |
| TEST-E2E-08 | The production route table has a test that lists every route with its step-up need written out in the test, never derived from the table; it fails when the table has a route the list lacks, when the list has one the table lacks, or when a route's need in the table differs from the one written in the list, and each step-up route names its bold row of [03 §3.7](../architecture/03-domain-model.md#37-authority-matrix) in a comment. `TestTheProductionRouteTableHasTheWrittenOutNeeds` in `internal/adapter/httpapi/routes_test.go` is that test. | major | A route that loses its step-up lets a stolen login decide; only a list written by hand catches it ([§9.3](../architecture/09-server-mode.md#93-identities-and-credentials)). |
| TEST-E2E-09 | The M1 scenario also runs as one test in `test/e2e` over HTTP: people with ID tokens from the fake issuer, agents with tokens a person issued over HTTP, every step of §5.1, plus an agent's accept refused with 403 and the revision unchanged, a stale login answered with `recent_login_required` and then the same idempotency key after a fresh login with one effect, and a replayed key on a proposal returning the same document (not `token issue`, whose replay omits the secret). `TestIntegrationScenarioM1OverHTTP` in `test/e2e/http_scenario_test.go` is that test. | major | It proves that server mode enforces "only humans decide" through the real interface, not only per route. |
| TEST-E2E-10 | Every command that has a remote mode has a test that runs it in local mode and in remote mode against a real `serve` handler and database, and asserts the same text, the same `--json` document, exit code, error code and `details.rule`, after replacing IDs, times and tokens. Every row of the table of differences of [09 §9.6](../architecture/09-server-mode.md#answers-and-errors) has a test that asserts both sides, and a difference that is not in the table fails. Every row of the mode table asserts that a refused command sent and opened nothing (the server's request count is 0, no database connection), and every row of the error table its kind, rule and exit code. *(Planned, not enforced yet: the remote mode does not exist.)* | major | The two modes are one command set; an untested difference becomes part of the contract. |
| TEST-E2E-11 | Login is tested against the fake issuer of `httpapitest`, never a real provider, with a test that plays the browser by requesting the printed URL. The tests assert one request with the code at the token endpoint, S256, the requested scope and parameters, every refusal of steps 1 to 6 of [09 §9.6, Login](../architecture/09-server-mode.md#login), the fixed callback page and its headers, that the listener and every goroutine end on success, timeout and cancellation, and that the table of refused ID tokens that tests the server's verifier is refused here too. Step-up tests assert one effect for the retried key, no retry after a second refusal, and no login off a terminal or with `COHIVELA_TOKEN`. *(Planned, not enforced yet: login does not exist.)* | major | The login is the credential a human decision rests on, and no provider is available to a test run. |

How to check: in `cmd/cohivela` and `test/e2e` tests, confirm the use of `run` or `cli.Run` with buffers, three assertions per case, an exit code case for every error kind a new command can return, and JSON decoding for `--json` cases (`schema` for success, `error.code` for errors). For HTTP tests, confirm that route tests go through `httpapi.NewHandler`, `httpapi.New(…).Handler()` or `handlerFor` over the production table plus test-only routes, with real PostgreSQL and the fake issuer when they need an issuer, that only tests of one layer use `newAPI` or `handlerFor` with fakes and no database, that only `serve` and `Serve` tests listen (on `127.0.0.1:0`), the status and decoded-body assertions, the route-need table and the scenario over HTTP.

## ARCH — Architecture tests

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-ARCH-01 | `internal/archtest` enforces the forbidden import edges of [system design §8.6](../architecture/08-system-design.md#86-lld-1--go-packages-and-imports) by listing packages with `go list -deps`, and runs as part of `go test ./...`. *(Planned, not enforced yet: the package does not exist.)* | major | Module boundaries are checked by a test, not by memory ([enforcing the boundaries](../architecture/02-modules.md#27-enforcing-the-boundaries)). |
| TEST-ARCH-02 | A new package under `internal/` is classified in `internal/archtest` (platform, domain module, adapter, `app`) in the same pull request; a `<package>test` helper package (GO-LAYOUT-12) is classified like its parent, so `postgres/postgrestest` is platform and obeys every platform edge rule. *(Planned, not enforced yet.)* | major | An unclassified package escapes every rule, and a helper with looser rules than its parent would let tests cross a boundary the code may not. |
| TEST-ARCH-03 | An `internal/archtest` failure is fixed by changing the code, or by changing §8.6 through a decision record first; never by adding an exception only in the test. *(Planned, not enforced yet.)* | major | Module boundaries change only through a decision record ([CONTRIBUTING §8](../CONTRIBUTING.md#8-changes-that-need-extra-care)). |

How to check: for a new package or import, confirm `internal/archtest` covers it; for a diff to `internal/archtest`, confirm any relaxed rule is backed by a linked decision record and a matching change to §8.6.

## EVID — Evidence

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-EVID-01 | Every pull request pastes the real output of `make check`, run on its head commit. | blocker | Code that was read is not code that ran. |
| TEST-EVID-02 | A pull request that touches persistence (SQL, `store.go`, `read.go`, migrations, grants, `platform/postgres`, transaction helpers, concurrency) also pastes the real output of `make test-db`, with no `FAIL`. Output of a run without `COHIVELA_REQUIRE_DB=1` is not evidence. | blocker | Without it, database tests may have skipped, and a skipped test is not a passed test. |
| TEST-EVID-03 | Evidence is pasted verbatim, not summarized or edited, and is re-run after the last code change. | blocker | Edited or stale output does not describe the code being merged. |
| TEST-EVID-04 | *Retired.* Reviewer behavior is covered by [REV-EVID-03 and REV-EVID-05](review.md#evid--evidence). | — | Rules on how reviewers verify belong in the review conventions; one rule per behavior. |
| TEST-EVID-05 | New behavior and its tests arrive in the same pull request; "tests to follow" is not accepted. | major | Untested behavior on `develop` breaks the rule that `develop` always passes and is verified. |

How to check: open the pull request's Evidence section; confirm both outputs are present when required, look like raw `go test` output (package `ok` lines, no `FAIL`), and correspond to the final commit; re-run the commands when in doubt.

## FIX — Bug fixes

| ID | Rule | Severity | Why |
|---|---|---|---|
| TEST-FIX-01 | A bug fix starts with a test that reproduces the bug and fails without the fix; the pull request shows that failing output or has the test in a commit before the fix. | major | A test that never failed may not test the bug. |
| TEST-FIX-02 | The regression test is named after the behavior, not the issue number; the issue is linked in a comment next to it. | minor | Names describe behavior (TEST-GEN-02); the link keeps the history. |

How to check: confirm the fix's pull request adds or changes a test that targets the reported behavior; check the commit order or the pasted failing output; when in doubt, revert the fix locally and run the test.
