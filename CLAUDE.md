# CLAUDE.md

Guidance for Claude Code (and humans) working in this repository.

## Project

Cohivela is a decision layer shared by people and coding agents. Decision records capture:

- the chosen option and the rejected alternatives with reasons;
- who validated a decision, and against which version or data window;
- when it needs revalidation.

Agents read decisions over MCP, within permissions. Tasks, handoffs and governed automations are built on the same evidence model. The project is **pre-alpha**.

## Stack

- **Core:** Go modular monolith (one codebase; API and worker entry points as they become necessary).
- **Storage:** PostgreSQL is the system of record, including durable jobs. No Redis, Kafka, graph or vector database unless a measured need is recorded.
- **Dashboard:** TypeScript. Not started.
- **Python:** only for justified offline evaluation work, never in the request path.

## Design invariants

These invariants are pending formal ratification. Treat them as binding: changing one requires an explicit decision record, not a code change.

1. **Authority is deterministic.** Permissions, state transitions and human decisions are enforced in code. Model output and source text are untrusted data: they may propose, but never grant rights or approve.
2. **Revisions are immutable** and carry provenance (source, version, observed time). Corrections create new revisions.
3. **Independent states stay independent:** knowledge status, lifecycle, implementation state, validation/applicability, task completion, run success, approval and delivery.
4. **Human decisions bind** an exact revision, content hash and (where content is published) audience. Editing invalidates the decision. Expiry never means approval.
5. **Missing data is explicit.** No validation is "unknown". An unavailable source is not zero. A stale observation is not healthy. Correlation is not a root cause.
6. **Tenant isolation is structural.** Every tenant-owned row carries `workspace_id`, and references between tenant rows include it (composite keys), so an identifier from another workspace cannot be linked.
7. **Mutations use expected revisions** (optimistic concurrency) and scoped idempotency keys. No last-writer-wins for decisions.
8. **External effects go through an intent record.** Unknown outcomes are reconciled before any retry.
9. **Derived content respects source permissions.** Summaries, counts, titles, notifications and exports must not reveal anything the reader cannot read at the source.

## Engineering conventions

- **The design in [`architecture/`](architecture/README.md) is binding.** Read the overview, [modules](architecture/02-modules.md) and [domain model](architecture/03-domain-model.md) before writing code. If code must differ from the design, change the design first through a [decision record](architecture/decisions/README.md).
- [CONTRIBUTING.md](CONTRIBUTING.md) defines branches, commits, pull requests, coding and testing standards. It applies to agents as well as people.
- Organize Go code by domain module under `internal/`, with entry points under `cmd/`. Modules own their tables and expose application services; they never query each other's tables, and cross-module atomicity passes a transaction (`postgres.DBTX`) into the other module's exported function.
- `context.Context` is the first parameter of anything doing I/O. Wrap errors with `%w`; compare with `errors.Is/As`. No panics for expected failures.
- Inject time and ID generation where behavior depends on them. Truncate times to microseconds to match `timestamptz`.
- SQL is parameterized. Keep transactions short; never call a network service or model inside a transaction.
- Store instants as `timestamptz` in UTC. Store user-facing schedules with an IANA time zone.
- Logs use `log/slog` and write to stderr. They contain identifiers and error classes, never secrets or customer content.
- Tests are table-driven, cover failure paths and concurrency, and run against a real PostgreSQL for persistence code. A database test may skip only when its URL is unset, and `COHIVELA_REQUIRE_DB=1` turns that skip into a failure.
- Comments and documentation are in English and explain *why*.
- A new dependency, service or datastore needs a stated reason in the pull request.

## Git workflow

- `main` holds releases only. `develop` is the integration branch and must always pass `make check`.
- Work happens on `feature/<issue-or-work-package>-<slug>` branches created from `develop` (also `fix/`, `docs/`; see CONTRIBUTING §3). They are merged back with `--no-ff` when the work is verified. Releases merge `develop` into `main`.
- Commit small and often. Messages follow Conventional Commits with a module scope, in English and the imperative (`feat(decision): add propose`, `test(task): cover illegal transitions`).

## Commands

| Command | Purpose |
|---|---|
| `make db-up` / `make db-down` | Start or stop local PostgreSQL 18 (Docker Compose) |
| `make check` | Format check, vet, unit tests. Must pass before every commit to `develop` |
| `make test-db` | All tests with `-race`; database tests fail instead of skipping |
| `make build` | Build `./bin/cohivela` |
