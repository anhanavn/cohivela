# CLAUDE.md

Guidance for Claude Code (and humans) working in this repository.

## Project

Cohivela is a decision layer shared by people and coding agents. A *decision record* holds one question. Agents and people propose answers as immutable *revisions*, each naming the chosen option and the rejected alternatives with reasons. Only a human accepts or rejects a revision, bound to that exact revision and its content hash. A human *validation* records which version of each declared dependency was checked; a newer dependency version derives the decision as *needs revalidation*. An agent starting a *task* reads a *brief* of the decisions it depends on. The full summary is [The design in one page](architecture/README.md#the-design-in-one-page); terms are defined in the [glossary](architecture/glossary.md).

The project is **pre-1.0**. Milestones ([architecture/README.md](architecture/README.md#milestones-covered)): M1 headless core and CLI *(built, local mode)*; 1.0 server mode: HTTP API, OIDC with step-up, agent tokens, row-level security, MCP *(in progress: row-level security, credentials, `serve` with every HTTP route, OIDC ID-token verification and step-up built, and the CLI's remote mode with agent and service tokens or a person's login (`login`, `logout`, step-up); not built yet: MCP, removing and listing identities, the operations work and the architecture tests; [architecture/09-server-mode.md](architecture/09-server-mode.md))*; search, import and the worker come later.

## Stack

- **Core:** one Go module and one binary, `cohivela`, with a subcommand per entry point; a modular monolith ([ADR-0002](architecture/decisions/0002-modular-monolith-single-binary.md)).
- **Storage:** PostgreSQL is the system of record and the only datastore ([ADR-0003](architecture/decisions/0003-postgresql-only-datastore.md)).
- **No model calls in the core** ([ADR-0013](architecture/decisions/0013-no-model-calls-in-the-core.md)).
- **Dashboard:** a separate project built later on the public HTTP API of 1.0.

## Design invariants

The nine [design invariants](architecture/README.md#design-invariants) are binding; read them before writing code. Changing one requires a decision record, never just a code change. They are not restated here so that there is only one wording.

## Engineering conventions

- **The conventions in [`conventions/`](conventions/README.md) are binding**: the [index](conventions/README.md) (rule IDs and severity scale), [Go](conventions/go.md), [SQL and migrations](conventions/sql.md), [testing](conventions/testing.md), [documentation](conventions/documentation.md) and [review](conventions/review.md). Every review, by a person or an agent, follows [conventions/review.md](conventions/review.md): its role map, lens order, finding format with rule IDs, severity, verdict and report template. Where a convention and `architecture/` disagree, the architecture wins; the bullets below only summarize, and the conventions win over them.
- **The design in [`architecture/`](architecture/README.md) is binding.** Read the overview, [modules](architecture/02-modules.md) and [domain model](architecture/03-domain-model.md) before writing code. If code must differ from the design, change the design first through a [decision record](architecture/decisions/README.md).
- **Documentation first.** Design is written and reviewed before code. Every change that alters behavior, interfaces or design updates the documents [DOC-SYNC-01](conventions/documentation.md#sync--keeping-documents-true) lists in the same branch. Documents state only what is true and get an independent review (the `solution-architect` agent for `architecture/` and ADRs, `code-reviewer` otherwise) before they are merged into `develop` ([REV-PROC-01](conventions/review.md#proc--when-reviews-happen-and-who-reviews)).
- [CONTRIBUTING.md](CONTRIBUTING.md) defines the workflow: setup, branches, commits, pull requests and releases. It applies to agents as well as people.
- Rules most often missed, each defined in the conventions: module boundaries and table ownership (GO-LAYOUT-, SQL-QRY-04); `context.Context` first for I/O (GO-CTX-01); errors wrapped with `%w` and inspected with `errors.Is/As` (GO-ERR-01, GO-ERR-03); injected clock and IDs, UTC truncated to microseconds (GO-TIME-01, GO-TIME-02); parameterized SQL scoped to the workspace and no external call inside a transaction (SQL-QRY-01, SQL-QRY-02, SQL-TX-03); no content or secrets in logs or errors (GO-LOG-02, GO-SEC-01); real PostgreSQL for persistence tests, which skip only when their URL is unset (TEST-DB-01, TEST-DB-02); a justified dependency (GO-DEP-01).

## Git workflow

- `main` holds releases only. `develop` is the integration branch and always passes `make check` and `make test-db`; nobody commits to it directly.
- Work happens on `feature/<issue>-<slug>` (or `feature/<slug>`) branches created from `develop` (also `fix/`, `docs/`; see CONTRIBUTING §3). They are merged back with `--no-ff` only when a CI run passes on the pushed feature branch's head commit and the required reviews meet every other merge criterion of [conventions/review.md](conventions/review.md) except the maintainer's approval. A maintainer pushes the merge, or an agent does under the maintainers' [standing authorization](GOVERNANCE.md#standing-authorization-for-agents), which also covers pushing `feature/`, `fix/` and `docs/` branches; an agent's verdict is never an approval, and only a maintainer pushes `main`, releases, tags, force-pushes and merges the authorization does not cover (REV-PROC-07, REV-PROC-08). Releases merge `develop` into `main`.
- Commit small and often. Messages follow Conventional Commits with a module scope, in English and the imperative (`feat(decision): add propose`, `test(task): cover illegal transitions`).

## Commands

| Command | Purpose |
|---|---|
| `make db-up` / `make db-down` | Start or stop local PostgreSQL 18 (Docker Compose) |
| `make migrate` | Apply pending migrations to the development database (owner role) |
| `make check` | Format check, vet, unit tests. Must pass on every commit |
| `make test-db` | Migrate the test database, then all tests with `-race`; database tests fail instead of skipping |
| `make test-integration` / `make test-e2e` | The two halves of `make test-db`: module and CLI tests, or the end-to-end scenario |
| `make build` | Build `./bin/cohivela` |

When you run `cat`, send its output to a file outside the repository and show only the lines that matter (for example with `grep` or `sed -n`).
