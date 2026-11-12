# ADR-0009: Optimistic concurrency and scoped idempotency

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

People and agents act concurrently and retry after timeouts. Last-writer-wins would silently overwrite a decision; a blind retry could create a duplicate proposal.

## Decision

- Every write to a versioned target carries the **expected revision** and is a conditional update; zero affected rows is `revision_conflict`, carrying the current value.
- Every create carries an **idempotency key**, scoped by `(workspace, principal, operation, key)`. The key is claimed with `INSERT … ON CONFLICT DO NOTHING` **before** the effect, in the same transaction. A replay with the same request hash returns the original result; a different hash returns `idempotency_conflict`.
- Transactions are retried on serialization failures and deadlocks only, at most three attempts in total, and transaction functions contain no network calls.

## Consequences

- Clients must read before they write and handle `revision_conflict` by re-reading.
- Retrying any create is safe.
- Every operation needs a concurrency test with two committing connections.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Pessimistic locks held across user think time | Locks held for minutes; impossible over stateless transports | — |
| Last-writer-wins | Violates the core promise | — |
| Claiming the idempotency key after the effect | A concurrent duplicate fails with a conflict instead of returning the original result | — |
| `SERIALIZABLE` everywhere | Retries on unrelated conflicts; conditional updates already give the needed guarantees | A rule cannot be expressed as a conditional update or constraint |
