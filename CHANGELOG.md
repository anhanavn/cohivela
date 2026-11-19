# Changelog

All notable changes to this project are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, minor versions may contain breaking changes.

## [Unreleased]

### Added

- `cohivela serve`, the skeleton of server mode: an HTTP API with `GET /healthz`, `GET /readyz` and `GET /v1/workspaces/{slug}/me` authenticated with an agent token. It refuses a database role that would bypass row-level security and a schema that is not at its latest migration, serves plain HTTP only on a loopback address unless explicitly allowed, and has request limits, per-address and per-principal rate limits, JSON request logs on stderr without secrets or content, and a graceful shutdown. New settings: `COHIVELA_HTTP_ADDR`, `COHIVELA_HTTP_ALLOW_PLAINTEXT`, `COHIVELA_TLS_CERT_FILE`, `COHIVELA_TLS_KEY_FILE`, `COHIVELA_TRUSTED_PROXIES`, `COHIVELA_LOG_LEVEL`. Migration 00013 lets the application role read the migration table.
- OIDC logins in `cohivela serve`: the server verifies ID tokens from one configured issuer and authenticates a person through the identity linked to them in the workspace of the URL, so `GET /v1/workspaces/{slug}/me` takes an ID token as well as an agent token. It checks the signature (`RS256`, `PS256` or `ES256` only), `typ` (a token typed `at+jwt` is refused), `iss`, `aud`, `azp`, `exp`, `nbf` (at most 5 minutes ahead), `iat`, the lifetime and `sub`; reads the issuer's discovery document before it listens (an unreachable issuer is a warning and ID tokens get a `503` with `rule=issuer_unavailable` until a retry succeeds, a document it cannot use stops the start with `invalid`); and sends requests to the issuer over `https` only, to the issuer's hosts only, fetching the key set at most once a minute. New settings: `COHIVELA_OIDC_ISSUER` and `COHIVELA_OIDC_CLIENT_ID`, which `serve` requires, and `COHIVELA_STEP_UP_MAX_AGE` (default `10m`).
- Step-up in the HTTP API: every route declares whether it needs a recent login, and one that does not say needs it. An agent or service gets `403` on such a route, and a person whose `auth_time` is missing or older than `COHIVELA_STEP_UP_MAX_AGE` gets `401` with `rule=recent_login_required`. No route needs it yet: the operations that do arrive with their endpoints.
- `cohivela workspace create` takes `--first-human-issuer` and `--first-human-subject`, both or neither, to link the first human to an OIDC identity in the same transaction, so they can log in to `serve`; the issuer must equal `COHIVELA_OIDC_ISSUER`. The text output gains a line and `--json` an optional `first_human_identity`. Without the flags nothing changes.
- Credentials for server mode, managed with the CLI: link an OIDC identity to a human, issue agent and service tokens (the secret is shown once, stored only as a hash, 1 to 365 days), list and revoke them, and disable a principal with a reason (the last active human cannot be disabled). A new error kind `unauthenticated` (exit code 6).
- Row-level security on every tenant table: the application role sees and writes only the rows of the transaction's workspace, which the transaction helpers set first; without it, nothing is visible.
- CLI for the M1 story: global flags (`--workspace`, `--as`, `--json`, `--idempotency-key`), and commands for principals, tasks, decisions (propose, show, accept, reject), dependencies, validations, the revalidation scan and list, and briefs; every `--json` result of a domain command, and every error, is a versioned document. An end-to-end test runs the story through the CLI, and a CI workflow runs `make check` and `make test-db` on PostgreSQL 18.
- Task brief: one read-only snapshot per task with, for each subject, the accepted decision, the rejected options with their reasons and later reconsiderations, validity, the pending proposal (with the earlier rejection beside a re-proposal of a rejected option) and open revalidation items, plus explicit omissions; every free-text field that a proposer or task creator wrote names who wrote it and their kind.
- Derived validity and the revalidation scan: validity is derived on read for the accepted revision (never stored); `Scan` opens one item per change fingerprint for the record owner and closes items by the ordered rules (new accepted revision, validated, fingerprint gone); it is idempotent and safe to run concurrently; items can be listed by state.
- Declared dependencies, recorded dependency versions and human validations: a human declares that a decision depends on a dependency key; a human or service principal records versions with gap-free sequence numbers (recorded, never detected); a human validates the accepted revision against exactly the declared dependencies at their latest versions, bound to the revision's content hash and each version's hash. All three take idempotency keys.
- Human decisions: a human accepts or rejects the latest revision of a record, bound to its exact content hash, with a reason required for a reject; one decision per revision, concurrent deciders get `revision_conflict`, agent and service principals get `forbidden`, and the decision takes an idempotency key.
- Decision records: proposing immutable revisions with a chosen option, rejected alternatives and http(s) references, normalized option keys, the revision content hash, re-proposal matching, linear history with an expected latest revision, and showing a record with derived revision statuses.
- Tenancy and task services: workspaces with their first human, principals, actor resolution (a disabled principal cannot act), task create, get, transition with an expected revision, and task subjects; the transaction helpers with retry of serialization failures and deadlocks.
- Idempotency keys for adding a principal, creating a task and adding a task subject: a retry with the same key and request returns the original result, and a reused key with a different request returns `idempotency_conflict`.
- Schema v1: workspaces, principals, tasks, task transitions and task subjects, with composite tenant keys, humans-only owner keys and column-level grants to the application role.
- `cohivela migrate up|status`: applies the embedded goose migrations with the owner role (`COHIVELA_MIGRATE_DATABASE_URL`), under an advisory lock.
- Local `cohivela_owner` and `cohivela_app` database roles; `make migrate`; `make test-db` migrates the test database before the tests.
- Task domain rules: the seven task states, the transition table with human-only moves and required reasons, and the expected-revision rule (`internal/task`), with the domain error kinds (`internal/platform/errs`).
- Architecture documentation and the first architecture decision records (`architecture/`).
- Contributor guide, governance, security policy and code of conduct.
- `cohivela doctor`: checks configuration and database reachability, with stable exit codes.
- Local development environment: PostgreSQL 18 via Docker Compose and a Makefile.

### Changed

- `cohivela serve` now refuses to start without `COHIVELA_OIDC_ISSUER` and `COHIVELA_OIDC_CLIENT_ID`. This breaks a setup that ran the unreleased skeleton with agent tokens only.
- CLI errors now print as `cohivela: <code>: <message>`, and a missing setting is an `invalid` error that names the variable.
- Local development now uses separate owner and application roles: run `make db-reset` and copy `.env.example` to `.env` again.
- Go 1.27.4 or later is required; it fixes GO-2026-6859 in `net/http`.
