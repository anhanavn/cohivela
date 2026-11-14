# Cohivela

**Decisions your coding agents can't forget or silently outlive.**

Cohivela is an open-source decision layer shared by people and coding agents. Every decision records what was chosen, what was rejected and why, who validated it against which version, and when a change means it must be checked again. Agents from any vendor read decisions before they work and can propose new ones. Only accountable humans can accept them.

> [!WARNING]
> **Pre-alpha.** Cohivela is being designed and built in the open. Nothing here is ready for production use, there is no hosted service, and interfaces will change. The [architecture](architecture/README.md) describes where it is going.

---

## The problem

Teams now build software with people and agents from several vendors working on one codebase. Decisions are made in chats, reviews and agent sessions, and then:

- **They get lost.** The next person or agent asks again, or contradicts the answer.
- **They go stale silently.** A decision that was right against last month's API contract is wrong after the contract changes, and nothing says so.
- **Rejected ideas come back.** A fresh agent sees *what* was rejected without *why*, and proposes it again. "Reconsidered" and "forgotten" look the same.

Notes, wikis and ADR files keep the text. They do not know which version a decision was checked against, they do not notice when that version changes, and they cannot tell an agent "this exact idea was rejected, here is why".

## How Cohivela works

```mermaid
flowchart LR
  A["Agent proposes<br/>chosen option +<br/>rejected alternatives"] --> H["Human accepts<br/>the exact revision"]
  H --> V["Human validates<br/>against contract v1"]
  V --> C["Contract v2<br/>is recorded"]
  C --> R["Decision needs<br/>revalidation,<br/>owner is notified"]
  H --> B["Next agent's brief:<br/>decision, rejected options<br/>with reasons, validity"]
  R --> B
```

1. **Capture.** An agent or a person proposes a decision for a subject, such as `contract:reserve-ip`: the chosen option with its rationale, and every alternative that was rejected, each with a reason.
2. **Decide.** A human accepts or rejects that exact revision. The decision is bound to the revision's content hash, so it can never silently apply to edited text. Agent principals cannot decide; in local mode this relies on the operating-system user, and server mode will enforce it with authentication (see the [trust model](architecture/07-cross-cutting.md#71-trust-model)).
3. **Validate.** A human records that the decision holds against specific versions of what it depends on, such as an API contract.
4. **Revalidate.** When a newer version of a dependency is recorded, the decision shows *needs revalidation* and its owner gets exactly one item for that change.
5. **Brief.** An agent starting a task reads a brief with the accepted decisions, the rejected alternatives and their reasons, and the current validity of each.
6. **Catch re-proposals.** If an agent proposes an option that was already rejected without saying what changed, the proposal is flagged as *not acknowledged*. A deliberate reconsideration states what changed and goes to a human again.

### What a brief will look like

*Target output for the first milestone; not implemented yet.*

```text
$ cohivela brief 0193f6c2-…
Task: Add bulk IP reservation endpoint (in_progress)

contract:reserve-ip
  Accepted  rev 3  "Use the async reservation contract (v2-async)"
            accepted by alice on 2026-11-02, hash 9f2c…
  Rejected  v1-sync   "Callers time out under load"            (rev 1, rejected by alice)
            v3-batch  "Needs a queue we do not run yet"        (rev 3 alternative)
  Validity  needs_revalidation
            validated by bob against contract:reserve-ip-api #1 on 2026-11-03
            latest recorded version is #2 (2026-11-09)
  Propose next with --expected-latest-revision 3
```

## Design principles

- **Deterministic authority.** Permissions, state transitions and approvals are enforced in code and in the database schema. Model output and source text are data, never authority.
- **Immutable evidence.** Revisions, decisions and validations are never edited. Corrections are new revisions.
- **Missing is explicit.** No validation is shown as `unknown`, never as current. A missing decision is listed as an omission, not skipped.
- **Independent states.** Accepted, valid, implemented and done are different facts and are shown side by side.
- **Isolation by construction.** Every row and every reference carries its workspace, so data cannot be linked across teams.
- **Boring infrastructure.** One Go binary and PostgreSQL. No Redis, Kafka or vector database.
- **No phoning home.** No telemetry, and the core never sends your content anywhere.

## What Cohivela is not

- Not an issue tracker. Keep yours; Cohivela tasks only anchor decisions and handoffs.
- Not a generic agent memory or vector store.
- Not a transcript recorder. Decisions are captured explicitly.
- Not an AI that approves things. Models may propose; people decide.

## Architecture

One Go binary (`cohivela`) with a CLI, a local MCP server for agents, and later an HTTP API, all calling the same application services over PostgreSQL.

| Read | For |
|---|---|
| [Architecture overview](architecture/README.md) | The design on one page and the reading order |
| [Modules](architecture/02-modules.md) | Components and how they communicate |
| [Domain model](architecture/03-domain-model.md) | Decisions, revisions, validity, tasks, authority |
| [Decision records](architecture/decisions/README.md) | Why the design is the way it is |

## Getting started (development)

Prerequisites: [Go](https://go.dev/dl/) 1.27 or later, Docker with Compose v2, and `make`.

```sh
git clone https://github.com/anhanavn/cohivela.git
cd cohivela
cp .env.example .env      # local development settings
make db-up                # start PostgreSQL 18 in Docker (creates the owner and app roles)
make migrate              # apply the schema to the development database (owner role)
make build                # build ./bin/cohivela
./bin/cohivela doctor     # check that Cohivela can reach the database
make check                # format check, vet and unit tests
make test-db              # all tests, including database tests, with -race
```

Only `doctor` and `migrate up|status` exist today. The domain commands arrive with the first milestone; see the [roadmap](#roadmap).

## Roadmap

Early and subject to change.

| Milestone | Scope | Status |
|---|---|---|
| **M1 Walking skeleton** | Headless core and CLI: workspaces, tasks, decision records with alternatives, exact-revision human decisions, validations, revalidation, briefs, re-proposal flags | In progress |
| **M2 Agent access** | Local MCP server, search, import of existing ADR and spec Markdown | Planned |
| **M3 Durable execution** | Worker, durable jobs, schedules, governed automations | Planned |
| **M4 API and identity** | HTTP API, OIDC, row-level security, delegated agent credentials | Planned |

## Contributing

Cohivela is pre-alpha and the core model is still settling. Issues, questions and design discussion are very welcome: ask in [GitHub Discussions](https://github.com/anhanavn/cohivela/discussions) or open an [issue](https://github.com/anhanavn/cohivela/issues); there is no separate support channel. For code, please open an issue first so we can agree on the approach before you invest time. Read [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow, conventions and the sign-off requirement, and [GOVERNANCE.md](GOVERNANCE.md) for how decisions are made.

Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security

Please do not report security vulnerabilities in public issues. See [SECURITY.md](SECURITY.md).

## License

See [LICENSE](LICENSE).
