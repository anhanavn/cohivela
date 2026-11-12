# ADR-0008: UUIDv7 identifiers generated in Go

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

Identifiers should be globally unique, safe to expose, index-friendly and predictable in tests.

## Decision

Aggregate identifiers are UUIDv7, generated in Go by an injected `ids.Generator` (production: `github.com/google/uuid`), and stored as `uuid`.

## Consequences

- Time-ordered keys keep B-tree inserts local.
- Services know an ID before inserting, which simplifies building related rows in one transaction.
- Unit tests of pure code use a deterministic generator and assert exact IDs. Database tests use real UUIDv7, because the shared test database is never truncated; they assert the IDs operations return.
- UUIDv7 embeds a creation timestamp; this is acceptable because creation times are not secret in this domain.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| PostgreSQL `uuidv7()` default | Domain code cannot know the ID before the insert; harder to test | — |
| Random UUIDv4 | Poor index locality | — |
| `bigserial` | Leaks counts across workspaces, needs a round trip, unsafe to expose | — |
