# ADR-0015: Row-level security keyed on the transaction's workspace

- **Status:** Accepted
- **Date:** 2026-11-14
- **Deciders:** maintainers (accepted with the server-mode design, 2026-11-14)

## Context

Tenant isolation rests on composite keys ([ADR-0007](0007-tenant-isolation-composite-keys.md)) and on every query filtering by `workspace_id` (SQL-QRY-02). A missed filter in a read would leak another workspace's rows; review is the only guard. A server reachable by several people makes that a real risk.

## Decision

- Every tenant table enables row-level security with one policy for the application role: rows are visible and writable only where `workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid`. Without the setting, nothing is visible; `NULLIF` covers pooled connections, where an expired transaction-local setting reads as `''`.
- `workspaces` may be read without the setting (slugs are resolved before the workspace is known, in one short transaction of `tenancy`); inserting a workspace requires its ID to be the setting.
- The transaction helpers take the workspace as an explicit argument, reject `uuid.Nil` at run time, and set it, transaction-locally, as the first statement. No context value carries it, so a call without a workspace argument does not compile.
- The owner role keeps bypassing policies, for migrations and maintenance. `cohivela serve` refuses to start with a role that would bypass them (a superuser, `BYPASSRLS`, a table owner or a member of the owner role).

## Consequences

- A query that forgets its workspace filter can no longer return another workspace's rows. Cross-workspace tests then pass on row-level security alone, so the filters themselves are checked by review (SQL-QRY-02); they remain the only layer for owner-role maintenance.
- Every transaction costs one more statement. Every service call site of the helpers changes once.
- Policies are schema objects, so they are created by migrations and tested under the application role. A policy is a declarative constraint built from expressions, not a trigger, rule or stored function, so SQL-SCHEMA-13 allows it; the conventions say so once this ADR is accepted.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| No RLS; rely on filters and review | One missed filter leaks data, and nothing in the database notices | — |
| One database role per workspace | Roles are cluster objects created outside migrations; operations grow with every workspace | Hosting many teams |
| Workspace in a context value | Implicit; a forgotten value is a runtime error, not a compile error | — |
