# ADR-0003: PostgreSQL as the only datastore

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

Most of Cohivela's guarantees are data guarantees: uniqueness of a decision per revision, composite tenant keys, immutable rows, conditional updates. Self-hosting teams want few moving parts. Later needs include durable jobs, full-text search and possibly vector similarity.

## Decision

PostgreSQL (currently 18) is the system of record and the only datastore. Durable jobs use tables with `FOR UPDATE SKIP LOCKED`; search uses PostgreSQL full-text search; vector similarity, if ever needed, starts with an extension inside the same database.

## Consequences

- Invariants can be enforced by constraints and grants, not only by code.
- One backup, one restore, one thing to operate.
- Throughput is bounded by one database; acceptable for the target team size and to be measured before it matters.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Redis for queues or caching | A second system to run and keep consistent; no measured need | A measured latency or throughput problem PostgreSQL cannot meet |
| Kafka or another log broker | Operational cost far above the need | Many independent consumers of a high-volume event stream |
| A graph database for relations | Relations are shallow and bounded; recursive SQL suffices | Traversals that SQL cannot serve within limits |
| A separate vector database | No semantic search in the core yet | Measured recall or latency limits of in-database vectors |
| SQLite for local mode | Weaker concurrency semantics and a second SQL dialect to test | A local-first deployment model is chosen |
