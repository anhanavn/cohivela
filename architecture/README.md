# Cohivela architecture

This folder is the design of the Cohivela core: what the parts are, what each part owns, and how the parts talk to each other. Code follows this design. When the code needs to differ, the design changes first, through an [architecture decision record](decisions/README.md).

> **Status: pre-1.0.** The headless core and the CLI in local mode are built; server mode ([§9](09-server-mode.md)) is being built: row-level security, credentials, `cohivela serve` with every route of its HTTP API, OIDC ID-token verification and step-up exist, and so does the CLI's remote mode, with an agent or service token or with a person's login (`cohivela login`, `logout`, the stored login and step-up); MCP, the operations work of §9.7, and removing and listing identities (§9.9) do not. Sections marked *planned* describe a later milestone and may change before that work starts.

## Reading order

| # | Document | Read it to learn |
|---|---|---|
| 1 | [Overview](01-overview.md) | Goals, non-goals, quality attributes, system context, runtime shapes |
| 2 | [Modules](02-modules.md) | The components, layering, dependency rules and how modules communicate |
| 3 | [Domain model](03-domain-model.md) | Decision records, revisions, human decisions, validity, tasks; states and authority |
| 4 | [Data model](04-data-model.md) | Tables, keys, ownership and migration rules |
| 5 | [Key flows](05-flows.md) | Step-by-step sequences for the operations that matter most |
| 6 | [Interfaces](06-interfaces.md) | CLI, MCP and HTTP surfaces, the error model and exit codes |
| 7 | [Cross-cutting concerns](07-cross-cutting.md) | Trust model, tenancy, concurrency, idempotency, hashing, time, configuration, logging, testing |
| 8 | [System design: high level to low level](08-system-design.md) | The system at four zoom levels (context, containers, components, deployment), plus low-level views: packages, types, request lifecycle, transactions, errors. State machines are linked from their defining pages |
| 9 | [Server mode](09-server-mode.md) | How 1.0 enforces "only humans decide": the server, OIDC logins, agent tokens, row-level security, clients and operations *(being built: everything but MCP, the operations work of §9.7, and removing and listing identities (§9.9) exists)* |
| — | [Glossary](glossary.md) | Every domain term, defined once |
| — | [Decision records](decisions/README.md) | Why the design is the way it is, and what was rejected |

## The design in one page

**Cohivela is a decision layer shared by people and coding agents.** A *decision record* holds one question, for example "Which contract does the IP reservation API follow?". Agents and people *propose* answers as immutable *revisions*. Each revision names the chosen option and the rejected *alternatives*, each with a reason. Only a human can *accept* or *reject* a revision, and that human decision is bound to the exact revision and its content hash.

A decision can declare the *dependencies* it relies on, such as `contract:reserve-ip`. When a human *validates* the decision, the validation records which version of each dependency was checked. When someone records a newer version of a dependency, the decision is derived as *needs revalidation* and one *revalidation item* is routed to its owner.

A *task* lists the decision subjects it depends on. An agent starting the task reads a *brief*: the accepted decisions, the rejected alternatives with their reasons, any pending proposals and the current validity of each decision. If an agent proposes an option that was already rejected without saying what changed, the proposal is flagged as *not acknowledged*.

```mermaid
flowchart LR
  human["Human<br/>(CLI today, dashboard later)"]
  agent["Coding agent<br/>(any vendor)"]

  subgraph core["Cohivela core (one Go binary)"]
    adapters["Adapters<br/>CLI · MCP · HTTP"]
    services["Application services<br/>tenancy · task · decision · validity · brief"]
    platform["Platform<br/>postgres · ids · clock · hashing · idempotency · errors"]
  end

  db[("PostgreSQL<br/>system of record")]

  human --> adapters
  agent -- "MCP: read briefs, propose" --> adapters
  adapters --> services
  services --> platform
  platform --> db
```

**Shape:** one Go binary with subcommands, one PostgreSQL database, no other infrastructure. Modules live in one codebase, own their tables and call each other in-process. Every interface (CLI, MCP, HTTP) calls the same application services, so rules are enforced once.

## Design invariants

These rules are binding. Changing one requires a decision record, never just a code change.

1. **Authority is deterministic.** Permissions, state transitions and human decisions are enforced in code. Model output and source text are data: they may propose, but never grant rights or approve.
2. **Revisions are immutable** and carry provenance. Corrections create new revisions.
3. **Independent states stay independent.** Knowledge status, lifecycle, validity, implementation, task state and run outcome are separate facts and are never merged into one badge.
4. **Human decisions bind** an exact revision and content hash. A new revision needs a new decision. Expiry never means approval.
5. **Missing data is explicit.** No validation is `unknown`, never `current`. An unavailable source is not zero.
6. **Tenant isolation is structural.** Every tenant-owned row carries `workspace_id`, and references between tenant rows include it.
7. **Mutations use expected revisions and scoped idempotency keys.** No last-writer-wins.
8. **External effects go through an intent record** and unknown outcomes are reconciled before any retry. *(Applies from the first external effect; the headless core has none.)*
9. **Derived content respects source permissions.** Summaries, counts and titles never reveal what the reader cannot read at the source.

## Milestones covered

| Milestone | Scope in this design |
|---|---|
| M1 Walking skeleton (headless) | Tenancy, tasks, decision records, human decisions, validity and revalidation, briefs, CLI |
| 1.0 Server mode *(being built; row-level security, credentials, `cohivela serve` with every route of the HTTP API, OIDC ID-token verification and step-up exist, and so does the CLI's remote mode, with an agent or service token or with a person's login; MCP does not)* | `cohivela serve`, HTTP API v1, OIDC with step-up, issued agent tokens, row-level security, CLI remote mode, MCP as an API client ([§9](09-server-mode.md)) |
| M2 Agent access *(after 1.0)* | Lexical search, listing tools, Markdown import as candidates |
| M3 Durable execution *(planned)* | Worker, leased jobs, outbox, schedules |
| Web dashboard *(separate project)* | Built on the public API of 1.0 |
