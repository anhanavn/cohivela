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
2. **Decide.** A human accepts or rejects that exact revision. The decision is bound to the revision's content hash, so it can never silently apply to edited text. Agent principals cannot decide; in local mode this relies on the operating-system user, and server mode enforces it with authentication, provided agents do not run as the same operating-system user as a person who is logged in ([condition](architecture/09-server-mode.md#91-what-10-guarantees-and-under-which-condition)): over its HTTP API an agent token cannot accept, reject, declare or validate (see the [trust model](architecture/07-cross-cutting.md#71-trust-model); of its clients, the CLI's remote mode, for agents with a token and for people with `cohivela login`, is built, and MCP is not).
3. **Validate.** A human records that the decision holds against specific versions of what it depends on, such as an API contract.
4. **Revalidate.** When a newer version of a dependency is recorded, the decision shows *needs revalidation* and its owner gets exactly one item for that change.
5. **Brief.** An agent starting a task reads a brief with the accepted decisions, the rejected alternatives and their reasons, and the current validity of each.
6. **Catch re-proposals.** If an agent proposes an option that was already rejected without saying what changed, the proposal is flagged as *not acknowledged*. A deliberate reconsideration states what changed and goes to a human again.

### What a brief looks like

Output of the [quickstart](#quickstart) below, after a new version of the contract was recorded:

```text
$ cohivela brief 01a1d867-d678-7985-8109-060c5d2dc9dd --as agent-a
brief for task 01a1d867-d678-7985-8109-060c5d2dc9dd: Add bulk IP reservation
  objective: Reserve many IPs in one call
  generated at 2026-11-14T04:54:06Z

contract:reserve-ip (latest revision 1; propose with --expected-latest-revision 1)
  accepted: revision 1 — v2-async: Asynchronous reservation [written by agent]
    rationale: Callers never block on the allocator
  rejected: v1-sync — Synchronous reservation (revision 1, alternative); reason: callers time out under load [written by agent]
  validity: needs_revalidation (last validation: supported at 2026-11-14); open revalidation items: 1
```

Agents read the same brief as one JSON document with `--json`.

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

One Go binary (`cohivela`) with a CLI and an HTTP API, both calling the same application services over PostgreSQL. In server mode the CLI's remote mode (for agent and service tokens, and for people through `cohivela login`) and an MCP server for agents (not built yet) are clients of the HTTP API, with no database access of their own.

| Read | For |
|---|---|
| [Architecture overview](architecture/README.md) | The design on one page and the reading order |
| [Modules](architecture/02-modules.md) | Components and how they communicate |
| [Domain model](architecture/03-domain-model.md) | Decisions, revisions, validity, tasks, authority |
| [Decision records](architecture/decisions/README.md) | Why the design is the way it is |

## Getting started (development)

Prerequisites: [Go](https://go.dev/dl/) 1.27.4 or later, Docker with Compose v2, and `make`.

```sh
git clone https://github.com/anhanavn/cohivela.git
cd cohivela
cp .env.example .env      # local development settings
make db-up                # start PostgreSQL 18 in Docker (creates the owner and app roles)
make migrate              # apply the schema to the development database (owner role)
make build                # build ./bin/cohivela
./bin/cohivela doctor     # check that Cohivela can reach the database
make check                # format check, vet and unit tests
make test-db              # all tests, including database and end-to-end tests, with -race
```

## Quickstart

The M1 story with the CLI, after the steps above. `set -a; . ./.env; set +a` exports the database URL and `export PATH="$PWD/bin:$PATH"` puts `cohivela` on your path. `--as` picks the acting principal; in local mode **who runs the CLI is not verified** ([trust model](architecture/07-cross-cutting.md#71-trust-model)). When a write that takes an idempotency key gets none, the CLI generates one and prints it on stderr, so a retry can repeat it with `--idempotency-key`.

```sh
export COHIVELA_WORKSPACE=demo COHIVELA_ACTOR=alice
printf 'version: 1\n' > api-v1.yaml && printf 'version: 2\n' > api-v2.yaml   # two versions of a contract
cohivela workspace create demo --name Demo --first-human alice
cohivela principal add agent-a --kind agent

# An agent opens a task that depends on a decision subject, and proposes an answer.
cohivela task create --as agent-a --title "Add bulk IP reservation" --objective "Reserve many IPs in one call" --owner alice
cohivela task subject add <task-id> contract:reserve-ip --as agent-a
cohivela decision propose contract:reserve-ip --as agent-a --owner alice --expected-latest-revision 0 \
  --title "Reservation call style" --context "Callers reserve IPs from many services" \
  --choose "v2-async:Asynchronous reservation" --rationale "Callers never block on the allocator" \
  --alt "v1-sync:Synchronous reservation:callers time out under load"

# A human reviews the exact revision and accepts it by its content hash.
cohivela decision show contract:reserve-ip
cohivela decision accept contract:reserve-ip --revision 1 --hash <content-hash>

# The human declares what the decision depends on and validates it against version 1.
cohivela dependency declare contract:reserve-ip contract:reserve-ip-api
cohivela dependency record contract:reserve-ip-api --label v1 --content-file api-v1.yaml
cohivela validation record contract:reserve-ip --revision 1 --hash <content-hash> --result supported \
  --checked contract:reserve-ip-api=1 --rationale "Checked against v1"

# Version 2 is recorded (never detected); the scan routes one item to the owner.
cohivela dependency record contract:reserve-ip-api --label v2 --content-file api-v2.yaml
cohivela revalidation scan

# The next agent reads the brief, then re-proposes the rejected option without saying why.
cohivela brief <task-id> --as agent-a
cohivela decision propose contract:reserve-ip --as agent-a --expected-latest-revision 1 \
  --title "Back to sync" --context "Simpler" --choose "v1-sync:Synchronous reservation" --rationale "Simpler to operate"
#   FLAG: v1-sync was rejected in revision 1 and this proposal does not acknowledge it (see decision show)
```

`workspace create` also takes `--first-human-issuer` and `--first-human-subject`, which link the first human to an OIDC identity for [server mode](architecture/09-server-mode.md#93-identities-and-credentials); the story above does not need them. `cohivela --help` lists every command. `test/e2e` runs this story, including the deliberate reconsideration, as a test.

### Remote mode with a token

An agent or a script can use a server instead of the database. Set `COHIVELA_SERVER_URL` (`https`, or `http` on a loopback IP literal such as `127.0.0.1`), `COHIVELA_WORKSPACE` and `COHIVELA_TOKEN`, the `chv_` token that a person issued with `token issue`. No database URL is needed, and none is opened.

```sh
export COHIVELA_SERVER_URL=https://cohivela.example.com COHIVELA_WORKSPACE=demo
export COHIVELA_TOKEN=chv_<token>   # a placeholder: the real secret is shown once by `token issue`
cohivela whoami                     # target output: agent-a (agent) in workspace demo
cohivela brief <task-id>
cohivela decision show contract:reserve-ip
```

The commands, flags, text and `--json` documents are the same as in local mode, with the [differences](architecture/09-server-mode.md#answers-and-errors) the design lists. `--as` and `COHIVELA_ACTOR` are usage errors, because the token names the actor, and so are `workspace create`, `migrate`, `doctor` and `serve`, which work on the database. The server refuses an agent token on the commands only a person may run, such as `decision accept`, `decision reject`, `dependency declare` and `validation record`, with `forbidden` (exit code 4). A person logs in instead (below); without `COHIVELA_TOKEN` and without a stored login a command is `unauthenticated` (exit code 6) and sends nothing.

### Log in as a person

A person uses the server through the same CLI with a login at the OIDC provider that the server trusts. `cohivela login` needs `COHIVELA_SERVER_URL` and the issuer and client ID that the server runs with, as `COHIVELA_OIDC_ISSUER` and `COHIVELA_OIDC_CLIENT_ID`, and refuses `COHIVELA_TOKEN`, so leave it unset; the other commands also need `COHIVELA_WORKSPACE`. `COHIVELA_LOGIN_PORT` is optional (below):

```sh
export COHIVELA_SERVER_URL=https://cohivela.example.com COHIVELA_WORKSPACE=demo
export COHIVELA_OIDC_ISSUER=https://idp.example.com COHIVELA_OIDC_CLIENT_ID=<client-id>
cohivela login     # prints a URL on stderr: open it in a browser on this machine
                   # target output: logged in to https://cohivela.example.com, then the issuer and your subject
cohivela whoami    # target output: alice (human) in workspace demo
cohivela logout    # deletes the stored login and revokes its refresh token where the provider can
```

`login` never contacts the Cohivela server, so it also works before the workspace exists and tells a person the `sub` to link (`identity link`, or `--first-human-subject`). The login is kept in `login.json` in the user's configuration directory, private to that user, and is renewed when it is about to expire. It is out of an agent's reach only when agents run under another operating-system account, a container or a VM: an agent running as the same user can use the stored login and, within the step-up window, decide as that person ([§9.1](architecture/09-server-mode.md#91-what-10-guarantees-and-under-which-condition)). Windows has no stored login in 1.0 (`rule=unsupported_platform`): use `COHIVELA_TOKEN` (an agent's or a service's) or WSL. Accepting, rejecting, declaring, validating and the changes of authority need a recent login: when the server says the login is too old, `cohivela` logs the person in again at a terminal and sends the same request once more with the same idempotency key. Without a terminal it exits with code 6 and the person runs `cohivela login` and repeats the command with its key. `COHIVELA_LOGIN_PORT` fixes the port of the browser's callback (`http://127.0.0.1:<port>/callback`) for providers that need it. The provider must accept a public client and that loopback redirect, and return `auth_time`; see the [design](architecture/09-server-mode.md#96-clients) for what it requires and its [limits](architecture/09-server-mode.md#910-known-limits-of-10).

## Roadmap

Early and subject to change. Open work is tracked in [GitHub issues](https://github.com/anhanavn/cohivela/issues); the label `roadmap` marks the larger pieces.

| Milestone | Scope | Status |
|---|---|---|
| **M1 Walking skeleton** | Headless core and CLI: workspaces, tasks, decision records with alternatives, exact-revision human decisions, validations, revalidation, briefs, re-proposal flags | Done (local mode) |
| **1.0 Server mode** | `cohivela serve` with an HTTP API, OIDC logins with step-up for decisions and changes of authority, issued agent tokens, row-level security, the CLI's remote mode and an MCP server for agents ([design](architecture/09-server-mode.md)) | In progress: row-level security, credentials, `cohivela serve` with every route of the HTTP API, OIDC ID-token verification, step-up and the CLI's remote mode with agent and service tokens, `cohivela login`, `logout` and step-up in the CLI done. Not built yet: the MCP server, removing and listing a person's identities, the operations work (the prune command and an operator guide) and the architecture tests |
| **Later: agent access** | Search and listing tools, import of existing ADR and spec Markdown | Planned |
| **Later: durable execution** | Worker, durable jobs, schedules, governed automations | Planned |

## Contributing

Cohivela is pre-alpha and the core model is still settling. Issues, questions and design discussion are very welcome: ask in [GitHub Discussions](https://github.com/anhanavn/cohivela/discussions) or open an [issue](https://github.com/anhanavn/cohivela/issues); there is no separate support channel. For code, please open an issue first so we can agree on the approach before you invest time. Read [CONTRIBUTING.md](CONTRIBUTING.md) for the workflow, conventions and the sign-off requirement, and [GOVERNANCE.md](GOVERNANCE.md) for how decisions are made.

Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security

Please do not report security vulnerabilities in public issues. See [SECURITY.md](SECURITY.md).

## License

See [LICENSE](LICENSE).
