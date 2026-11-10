# Cohivela

**Decisions your AI agents can't forget or silently outlive.**

Every decision in Cohivela records:

- what was rejected, and why;
- who checked it, and against which version;
- when a change means it must be checked again.

Agents from any vendor read decisions over MCP, within each reader's permissions. Cohivela is open source and self-hostable.

> **Status: pre-alpha.** Cohivela is in early design and development. Nothing here is ready for use, there is no hosted service, and everything may change.

## Why

Teams now build software with people and coding agents from several vendors working on the same codebase. Decisions get made in chats, reviews and agent sessions, and then they drift:

- **They get lost.** The next person or agent re-asks the question, or contradicts the answer.
- **They go stale silently.** A decision that was right against last month's API is wrong after a contract change, and nothing says so.
- **Rejected ideas come back.** A fresh agent sees *what* was rejected without *why*, so it proudly proposes it again. "Reconsidered" and "forgotten" look identical.

Cohivela treats a decision like evidence. It has a source, a version and a scope. It records who accepted or rejected it and why, and it shows when it needs to be checked again.

## Concepts

| Concept | What it means |
|---|---|
| **Decision records** | The chosen option, the rejected alternatives with their reasons, an accountable human and the scope. Records are immutable revisions with provenance; corrections create new revisions. |
| **Validation and revalidation** | A record of who checked a decision, when, and against which code/contract version or data window. When a declared dependency changes, the decision is marked *needs revalidation* instead of quietly staying "current". |
| **Reconsidered vs forgotten** | Re-proposing a rejected idea links to the original rejection and states what changed. An unacknowledged re-proposal is visibly flagged. |
| **Agent access** | Agents read briefs and propose decisions over the Model Context Protocol. Agents can propose; only authorized humans can accept or reject an exact revision. |
| **Tasks and handoffs** | Lightweight work items that decisions and handoffs attach to. Cohivela is not a replacement for your issue tracker. |

## Principles

- **Deterministic authority.** Permissions, state transitions and approvals are enforced in code. Model output and source text are data, never authority.
- **Missing is explicit.** An unknown validation is shown as unknown, an unavailable source as unavailable, and a correlation is never presented as a cause.
- **Independent states.** Proposed, accepted, implemented and deployed are different facts.
- **Privacy by default.** Derived summaries never reveal more than their reader may see at the source. No content telemetry.
- **Boring infrastructure.** Go and PostgreSQL. No Redis, Kafka or vector database required.

## Architecture (planned)

- **Core:** Go modular monolith
- **Storage:** PostgreSQL as the system of record, including durable jobs
- **Agent interface:** Model Context Protocol (MCP)
- **Dashboard:** TypeScript (later)

## Roadmap (early; subject to change)

1. **Walking skeleton (headless).** A decision handoff between two agents and a human, built on workspace isolation, immutable revisions, exact-revision human decisions and idempotent writes. Each decision keeps:
   - its rejected alternatives with their reasons;
   - its validation;
   - whether it needs revalidation after a recorded dependency change;
   - a flag when a rejected idea comes back.
2. **Decision continuity for agents.** A local MCP server, search, and import of existing decision documents.
3. **Governed automations.** Durable, scheduled workflows whose outputs carry sources and need exact-revision approval.
4. **API, identity and first screens.**

## Development

Prerequisites: Go 1.27+, Docker with Compose v2. Setup instructions will be added with the first milestone.

## Contributing

The project is not yet accepting code contributions while the core model stabilizes. Contribution guidelines will be published before that changes.

## Security

Please do not report security issues in public issues. A security policy will be published before the first release.

## License

See [LICENSE](LICENSE).
