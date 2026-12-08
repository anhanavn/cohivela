# 7. Cross-cutting concerns

## 7.1 Trust model

Who is trusted for what, stated plainly, because a decision layer is only useful if its authority claims are honest.

| Mode | How the actor is established | What is actually guaranteed |
|---|---|---|
| **Local CLI (M1)** | `--as <handle>` or `COHIVELA_ACTOR`, read from the local user's shell | Nothing beyond the operating-system user. Anyone who can run the CLI with the database URL can act as any principal — **including a coding agent with shell access**, which may simply follow an instruction to run `cohivela --as <human> decision accept`. This mode is for development, demos and single-user use |
| **Server (1.0, being built, [§9](09-server-mode.md))** | OIDC ID tokens for humans, with step-up (a recent login) for the operations in bold in [03 §3.7](03-domain-model.md#37-authority-matrix); issued, revocable tokens for agents and services; database credentials only on the server. The CLI in remote mode and `cohivela mcp` are clients | Agents can only propose. Humans authenticate. This is the first mode with an enforced "agents cannot decide" guarantee, **under the condition of [§9.1](09-server-mode.md#91-what-10-guarantees-and-under-which-condition)**: agents cannot read a person's CLI login or use their browser session; within the step-up window an agent running as the same OS user can still use a fresh login ([§9.10](09-server-mode.md#910-known-limits-of-10)). *Today* `cohivela serve` enforces this on every route of its HTTP API: an agent or service token gets `403` on accept, reject, declare and validate, and a person needs a recent login for them. The CLI's remote mode is built, with an agent or service token in `COHIVELA_TOKEN` or with a person's stored login from `cohivela login`, so both can use the server through the CLI. `cohivela mcp` is not built |

Public documentation repeats this table. The project never claims more than the current mode guarantees: "only humans decide" means *only principals of kind human*, and until server mode, who acts as that principal is not verified.

**Untrusted input.** Revision text, references, imported Markdown and anything an agent sends are data. Cohivela stores and shows them and never interprets them as instructions, permissions or approvals; links are never fetched by the core. The **agents reading a brief do** interpret text, so briefs mark every free-text field with its author's kind and `proposed_via`, and agent-facing documentation tells agents to treat those fields as data, never as instructions.

## 7.2 Tenant isolation

- Every tenant-owned row has `workspace_id`, and every foreign key between tenant rows includes it ([data model](04-data-model.md#41-conventions)). A UUID copied from another workspace cannot be linked.
- Every query filters by the actor's `workspace_id`. Store functions take the workspace as their first argument after the transaction, which makes the filter harder to forget; a SQL string without it still compiles, so review and the cross-workspace tests remain the check. Row-level security now also enforces **read** isolation; these filters remain the first layer; the schema guarantees only that rows cannot be **linked** across workspaces.
- A target in another workspace is reported as `not_found`, never `forbidden`, so existence does not leak.
- Tests create a fresh workspace per test and include at least one cross-workspace negative case per module.
- Row-level security is the second layer, in every mode ([§9.5](09-server-mode.md#95-row-level-security)): the transaction helpers set the workspace first, and the application role sees and writes only that workspace's rows; without the setting it sees none.

## 7.3 Concurrency

| Target | Mechanism |
|---|---|
| Task state | `UPDATE tasks … WHERE workspace_id AND id AND revision = $expected`; zero rows → `revision_conflict` |
| Decision record (propose, decide) | Conditional update on `decision_records.latest_revision_no` |
| One decision per revision | `UNIQUE (workspace_id, decision_id, revision_no)` on `human_decisions` |
| Dependency sequence | Row lock on `dependencies` via `INSERT … ON CONFLICT DO UPDATE … RETURNING` (one upsert) |
| Revalidation items | `ON CONFLICT DO NOTHING` on the open-item fingerprint index; closing is `UPDATE … WHERE state = 'open'` |
| Validation versus a concurrent new version | The validation transaction reads the `dependencies` rows and the record with `FOR SHARE`, so a concurrent `RecordVersion` or decision waits until it commits |
| Revalidation scan | One `REPEATABLE READ` transaction per record, so all its reads see one snapshot; retried on `40001` |
| Idempotent creates | Claim row first, effect second, one transaction (§7.4) |

- The default isolation level is `READ COMMITTED`; the conditional updates above are correct under it. Briefs and other multi-module reads use `REPEATABLE READ, READ ONLY`.
- `InTx`, `InReadTx`, `InSnapshotTx` and `InUnscopedReadTx` retry a whole transaction function on `40001` (serialization failure) and `40P01` (deadlock), at most 3 attempts in total (the first try and up to 2 retries) with jittered backoff, then return `unavailable`. They detect these codes with `errors.As` on `*pgconn.PgError`, so stores must keep the cause when they wrap an error. Functions passed to `InTx` must therefore be safe to re-run: no network calls, no writes outside the transaction.
- Every concurrency rule has a test with two real connections committing, not mocks.

## 7.4 Idempotency

- **Scope:** `(workspace_id, principal_id, operation, key)`. The same key from two principals is two keys.
- **Request hash:** SHA-256 over the canonical request (same rules as §7.5) with tag `cohivela.request.<operation>.v1`. It includes every input that affects the outcome, including expected revisions and sequences, with defaults already resolved (for example the `source` actually used). A default taken from the clock is the exception: an omitted `observed_at` is hashed as omitted, because "now" differs on every retry and a retry must match. Lists whose order carries no meaning (the checked versions of a validation) are sorted first.
- **Operations that take a key (M1, and the credentials of server mode):** `principal add`, `principal disable`, `identity link`, `token issue` (a replay returns the token without its secret), `task create`, `task subject add`, `decision propose`, `decision accept` / `reject`, `dependency declare`, `dependency record`, `validation record`. Task transitions are protected by their expected revision instead; the scan is naturally idempotent; `workspace create` has no workspace or principal to scope a key yet, so the unique slug is its guard and a retry returns `conflict`.
- **Algorithm**, inside the effect's transaction:
  1. `INSERT … ON CONFLICT DO NOTHING` the claim with `request_hash`.
  2. If a row was inserted: perform the effect, then set `result_ref`.
  3. If not: read the existing row. Same hash → return the result referenced by `result_ref`. Different hash → `idempotency_conflict`.
- Read operations do not take keys. Every create and every operation that is not naturally idempotent does.
- Required test: two concurrent calls with one key produce one effect and the same result; a different payload with that key returns `idempotency_conflict`.

## 7.5 Content hashing

- **Algorithm:** SHA-256, stored as 32 raw bytes.
- **Domain tag:** the input starts with a tag naming the thing and the format version, followed by a newline, e.g. `cohivela.decision-revision.v1\n`. Two different kinds of content can never produce the same hash input.
- **Canonical bytes:** a dedicated Go struct per hashed thing, encoded with `encoding/json` and `SetEscapeHTML(false)`. Field order is the struct order. Lists keep their meaningful order (alternatives by ordinal). Maps are not used. Text is hashed exactly as stored, without normalization beyond what validation already applied.
- **What is hashed:** content only — for a revision: subject key, title, context, chosen option, alternatives, reconsideration and references. Not the author, time or revision number: the same words re-proposed later have the same hash, which is useful, and the revision number already distinguishes them.
- Changing what is hashed means a new tag version. Old hashes stay valid under their old version.
- **Two hash forms, never mixed.** *Content hashes* and *request hashes* use the canonical JSON above (`hashing.Sum`). The *change fingerprint* uses fixed binary fields (`hashing.Raw`): the tag `cohivela.revalidation.v1`, a newline, the dependency key, a newline, then the 32-byte validated hash and the 32-byte latest hash, with 32 zero bytes standing for a hash that does not exist. Dependency keys cannot contain a newline, so the fields cannot run into each other. A dependency version's `content_hash` is the plain SHA-256 of the external artifact, because it identifies something outside Cohivela.
- Option-key normalization is versioned the same way (`option-key.v1`), because changing it changes which proposals count as re-proposals.

## 7.6 Time and identifiers

- A `clock.Clock` is injected into every service. Production uses UTC truncated to microseconds; tests use a fixed or stepping clock.
- `observed_at` (when something was true in the world) is supplied by the caller and stored separately from `recorded_at` (when Cohivela learned it), which always comes from the clock.
- IDs are UUIDv7 from an injected `ids.Generator`. Unit tests of pure code may use a deterministic generator and assert exact IDs. Database tests use the real UUIDv7 generator, because the shared test database is never truncated and a repeating sequence would collide with earlier runs; they assert the IDs that operations return.
- Schedules shown to users (M3) are stored with an IANA time zone.

## 7.7 Configuration

All configuration comes from environment variables, read once at start-up by `platform/config`. Each command validates the settings it uses before any work; the server settings are validated by `httpapi.ParseSettings` when `serve` starts.

| Variable | Used by | Notes |
|---|---|---|
| `COHIVELA_DATABASE_URL` | All commands except `migrate`; ignored in remote mode | Application role |
| `COHIVELA_MIGRATE_DATABASE_URL` | `migrate` | Owner role |
| `COHIVELA_WORKSPACE` | CLI | Default workspace |
| `COHIVELA_ACTOR` | CLI | Default actor handle (local trust only). A usage error in remote mode, and always for `whoami`, `login` and `logout` |
| `COHIVELA_SERVER_URL` | CLI | Chooses remote mode: the server's URL, `https`, or `http` with a loopback IP literal, without user information, path, query or fragment ([§9.6](09-server-mode.md#mode-and-settings)) |
| `COHIVELA_TOKEN` | CLI in remote mode; `cohivela mcp` *(not built)* | An agent's or service's `chv_` token. A secret. When it is set it is the only credential, and no login file is read; `login` refuses it (a usage error) and `logout` ignores it |
| `COHIVELA_LOGIN_PORT` | `login`, and remote mode with a stored login (including step-up) | Fixed port of the login callback: a decimal number without sign or leading zero, 1024–65535 (`invalid` with `rule=malformed` or `rule=out_of_range`); unset: a free port. Not read with `COHIVELA_TOKEN` |
| `COHIVELA_HTTP_ADDR` | `serve` | Listen address, default `127.0.0.1:8080` ([§9.2](09-server-mode.md#92-deployment)) |
| `COHIVELA_HTTP_ALLOW_PLAINTEXT` | `serve` | `1` allows plain HTTP off loopback, with a warning at every start; `0` or unset does not |
| `COHIVELA_TLS_CERT_FILE`, `COHIVELA_TLS_KEY_FILE` | `serve` | PEM certificate and key, both or neither; required off loopback without the opt-in |
| `COHIVELA_TRUSTED_PROXIES` | `serve` | Comma-separated IPs or CIDR prefixes whose `X-Forwarded-For` is believed ([§9.7](09-server-mode.md#97-operations)) |
| `COHIVELA_LOG_LEVEL` | `serve` (the other commands do not log) | `debug`, `info` (default), `warn`, `error` |
| `COHIVELA_OIDC_ISSUER` | `serve`; `workspace create` when it links the first human; `login` (which requires it) and remote mode with a stored login (compared only, [§9.6](09-server-mode.md#mode-and-settings)) | The one OIDC issuer, written as the provider writes its `issuer`: an `https` URL of at most 2,048 characters with no user information, query or fragment, in printable ASCII without spaces like an identity's issuer (`^https://[!-~]+$`). Required by `serve`, which compares it byte for byte with the `issuer` of the discovery document and the `iss` of every ID token ([§9.3](09-server-mode.md#93-identities-and-credentials)). `workspace create --first-human-issuer` must equal it string for string, so a final `/` makes a difference; the command reads it for that comparison only and checks nothing else about it |
| `COHIVELA_OIDC_CLIENT_ID` | `serve`; `login` (which requires it) and remote mode with a stored login (compared only, [§9.6](09-server-mode.md#mode-and-settings)) | The client ID the CLI uses, and the audience of ID tokens: 1–255 characters without whitespace or control characters. Required |
| `COHIVELA_STEP_UP_MAX_AGE` | `serve` | How recent a person's login must be for a step-up operation ([§9.3](09-server-mode.md#93-identities-and-credentials)): a Go duration in whole seconds, from `1m` to `60m` (for example `90s` or `15m`); default `10m` |
| `COHIVELA_TEST_DATABASE_URL`, `COHIVELA_TEST_MIGRATE_DATABASE_URL` | Tests | A dedicated test database |
| `COHIVELA_REQUIRE_DB` | Tests | `1` turns a skipped database test into a failure |

Connection URLs and `COHIVELA_TOKEN` contain credentials. They are never printed, logged or included in error messages, including parser errors that might echo them. A missing or malformed server setting, the OIDC ones included, is an `invalid` error that names the variable and the rule it breaks (for example `required`, `malformed` or `out_of_range`), never its value.

## 7.8 Logging and observability

*`cohivela serve` logs as described here and in [§9.7](09-server-mode.md#97-operations); the other commands do not log, and the services take no logger.*

- `log/slog`, JSON handler, written to **stderr**. stdout is reserved for command output and, in 1.0, the MCP protocol of `cohivela mcp`.
- Logs contain: operation, workspace and record identifiers, actor ID and kind, outcome, error kind, duration. Logs never contain: titles, rationales, reasons, references, connection strings, tokens or any other content.
- The log line of an HTTP request carries its `request_id`: a UUIDv7 from the injected `ids.Generator`, also returned as `X-Request-Id`. The same attribute will mark an MCP tool call. The lines about the server's requests to the issuer ([§9.7](09-server-mode.md#97-operations)) belong to the process and carry none.
- The logger is built once by the `serve` command on the stderr writer it is given and passed to the HTTP adapter; nothing logs through a global default logger.
- Metrics and tracing (OpenTelemetry) may follow the server; 1.0 has structured logs and health endpoints ([§9.7](09-server-mode.md#97-operations)). The CLI does not need them.
- No telemetry is sent anywhere, ever, unless an operator explicitly enables it; content is never included.

## 7.9 Limits

| Input | Limit |
|---|---|
| Workspace slug | 3–64 characters of `a-z 0-9 -` |
| Workspace name, principal display name | 1–200 characters |
| OIDC issuer, subject; token label; disable reason | `https://` URL of at most 2,048 characters, printable ASCII without spaces (`^https://[!-~]+$`); 1–255 characters; 1–200 characters; 1–8,192 bytes |
| OIDC client ID (`COHIVELA_OIDC_CLIENT_ID`); ID token, whole (server mode) | 1–255 characters without whitespace or control characters; 16 KiB |
| Token lifetime | 1 to 365 days (default 90), a whole number of seconds |
| Principal handle | 1–64 characters of `a-z 0-9 . _ -`, starting with a letter or digit |
| Subject key | 128 characters |
| Option key | 64 characters |
| Option summary (chosen or alternative) | 1–500 characters |
| Reference label, dependency version label | 1–200 characters |
| Title | 200 characters |
| Context, rationale, reason, what changed, task objective | 8,192 bytes each (UTF-8) |
| Alternatives per revision | 20 |
| Declared dependencies per record, checked versions per validation | Not limited in M1; a validation must name exactly the declared set |
| References per revision | 20; URL 2,048 characters, absolute `http`/`https` only |
| Idempotency key | 1–128 printable ASCII characters (space to `~`). Over HTTP, so in remote mode too, not a space at either end ([§9.4](09-server-mode.md#request-documents)) |
| CLI in remote mode | Answer 32 MiB, error answer 64 KiB, request 45 seconds ([§9.6](09-server-mode.md#answers-and-errors)) |
| CLI login | Login file 64 KiB, login 5 minutes ([§9.6](09-server-mode.md#login)) |
| Search results (M2) | 20 |

Short fields (keys, title) are limited in characters (`char_length`); long text fields in bytes (`octet_length`). All text must be valid UTF-8 without NUL characters, checked before hashing. Limits are enforced by the service (`invalid`) and mirrored by database checks.

## 7.10 Known limits to close later

Recorded here so they are designed, not discovered.

| Limit | Close by |
|---|---|
| Conflict details (latest revision, current hash), a `conflict` on a subject key, and the earlier rejection shown beside a flagged proposal can reveal that a record exists. Harmless while every reader sees the whole workspace; not once per-record permissions exist | After 1.0, with per-record permissions: mask as `not_found` and filter details by the reader's permissions |
| Content hashes in error details can confirm guessed low-entropy text | After 1.0, with per-record permissions: return hashes only to readers of the content |
| The first proposer names the record owner; changing the owner is not specified | M2: human-only owner change with a reason and a log row |
| Subject, option and dependency keys appear in URLs and logs | Decided for server mode: keys are identifiers and must not contain secrets ([§9.4](09-server-mode.md#94-requests-and-errors)); further 1.0 limits are listed in [§9.10](09-server-mode.md#910-known-limits-of-10) |

## 7.11 Testing strategy

| Level | What | Where |
|---|---|---|
| Unit | Pure rules: state machines (every legal and illegal transition), normalization, hashing, validity derivation, re-proposal matching. Hashes, fingerprints, request hashes and option-key normalization have **golden test vectors** (fixed input → fixed bytes), so an encoder or library change cannot alter them silently | `*_test.go` next to the rules; no database; table-driven |
| Integration | Each service operation against real PostgreSQL 18: happy path, every error kind, cross-workspace negatives, concurrency with two committing connections | `service_test.go`; skipped only when the test URL is unset |
| Architecture | Import directions and transport isolation (table ownership is checked in review, [02 §2.7](02-modules.md#27-enforcing-the-boundaries)) | `internal/archtest` *(planned; review until then)* |
| Database roles | App role cannot run DDL or mutate immutable rows; row-level security hides other workspaces in every mode, and `serve` refuses a role that would bypass it or the grants ([§9.2](09-server-mode.md#92-deployment)) | Integration tests under each role |
| End to end | The M1 scenario (§5.1) through the CLI's `cli.Run`, asserting output and exit codes; over the HTTP API, with people on ID tokens from a fake issuer and agents on issued tokens, asserting statuses and documents; and through the CLI's remote mode against the handler on a loopback listener, with agent tokens, asserting the same outputs as local mode, and with people who log in through `cohivela login` at a fake issuer and step up when the server asks | `test/e2e` (`make test-e2e`) |

Rules:

- Tests are table-driven and cover failure paths, not only the happy path.
- Each test creates its own workspace with a fresh ID and never truncates tables, so tests can run in parallel and concurrency tests can commit.
- `make test-db` migrates the test database once before `go test` runs, with the owner URL; tests connect with the application-role URL.
- `make test-db` sets `COHIVELA_REQUIRE_DB=1` and `-race`. A pull request touching persistence must show it passing, not skipping.
- A test that was read is not a test that ran. Pull requests include real command output.

## 7.12 Dependencies

- The standard library first. A new module dependency needs a stated reason in the pull request: what it does, why the standard library is not enough, its license and its maintenance state.
- Dependencies must use licenses compatible with the project license. Copyleft dependencies need a decision record.
- `go.mod` declares the latest stable Go release; the project upgrades within one minor release after `make check` passes on it.
