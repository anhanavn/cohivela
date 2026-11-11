# ADR-0004: Module boundaries and in-process communication

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

A monolith stays maintainable only if its parts cannot reach into each other. Go offers packages as the unit of encapsulation. Some operations must be atomic across modules, and some reads must see one consistent snapshot across modules.

## Decision

1. Each domain module is **one Go package** under `internal/` that owns a fixed set of tables.
2. A module may call another module's **exported** functions. It never runs SQL against another module's tables.
3. Cross-module atomicity and consistent reads pass a **transaction** (`postgres.DBTX`) into the other module's exported function. The caller owns the transaction.
4. There is no in-memory event bus. Asynchronous work (M3) uses durable job and outbox rows written in the same transaction.
5. Inside a module, pure rules are plain functions without I/O; the service checks authority and owns transactions; SQL is in `store.go` and `read.go`.
6. These rules are checked by an architecture test (`internal/archtest`).

## Consequences

- Ownership is unambiguous: a table has one writer, one place to look for its invariants.
- Reads across modules go through functions that can later apply permission filtering in one place.
- Splitting a package into `domain`/`app`/`store` subpackages is not required; purity is guaranteed by function signatures and review.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Three packages per module (domain, application, store) | Import ceremony with little additional guarantee at this size | A module exceeds about 3,000 lines or purity violations appear in review |
| In-memory domain events between modules | Hidden control flow; lost on crash; unclear transaction boundaries | Never for state changes; use durable jobs |
| Shared repository layer over all tables | Blurs ownership; any module could write anything | — |
| Transaction carried implicitly in `context.Context` | Hides which calls join a transaction | — |
