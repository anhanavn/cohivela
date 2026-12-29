# Architecture decision records

An architecture decision record (ADR) captures one significant design decision: the context, the decision, its consequences and the alternatives that were rejected, with reasons. Cohivela is a tool for exactly this kind of record, so the project keeps its own.

## When to write one

Write an ADR before changing any of these:

- a [design invariant](../README.md#design-invariants);
- a module boundary, table ownership or the communication rules;
- an immutable table, a key, an authority rule or a database role;
- a public interface contract (CLI, MCP, HTTP, exit codes, JSON shapes);
- a new datastore, service or framework-level dependency.

Small, reversible choices inside a module do not need one.

## Process

1. Copy [`0000-template.md`](0000-template.md) to the next free number, e.g. `0014-short-title.md`.
2. Set the status to **Proposed** and open a pull request that contains only the ADR, or the ADR plus a spike.
3. Discuss in the pull request. A maintainer merges it as **Accepted**, or closes it with the reason recorded.
4. After the first public release, ADRs are never edited after acceptance except to change their status. (Before it, factual corrections found in review may be made in place, in a commit that says so.) To change a decision, write a new ADR that **supersedes** the old one, and set the old one's status to "Superseded by ADR-NNNN".

## Index

| ADR | Title | Status |
|---|---|---|
| [0001](0001-record-architecture-decisions.md) | Record architecture decisions | Accepted |
| [0002](0002-modular-monolith-single-binary.md) | Modular monolith in a single binary | Accepted |
| [0003](0003-postgresql-only-datastore.md) | PostgreSQL as the only datastore | Accepted |
| [0004](0004-module-boundaries.md) | Module boundaries and in-process communication | Accepted |
| [0005](0005-immutable-revisions-derived-states.md) | Immutable revisions and derived states | Accepted |
| [0006](0006-exact-revision-human-decisions.md) | Human decisions bind an exact revision and content hash | Accepted |
| [0007](0007-tenant-isolation-composite-keys.md) | Tenant isolation through composite keys | Accepted |
| [0008](0008-uuidv7-generated-in-go.md) | UUIDv7 identifiers generated in Go | Accepted |
| [0009](0009-optimistic-concurrency-and-idempotency.md) | Optimistic concurrency and scoped idempotency | Accepted |
| [0010](0010-declared-dependency-revalidation.md) | Revalidation from declared dependencies | Accepted |
| [0011](0011-one-record-per-subject-linear-revisions.md) | One record per subject with linear revisions | Accepted |
| [0012](0012-sql-without-orm.md) | Hand-written SQL with pgx and embedded migrations | Accepted |
| [0013](0013-no-model-calls-in-the-core.md) | No model calls in the core | Accepted |
| [0014](0014-server-mode-identity.md) | Server mode: OIDC with step-up for people, issued tokens for agents, credentials on the server | Accepted; its sentences on clients over HTTPS and on the CLI's egress are superseded by ADR-0019 |
| [0015](0015-row-level-security-by-workspace.md) | Row-level security keyed on the transaction's workspace | Accepted |
| [0016](0016-unauthenticated-error-kind.md) | An `unauthenticated` error kind | Accepted; the first sentence of its message rule is superseded by ADR-0019 |
| [0017](0017-http-api-v1-and-api-clients.md) | HTTP API v1, with the CLI and MCP as its clients | Accepted; its request-field rule is superseded by ADR-0018 |
| [0018](0018-http-request-documents-use-response-field-names.md) | HTTP request documents use the field names of the response documents | Accepted; its sentence on where the remote mode maps flags is superseded by ADR-0019 |
| [0019](0019-cli-remote-mode-mapping-egress-errors.md) | CLI remote mode: where flags are mapped, where the CLI connects, what its login errors say | Accepted |
| [0020](0020-import-rules-for-test-files.md) | Import rules for test files and test helpers | Accepted |
