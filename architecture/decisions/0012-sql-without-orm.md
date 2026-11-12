# ADR-0012: Hand-written SQL with pgx and embedded migrations

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

The core's guarantees depend on precise SQL: conditional updates, `ON CONFLICT`, composite keys, isolation levels, grants. An abstraction that hides the SQL makes these hard to see and review.

## Decision

- Use `jackc/pgx/v5` directly with parameterized, hand-written SQL in each module's `store.go` and `read.go`.
- Use `pressly/goose` as a library, with SQL migrations embedded in the binary and applied by `cohivela migrate` with the owner role.
- Map database errors to domain error kinds in two places only: each module maps its own **named constraints** in its `store.go`, and `platform/postgres` holds the **fallback** by SQLSTATE for anything unnamed ([data model §4.9](../04-data-model.md#49-mapping-database-errors)).
- Re-evaluate a query generator (`sqlc`) after three modules have hand-written stores.

## Consequences

- Every query is visible in review next to the invariant it implements.
- More boilerplate for scanning rows; acceptable at this size.
- The binary can migrate any database it can reach with the owner role, with no external tool.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| An ORM (e.g. GORM, ent) | Hides locking and conflict semantics; encourages last-writer-wins updates | — |
| `sqlc` from the start | One more tool before the patterns settle | After three hand-written stores |
| `database/sql` with a generic driver | Loses PostgreSQL-specific types and error detail | — |
| External migration tool | Another artifact to install; migrations drift from code | — |
