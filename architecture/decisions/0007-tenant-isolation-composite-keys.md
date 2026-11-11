# ADR-0007: Tenant isolation through composite keys

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

Workspaces must never see or link each other's data. A global UUID foreign key lets a row in workspace A reference a row in workspace B if any code path forgets a filter.

## Decision

- Every tenant-owned table has `workspace_id`.
- Aggregate roots have `PRIMARY KEY (id)` and `UNIQUE (workspace_id, id)`; every foreign key between tenant tables is `(workspace_id, …)`.
- Every store function takes the workspace explicitly; cross-workspace targets are reported as `not_found`.
- Row-level security keyed on `workspace_id` is added before multi-user HTTP access, as a second layer, and tested under the application role.

## Consequences

- Cross-workspace links are rejected by the database even if code is wrong.
- Keys and indexes are wider; acceptable.
- Every module has at least one cross-workspace negative test.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Single-column foreign keys plus code filters | A single forgotten filter breaks isolation | — |
| Schema or database per tenant | Migration and operations cost multiplied by tenants | A deployment requires physical separation between workspaces |
| RLS only | Policies are easy to disable for the owner role and do not stop cross-tenant links | — |
