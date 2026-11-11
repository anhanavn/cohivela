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
| Go | The version in `go.mod` or later (currently 1.27) |
| Docker | With Compose v2 |
| make | Any recent GNU make |

### First run

```sh
cp .env.example .env    # local settings; .env is gitignored
make db-up              # PostgreSQL 18 on 127.0.0.1:55432
make check              # must pass before you start
make test-db            # must pass, not skip
```

### Make targets

| Target | What it does |
|---|---|
| `make db-up` / `make db-down` | Start or stop the local database |
| `make db-reset` | **Destroys local data** and starts a fresh database |
| `make fmt` | Format all Go code |
| `make check` | Format check, `go vet`, unit tests. Must pass on every commit to `develop` |
| `make test-db` | All tests including database tests, with `-race`; database tests fail instead of skipping |
| `make build` | Build `./bin/cohivela` |

### Repository layout

```
cmd/cohivela/        entry point
internal/            all Go code; see architecture/02-modules.md
architecture/        design documents and decision records
deploy/dev/          local development database setup
```

## 3. Branches

| Branch | Purpose | Rules |
|---|---|---|
| `main` | Released code only | Every merge is a release and is tagged `vMAJOR.MINOR.PATCH`. No direct commits |
| `develop` | Integration branch | Always passes `make check` and `make test-db`. No direct commits; changes arrive by pull request |
| `feature/<issue>-<slug>` | New behavior | Branched from `develop`, e.g. `feature/42-decision-propose`. Maintainers may use a work-package ID instead of an issue number |
| `fix/<issue>-<slug>` | Bug fixes | Branched from `develop` |
| `docs/<slug>` | Documentation only | Branched from `develop` |
| `release/vX.Y.Z` | Release preparation | Branched from `develop`, merged into `main` and back into `develop` |
| `hotfix/vX.Y.Z` | Urgent fix to a release | Branched from `main`, merged into `main` and `develop` |

Keep a branch focused on one issue. Rebase on `develop` while the pull request is open; maintainers merge with a merge commit (`--no-ff`) so each feature stays visible as one unit in history.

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

- **Scope** is the module or area: `decision`, `validity`, `task`, `tenancy`, `brief`, `cli`, `mcp`, `postgres`, `migrations`, `architecture`.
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

- Every pull request needs approval from at least one maintainer and a passing CI run.
- Reviewers check, in order: invariants and authority, tenant isolation, concurrency and idempotency, error handling, tests (including failure paths), then style.
- Reviewers comment on the code, never on the person. Authors respond to every comment, either with a change or a reason.
- Changes listed in §8 need an accepted decision record or explicit maintainer sign-off on that specific point.

## 6. Coding standards

### Go

- `gofmt` and `go vet` clean. Follow [Effective Go](https://go.dev/doc/effective_go) and the [Go code review comments](https://go.dev/wiki/CodeReviewComments).
- `context.Context` is the first parameter of anything that does I/O.
- Errors wrap with `%w` and are compared with `errors.Is` / `errors.As`. Service errors wrap a kind from `internal/platform/errs`. No `panic` for expected failures.
- Time and IDs come from injected `clock.Clock` and `ids.Generator`, never `time.Now()` or `uuid.New()` in domain code.
- Pure rules (state machines, derivations, normalization) take no context, clock or database.
- Follow the module rules in [architecture/02-modules.md](architecture/02-modules.md): a module never queries another module's tables.
- Logs use `log/slog` on stderr and contain identifiers and error kinds, **never** content, secrets or connection strings.
- Comments and documentation are in English and explain *why*. Exported identifiers have doc comments.

### SQL

- Parameterized queries only. Never build SQL from user input.
- Every query on a tenant table filters by `workspace_id`.
- Every write to a versioned row is a conditional update on the expected revision.
- Keep transactions short. Never call the network or a model inside a transaction.
- Follow the naming and key conventions in [architecture/04-data-model.md](architecture/04-data-model.md#41-conventions).

### Documentation

- English, plain and direct. Short sentences. Define a term once in the [glossary](architecture/glossary.md) and use it consistently.
- Diagrams are Mermaid in Markdown so they are reviewed like code.

## 7. Testing

- Tests are **table-driven** and cover failure paths, not only the happy path.
- Persistence code is tested against **real PostgreSQL**, never mocks. A database test may skip only when `COHIVELA_TEST_DATABASE_URL` is unset; `make test-db` sets `COHIVELA_REQUIRE_DB=1`, which turns a skip into a failure.
- Each test creates its own workspace and never truncates tables, so tests run in parallel.
- Concurrency rules are tested with two connections that both try to commit.
- Every module has at least one cross-workspace negative test.
- A bug fix starts with a test that fails without the fix.

## 8. Changes that need extra care

These changes need an accepted [decision record](architecture/decisions/README.md) (or, for small cases, explicit maintainer sign-off in the review):

- any [design invariant](architecture/README.md#design-invariants);
- authority rules, principal kinds, database roles or grants;
- immutable tables, keys, composite foreign keys;
- module boundaries or table ownership;
- public interfaces: CLI commands, flags, exit codes, `--json` shapes, MCP tools, HTTP routes;
- a new datastore, service, or framework-level dependency.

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
