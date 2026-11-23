# Contributing to Cohivela

Thank you for considering a contribution. This guide explains how work flows through the project, the conventions every change follows, and what a reviewer will check. It is deliberately strict: Cohivela's value is that people can trust its records, and that starts with how its own code is built.

## Contents

1. [Before you start](#1-before-you-start)
2. [Development setup](#2-development-setup)
3. [Branches](#3-branches)
4. [Commits](#4-commits)
5. [Pull requests](#5-pull-requests)
6. [Coding standards](#6-coding-standards)
7. [Testing](#7-testing)
8. [Changes that need extra care](#8-changes-that-need-extra-care)
9. [Developer Certificate of Origin](#9-developer-certificate-of-origin)
10. [Releases](#10-releases)

## 1. Before you start

- **Read the design.** Start with [architecture/README.md](architecture/README.md). The design invariants listed there are binding.
- **Open an issue first** for anything beyond a typo or an obvious bug fix. The project is pre-alpha; agreeing on the approach first saves everyone time.
- **Security issues** go through [SECURITY.md](SECURITY.md), never a public issue.
- **Be kind.** The [Code of Conduct](CODE_OF_CONDUCT.md) applies everywhere the project lives.

Good first contributions: documentation fixes, test cases for documented behavior, and issues labeled `good first issue`.

## 2. Development setup

### Prerequisites

| Tool | Version |
|---|---|
| Go | The version in `go.mod` or later (currently 1.27.4) |
| Docker | With Compose v2 |
| make | Any recent GNU make |

### First run

```sh
cp .env.example .env    # local settings; .env is gitignored
make db-up              # PostgreSQL 18 on 127.0.0.1:55432
make migrate            # apply the schema with the owner role
make check              # must pass before you start
make test-db            # must pass, not skip (make test-integration and make test-e2e run its two halves)
```

### Make targets

| Target | What it does |
|---|---|
| `make db-up` / `make db-down` | Start or stop the local database |
| `make db-reset` | **Destroys local data** and starts a fresh database (the init script creates the roles again) |
| `make migrate` | Apply pending migrations to the development database with the owner role |
| `make fmt` | Format all Go code |
| `make check` | Format check, `go vet`, unit tests. Must pass on every commit to `develop` |
| `make test-db` | Migrate the test database with the owner role, then run all tests including database tests, with `-race`; database tests fail instead of skipping |
| `make test-unit` | The same as `make test`: unit tests only |
| `make test-integration` | Migrate the test database, then the module and CLI tests (`internal/...`, `cmd/...`) |
| `make test-e2e` | Migrate the test database, then the end-to-end scenario (`test/e2e`) |
| `make build` | Build `./bin/cohivela` |

### Repository layout

```
cmd/cohivela/        entry point
internal/            all Go code; see architecture/02-modules.md
test/e2e/            end-to-end scenarios through the CLI and over the HTTP API
.github/             CI workflow, issue and pull request templates
architecture/        design documents and decision records
conventions/         binding engineering and review conventions, with rule IDs
.claude/agents/      instructions for the project's AI agents, including reviewers
deploy/dev/          local development database setup
```

## 3. Branches

| Branch | Purpose | Rules |
|---|---|---|
| `main` | Released code only | Every merge is a release and is tagged `vMAJOR.MINOR.PATCH`. No direct commits |
| `develop` | Integration branch | Always passes `make check` and `make test-db`. No direct commits; changes arrive by a reviewed pull request or by a reviewed local merge, pushed by a maintainer or by an agent under the maintainers' standing authorization (§5) |
| `feature/<issue>-<slug>` | New behavior | Branched from `develop`, e.g. `feature/42-decision-propose`; `feature/<slug>` when there is no issue. Branch and merge names never carry internal planning IDs |
| `fix/<issue>-<slug>` | Bug fixes | Branched from `develop` |
| `docs/<slug>` | Documentation only | Branched from `develop` |
| `release/vX.Y.Z` | Release preparation | Branched from `develop`, merged into `main` and back into `develop` |
| `hotfix/vX.Y.Z` | Urgent fix to a release | Branched from `main`, merged into `main` and `develop` |

Keep a branch focused on one issue. Rebase on `develop` while the pull request is open; a branch merges with a merge commit (`--no-ff`) so each feature stays visible as one unit in history.

## 4. Commits

We follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).

```
<type>(<scope>): <summary in the imperative, lower case, no period>

<body: why the change is needed and what it does, wrapped at 72 columns>

Refs: #<issue>
Signed-off-by: Your Name <you@example.com>
```

| Type | Use for |
|---|---|
| `feat` | New user-visible behavior |
| `fix` | A bug fix |
| `test` | Adding or correcting tests only |
| `refactor` | Code change with no behavior change |
| `perf` | Performance improvement |
| `docs` | Documentation only |
| `build` | Build system, dependencies, Makefile |
| `ci` | Continuous integration |
| `chore` | Anything else that does not touch behavior |

- **Scope** is the module or area: `decision`, `validity`, `task`, `tenancy`, `brief`, `cli`, `mcp`, `postgres`, `migrations`, `build`, `architecture`, `conventions`, `agents`. The scope may be omitted for a change that spans several areas, e.g. `chore: remove stale references`.
- **Summary** is at most 72 characters, imperative: "add expected-revision check", not "added" or "adds".
- **Body** explains *why*. The diff already shows *what*.
- A breaking change adds `!` after the type or scope and a `BREAKING CHANGE:` footer.
- Every commit is **signed off** (§9). Use `git commit -s`.
- Commit small and often. Each commit should build and pass `make check`.

## 5. Pull requests

1. Target `develop` (or `main` only for a `hotfix/*`).
2. Fill in the pull request template completely, including **real command output** for `make check` and, if you touched persistence, `make test-db`. Output that was not actually run is not evidence.
3. Keep it small: one concern, ideally under 400 changed lines excluding generated files and tests.
4. Link the issue (`Closes #123`).
5. A pull request that changes behavior updates the relevant document in `architecture/` and adds a line to `CHANGELOG.md` under *Unreleased*.

### Review

The review process is defined in [conventions/review.md](conventions/review.md): who reviews which change, the order in which reviewers look, how findings cite rule IDs, the [severity scale](conventions/README.md#severity), the verdict and the merge criteria. People and review agents follow it alike.

- Every pull request needs the reviews the [role map](conventions/review.md#proc--when-reviews-happen-and-who-reviews) requires and approval from at least one maintainer. A passing CI run of `.github/workflows/ci.yml` is also required. It runs on every push to `main`, `develop` and the `feature/`, `fix/` and `docs/` branches of this repository, on the head commit pushed, which is the run [criterion 8](conventions/review.md#verdict--verdict-and-merge-criteria) counts for a local merge. A pull request has its own `pull_request` run, so a branch with an open pull request has a run for each. Branches with other names (`release/`, `hotfix/`) and forks get only the pull request run.
- Reviewers apply the lenses in the order of [review.md](conventions/review.md#order--review-order), starting with invariants and authority, tenant isolation, concurrency and idempotency, and errors, and post each review in the report format it defines.
- Reviewers comment on the code, never on the person. Authors respond to every comment, either with a change or a reason.
- Changes listed in §8 link an accepted decision record; maintainer sign-off does not replace it ([DOC-ADR-02](conventions/documentation.md#adr--architecture-decision-records)).

### Local merge

Instead of a merged pull request, a branch may reach `develop` through a local `--no-ff` merge, made by a maintainer or by an agent working for one. A maintainer pushes it, or an agent does under the maintainers' [standing authorization](GOVERNANCE.md#standing-authorization-for-agents), which also lets an agent push `feature/`, `fix/` and `docs/` branches. Only a maintainer pushes `main`, a release, a tag, a force-push, a branch of this repository with another name or a merge the authorization does not cover (REV-PROC-07). The same reviews and merge criteria apply ([REV-PROC-01, REV-PROC-07, REV-PROC-08](conventions/review.md#proc--when-reviews-happen-and-who-reviews)):

- the feature branch is pushed and its CI run passes on the head commit before the merge is made;
- the merge is made only on a head commit whose required reviews meet every merge criterion except the maintainer's approval;
- the merge commit message body carries, verbatim, the final report of each required reviewer;
- the merge reaches `main` only when a maintainer who read those reviews pushes it, and `develop` only when such a maintainer pushes it or an agent does under the standing authorization, which is the maintainer's approval and does not mean a maintainer read the reviews. A later commit needs a new review first ([REV-VERDICT-03](conventions/review.md#verdict--verdict-and-merge-criteria)).

## 6. Coding standards

The rules for code, SQL, tests and documents live in [`conventions/`](conventions/README.md), which is binding. Each rule has a stable ID (for example `GO-ERR-02`) and a default severity, and reviews cite those IDs. This section is only a summary: where it and a convention differ, the convention wins, and where a convention and `architecture/` differ, the architecture wins.

| Document | Covers |
|---|---|
| [Go](conventions/go.md) (`GO-`) | Package layout and module boundaries, naming, service contracts, errors, context, concurrency, time and IDs, logging, CLI, security, comments, dependencies, formatting |
| [SQL and migrations](conventions/sql.md) (`SQL-`) | Schema, tenant keys, queries, transactions, locks and idempotency, database errors, roles and grants, migrations, indexes |
| [Testing](conventions/testing.md) (`TEST-`) | See §7 |
| [Documentation](conventions/documentation.md) (`DOC-`) | See *Documentation* below |
| [Review](conventions/review.md) (`REV-`) | See §5 |

### Go

Code is `gofmt` and `go vet` clean (`make check`) and follows the module boundaries in [architecture/02-modules.md](architecture/02-modules.md). The rules most often missed: `context.Context` first for I/O, errors wrapped with `%w`, time and IDs injected, and no content or secrets in logs. See [conventions/go.md](conventions/go.md).

### SQL

SQL text is constant and takes values only as parameters, every query on a tenant table filters by `workspace_id`, versioned rows change only by a conditional update on the expected revision, and transactions stay short with no network or model call inside. See [conventions/sql.md](conventions/sql.md) and the [data model](architecture/04-data-model.md).

### Documentation

Documentation is a first-class deliverable: the design is written before the code, and a change is not done until the documents describe it accurately. A change to behavior, interfaces or design updates the affected `architecture/` pages, the glossary, the README and `CHANGELOG.md` in the same pull request. Documents state only what is true and verified, label planned work, and are reviewed with the same care as code. The rules (what lives where, keeping documents in sync, truth, ADRs, style and nothing private in public files) are in [conventions/documentation.md](conventions/documentation.md).

## 7. Testing

Tests are table-driven and cover failure paths, concurrency and cross-workspace access, not only the happy path. Persistence code is tested against real PostgreSQL, never mocks. A database test may skip only when `COHIVELA_TEST_DATABASE_URL` is unset; `make test-db` sets `COHIVELA_REQUIRE_DB=1`, which turns a skip into a failure. A bug fix starts with a test that fails without the fix. Every pull request carries real `make check` output, and real `make test-db` output when it touches persistence. The rules are in [conventions/testing.md](conventions/testing.md).

## 8. Changes that need extra care

A change to anything listed under [When to write one](architecture/decisions/README.md#when-to-write-one) needs an accepted [decision record](architecture/decisions/README.md) before it merges, and the pull request links it ([DOC-ADR-01, DOC-ADR-02](conventions/documentation.md#adr--architecture-decision-records)). Maintainer sign-off does not replace the decision record. That list covers:

- any [design invariant](architecture/README.md#design-invariants);
- a module boundary, table ownership or the communication rules;
- an immutable table, a key, an authority rule or a database role;
- a public interface contract (CLI, MCP, HTTP, exit codes, JSON shapes);
- a new datastore, service or framework-level dependency.

### Adding a migration

- New file under the migrations directory, named `NNNNN_<module>_<change>.sql`, one module per migration.
- Never edit a migration that has been merged to `develop`. Fix forward with a new one.
- Include grants for new tables and a negative test for each new constraint.
- Breaking schema changes follow expand → migrate → contract across releases.

### Adding a dependency

State in the pull request: what it does, why the standard library is not enough, its license, and its maintenance state. Prefer no dependency.

## 9. Developer Certificate of Origin

Cohivela uses the [Developer Certificate of Origin 1.1](https://developercertificate.org/) (DCO) instead of a contributor license agreement. By adding a `Signed-off-by` line to a commit, you certify that you wrote the change or otherwise have the right to submit it under the project's license.

```sh
git commit -s -m "fix(task): reject transition from a cancelled task"
```

The sign-off must use your real name and an email you can be reached at. Pull requests with unsigned commits cannot be merged. To fix the last commit: `git commit --amend -s --no-edit`. Contributions are licensed to the project under the same license as the project ([LICENSE](LICENSE)).

## 10. Releases

- Versions follow [Semantic Versioning](https://semver.org/). Before 1.0, minor versions may contain breaking changes; they are always listed in the changelog.
- `CHANGELOG.md` follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Every user-visible change adds a line under *Unreleased* in the same pull request.
- A release is cut by a maintainer: `release/vX.Y.Z` from `develop` → changelog finalized → merged into `main` with a tag → merged back into `develop`.
