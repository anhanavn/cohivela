# 1. Overview

## 1.1 Problem

Teams build software with people and coding agents from several vendors working on one codebase. Decisions are made in chats, reviews and agent sessions, and then:

- **they get lost**, so the next person or agent asks again or contradicts the answer;
- **they go stale silently**, because a decision checked against last month's contract is wrong after the contract changes, and nothing says so;
- **rejected ideas come back**, because a fresh agent sees what was rejected without why, so "reconsidered" and "forgotten" look the same.

## 1.2 Goals

| ID | Goal | How the design meets it |
|---|---|---|
| G1 | A decision keeps the chosen option **and** the rejected alternatives with reasons | Alternatives are rows, not prose ([domain model](03-domain-model.md#32-decision-records-and-revisions)) |
| G2 | Only an accountable human can accept or reject, and the approval is bound to exactly what was read | Human decisions reference revision number **and** content hash through a composite key, and only `human` principals can be deciders ([data model](04-data-model.md#44-decision-module)). Who acts as a principal is verified only in server mode ([trust model](07-cross-cutting.md#71-trust-model)) |
| G3 | A decision shows when it must be checked again | Declared dependencies, recorded versions and validations; validity is derived, never typed in ([domain model](03-domain-model.md#34-validity-and-revalidation)) |
| G4 | A returning idea is visibly *reconsidered* or *not acknowledged* | Option keys are compared within a decision subject at proposal time ([domain model](03-domain-model.md#33-re-proposals-and-reconsideration)) |
| G5 | Agents from any vendor read the same decisions | `cohivela mcp`, an MCP server that is a client of the HTTP API, like the CLI's remote mode (*not built*) ([interfaces](06-interfaces.md)) |
| G6 | One team's data can never be linked to another team's | `workspace_id` in every tenant key and every foreign key ([cross-cutting](07-cross-cutting.md#72-tenant-isolation)) |
| G7 | A small team can run it | One binary and one PostgreSQL database |

## 1.3 Non-goals

Cohivela is deliberately **not**:

- an issue tracker. Tasks exist only as the unit that decisions and handoffs attach to; teams keep their tracker;
- a generic memory store or vector database for agents;
- a passive recorder of chats or agent transcripts. Capture is explicit;
- a workflow builder;
- an AI that approves anything. Models may draft proposals; humans decide.

## 1.4 Quality attributes, in priority order

When two attributes conflict, the higher one wins.

1. **Correctness of authority and history.** A wrong "accepted" or a lost rejection reason is worse than downtime.
2. **Tenant isolation and confidentiality.** Cross-workspace links are impossible by schema; reads are filtered in code and by row-level security, in every mode.
3. **Explainability.** Every derived state can be traced to the rows it was derived from.
4. **Operability for small teams.** One binary, one database, predictable migrations, no background magic in the headless core.
5. **Evolvability.** Module boundaries allow later extraction, but nothing is extracted before a measured need.
6. **Performance.** The pilot target is small (tens of users, thousands of decisions). Correctness tests take priority over throughput tests.

## 1.5 System context

```mermaid
flowchart TB
  human["Human<br/>engineer, reviewer, owner"]
  agent["Coding agent<br/>Claude Code, Codex, Copilot, Cursor, …"]
  dashboard["Web dashboard<br/>(separate project, later)"]
  repo["Repository files<br/>ADR / spec Markdown (import, M2)"]

  cohivela["Cohivela core"]
  pg[("PostgreSQL 18")]
  idp["OIDC identity provider<br/>(1.0)"]

  human -- "CLI: create, accept, reject, validate, record versions" --> cohivela
  agent -- "MCP: read briefs, propose (search comes later)" --> cohivela
  dashboard -- "HTTP API (1.0)" --> cohivela
  repo -- "import as candidates (M2)" --> cohivela
  cohivela --> pg
  cohivela -. "token validation (1.0)" .-> idp
```

The core has **no outbound network effect** in M1 and M2. It does not send messages, call models or write to other systems. That keeps invariant 8 trivially satisfied until the worker arrives in M3.

## 1.6 Runtime shape

Cohivela ships as **one binary**, `cohivela`, with subcommands. Each subcommand is a different entry point into the same code:

| Subcommand | Process kind | Milestone |
|---|---|---|
| `cohivela doctor` | Short-lived: checks configuration and database reachability | M1 (exists) |
| `cohivela migrate` | Short-lived: applies schema migrations with the owner role | M1 |
| `cohivela <noun> <verb>` | Short-lived: one domain operation per invocation (see [interfaces](06-interfaces.md#61-cli)) | M1 |
| `cohivela mcp` | Long-lived over stdio, bound to one agent token; a client of `cohivela serve` | 1.0 (designed) |
| `cohivela worker` | Long-lived: leased jobs, schedules, outbox | M3 |
| `cohivela serve` | Long-lived: HTTP API ([§9](09-server-mode.md)) | 1.0 (being built) |

**Why one binary:** a self-hosting team installs one artifact, versions cannot drift between processes, and the CLI used in development is the same code the server runs. Separate binaries can be produced later from the same packages if packaging requires it ([ADR-0002](decisions/0002-modular-monolith-single-binary.md)).

## 1.7 Deployment shapes

```mermaid
flowchart LR
  subgraph dev["Local development (today)"]
    cli["cohivela CLI"] --> pgd[("postgres:18<br/>Docker Compose")]
  end

  subgraph selfhost["Self-hosted team (1.0, designed)"]
    serve["cohivela serve"] --> pgs[("PostgreSQL")]
    worker["cohivela worker"] --> pgs
    agents["Agents: cohivela mcp (stdio)"] --> serve
    browser["Dashboard"] --> serve
  end
```

The database roles differ by entry point ([cross-cutting](07-cross-cutting.md#71-trust-model)): `migrate` uses the owner role, everything else uses the application role; `cohivela mcp` holds no database credentials.

## 1.8 Technology

| Concern | Choice | Reason |
|---|---|---|
| Language | Go (latest stable) | Single static binary, strong standard library, simple concurrency |
| Database | PostgreSQL 18 | Transactions, constraints and row locks carry most of the invariants ([ADR-0003](decisions/0003-postgresql-only-datastore.md)) |
| Driver | `jackc/pgx/v5` | Native PostgreSQL types, pooling, good error detail |
| Migrations | `pressly/goose`, embedded in the binary | Migrations ship with the code that needs them ([ADR-0012](decisions/0012-sql-without-orm.md)) |
| IDs | UUIDv7 from `google/uuid` | Time-ordered, generated in Go so domain code stays testable ([ADR-0008](decisions/0008-uuidv7-generated-in-go.md)) |
| Logging | `log/slog` to stderr | Standard library; stdout stays free for command output and MCP |
| HTTP | Standard library `net/http` (1.0) | Routing in Go 1.22+ is sufficient |
| OIDC | `coreos/go-oidc/v3`, imported by adapters only (`adapter/httpapi` and `adapter/login`; 1.0), and `golang.org/x/oauth2`, imported by `adapter/login` only | Verifying ID tokens against the issuer's key set is security-critical and the standard library does not cover it; `oauth2` builds the authorization URL and sends the token request of the CLI's login ([ADR-0014](decisions/0014-server-mode-identity.md)) |
| MCP | Official Go SDK behind an adapter (1.0, designed) | Protocol changes stay out of the domain |

Any new dependency, service or datastore needs a stated reason in the pull request, and a new datastore needs a decision record.
