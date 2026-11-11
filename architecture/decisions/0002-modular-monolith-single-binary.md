# ADR-0002: Modular monolith in a single binary

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

The core enforces invariants that span several concepts in one transaction (a human decision, the record it updates, an idempotency row). The expected users are small teams who may self-host. The project has a very small number of maintainers.

## Decision

The core is one Go module and one binary, `cohivela`, with subcommands for each entry point (`doctor`, `migrate`, domain commands, `mcp`, later `worker` and `serve`). Code is split into modules with strict ownership rules ([ADR-0004](0004-module-boundaries.md)), not into services.

## Consequences

- One transaction model; cross-module atomicity is a function call with a shared transaction.
- One artifact to build, sign, ship and install. The CLI used in development is the server's code.
- Long-running entry points share the same configuration and migrations.
- Modules can be extracted later only if the boundaries are respected now; the architecture test enforces them.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Microservices | Distributed transactions for invariants that need one; operational cost for small teams | A measured need for independent scaling or ownership |
| Separate binaries per entry point | More artifacts, version drift between them, no benefit at this size | Packaging requires a smaller agent-side binary |
