# 6. Interfaces

All interfaces are thin adapters over the same application services. A rule enforced in a service holds for every interface; no adapter has its own business logic.

## 6.1 CLI

The CLI is the first interface (M1) and remains the administrative and scripting interface later.

### Shape

```
cohivela [global flags] <noun> <verb> [arguments] [flags]
```

| Global flag | Environment variable | Meaning |
|---|---|---|
| `--workspace <slug>` | `COHIVELA_WORKSPACE` | Target workspace; `login` and `logout` ignore it |
| `--as <handle>` | `COHIVELA_ACTOR` | Acting principal. **Development and local use only**; see the [trust model](07-cross-cutting.md#71-trust-model). A usage error in remote mode, and always for `whoami`, `login` and `logout` ([§9.6](09-server-mode.md#mode-and-settings)) |
| `--json` | — | Machine-readable output on stdout |
| `--idempotency-key <key>` | — | For the operations listed in [cross-cutting §7.4](07-cross-cutting.md#74-idempotency) (not `workspace create`); generated and printed if omitted |

Global flags may appear anywhere on the line. `doctor` and `migrate` print text on success; with `--json`, their errors are also the error document.

### Commands (M1)

| Command | Service call | Notes |
|---|---|---|
| `doctor` | — | Configuration and database reachability *(exists)* |
| `serve` | `app.NewServer`, `adapter/httpapi` | Runs the HTTP API until `SIGTERM` *(being built: health checks and every route of [§9.4](09-server-mode.md#94-requests-and-errors), with agent-token and OIDC ID-token authentication and step-up, exist; of the clients of §9.6, the CLI's remote mode, with a token or a person's login, `login` and `logout` do, and MCP does not)*. Needs `COHIVELA_OIDC_ISSUER` and `COHIVELA_OIDC_CLIENT_ID`. Refuses a role that bypasses row-level security, a schema that is not current and an issuer discovery document it cannot use; an issuer that cannot be reached is a warning ([§9.3](09-server-mode.md#93-identities-and-credentials)) |
| `migrate up \| status` | migrations | Owner role *(exists)*. `up` applies pending migrations and prints one `applied <file>` line each, or `schema is up to date`; `status` prints `applied <file> <time>` or `pending <file>` per migration. A failing migration is rolled back and reported as `unavailable` with the migration version and SQLSTATE; earlier migrations stay applied |
| `workspace create <slug> --name --first-human <handle> [--first-human-name] [--first-human-issuer <url> --first-human-subject <sub>]` | `tenancy.CreateWorkspace` | Bootstrap; also creates the first human principal, who then acts for all later setup. The two identity flags, given together or not at all, also link that human to the OIDC identity in the same transaction, so they can log in to `serve`; the issuer must equal `COHIVELA_OIDC_ISSUER` string for string, else `invalid` with `rule=issuer_mismatch` and nothing is written ([§9.3](09-server-mode.md#93-identities-and-credentials)). A linked identity adds the text line `<handle> linked to <issuer> <subject>` and the `--json` field `first_human_identity` |
| `principal add <handle> --kind human\|agent\|service [--name]` | `tenancy.AddPrincipal` | |
| `principal list` | `tenancy.ListPrincipals` | |
| `principal disable <handle> --reason` | `tenancy.DisablePrincipal` | Human only; once; the last active human cannot be disabled |
| `identity link <handle> --issuer <url> --subject <sub>` | `tenancy.LinkIdentity` | Human only; for server-mode logins |
| `token issue <handle> --label [--expires-in 90d]` | `tenancy.IssueToken` | Human only; for an agent or service; the secret is shown once |
| `token list` / `token revoke <id>` | `tenancy.ListTokens` / `RevokeToken` | Human only; secrets are never listed; revoking twice returns the first revocation |
| `task create --title --objective --owner [--kind] [--assignee]` | `task.Create` | `--kind` defaults to `engineering` |
| `task show <id>` | `task.Get` | Shows the revision to use for `move` |
| `task move <id> <state> --expected-revision [--reason]` | `task.Transition` | |
| `task subject add <id> <subject-key>` | `task.AddSubject` | |
| `decision propose <subject> --title … --context … --choose <key>:"summary" --rationale … [--alt <key>:"summary":"reason" …] [--ref label=url …] --expected-latest-revision <n> [--owner <handle>] [--reconsider --what-changed …]` | `decision.Propose` | `--alt` and `--ref` repeat; an `--alt` summary cannot contain `:` (the reason can); `--owner` required when n = 0 |
| `decision show <subject> [--revision n]` | `decision.Show` | Prints each revision with its context, rationale and references, which its content hash covers, the hash to decide on, and beside a re-proposal flag the earlier rejection's reason |
| `decision accept <subject> --revision n --hash <hex> [--reason]` | `decision.Decide` | Human only |
| `decision reject <subject> --revision n --hash <hex> --reason` | `decision.Decide` | Human only |
| `dependency declare <subject> <dependency-key>` | `validity.Declare` | Human only |
| `dependency record <dependency-key> --label --hash <hex> \| --content-file <path> [--observed-at <RFC 3339>] [--source manual\|fixture]` | `validity.RecordVersion` | `--content-file` computes the plain SHA-256 of the file bytes locally (the same value `sha256sum` prints); the file is not uploaded |
| `validation record <subject> --revision n --hash <hex> --result supported\|uncertain\|unsupported --checked <dep>=<seq> … --rationale` | `validity.Validate` | Human only |
| `revalidation scan` | `validity.Scan` | Idempotent |
| `revalidation list [--state open\|resolved\|obsolete]` | `validity.ListItems` | |
| `brief <task-id>` | `brief.Get` | |
| `login` | `adapter/login` | Logs a person in with the OIDC provider and stores the login. Needs `COHIVELA_SERVER_URL`, `COHIVELA_OIDC_ISSUER` and `COHIVELA_OIDC_CLIENT_ID`; a usage error with `COHIVELA_TOKEN` set. Never contacts the Cohivela server. Prints the authorization URL on stderr, starts no process, and prints the server URL, the issuer and the subject ([§9.6](09-server-mode.md#login)) |
| `logout` | `adapter/login` | Deletes the stored login and revokes its refresh token where the provider can; needs no setting, and the exit code is 0 whether or not the revocation was confirmed ([§9.6](09-server-mode.md#stored-login)) |
| `whoami` | `GET /me` through `adapter/client` | Remote mode only: the principal the credential names, printed as `<handle> (<kind>) in workspace <slug>`. Without `COHIVELA_SERVER_URL` it is `invalid` for the missing variable; it takes no `--as` ([§9.6](09-server-mode.md#documents-of-the-new-commands)) |

With `COHIVELA_SERVER_URL` set, every command except `workspace create`, `migrate`, `doctor` and `serve`, which are then usage errors, runs against the server with the token in `COHIVELA_TOKEN`, which is an agent's or a service's, or, without it, with the stored login of a person who ran `login`: the same flags, text and documents, with the differences listed in [§9.6](09-server-mode.md#answers-and-errors). Without `COHIVELA_TOKEN` and without a stored login for the server, the issuer and the client ID a command is `unauthenticated` with `rule=not_logged_in` and sends nothing. A step-up operation that the server finds too old a login for starts a new login at a terminal and is sent once more ([§9.6](09-server-mode.md#step-up-in-the-cli)).

### Output

- Handles given in flags (`--as`, `--owner`, `--assignee`) are resolved to principal IDs by the adapter through `tenancy` before the service is called. Apart from `tenancy`'s own resolution functions (`ResolveActor`, `PrincipalByHandle`), services take IDs only.
- **stdout** carries the result only: human-readable text by default, one JSON document with `--json`. The JSON shape is part of the public contract and is versioned (§6.5).
- **stderr** carries diagnostics and logs. Nothing on stderr is meant to be parsed.
- Errors print as `cohivela: <code>: <message>` on stderr, where `<code>` is the error kind (§6.4), `usage` for a usage error that has no kind (an unknown command or a wrong argument count, followed by the usage text), or `internal` for an unexpected error that has no kind (a bug; exit 1). A missing or malformed setting is an `invalid` error naming the variable, never its value. The message is the operation and its details, for example `cohivela: invalid: config.Require (rule=required variable=COHIVELA_DATABASE_URL)`. With `--json`, an error is also written to stdout as `{"schema": "cohivela.error.v1", "error": {"code": "...", "message": "...", "details": {...}}}` so scripts get one parse path.

JSON documents (each carries `schema`): `cohivela.workspace.v1` (with `first_human_identity`, holding `issuer` and `subject`, only when `workspace create` linked an identity), `cohivela.principal.v1`, `cohivela.principals.v1`, `cohivela.identity.v1`, `cohivela.token.v1` (with `secret` only when `secret_shown` is true), `cohivela.tokens.v1`, `cohivela.token.revocation.v1`, `cohivela.task.v1`, `cohivela.done.v1` (a write without data, such as `task subject add`), `cohivela.decision.proposed.v1`, `cohivela.decision.v1` (`decision show`), `cohivela.decision.decided.v1`, `cohivela.dependency.declared.v1`, `cohivela.dependency.version.v1`, `cohivela.validation.v1`, `cohivela.revalidation.scan.v1`, `cohivela.revalidation.items.v1`, `cohivela.me.v1` (`whoami`, and `GET /me`), `cohivela.brief.v1` and `cohivela.error.v1`; `cohivela.login.v1` (`login`) and `cohivela.logout.v1` (`logout`) ([§9.6](09-server-mode.md#documents-of-the-new-commands)). In remote mode `--json` writes the server's document unchanged. When an operation of §7.4 gets no `--idempotency-key`, the CLI generates one and prints `idempotency key: <key>` on stderr before the call, in both modes, so a retry after any failure can repeat it; with `--json` the key is also `idempotency_key` in the result.

### Exit codes

Exit codes are stable. A value never changes meaning once released.

| Code | Meaning | Domain error kinds |
|---|---|---|
| 0 | Success | — |
| 1 | Runtime failure | `unavailable`, unexpected errors |
| 2 | Usage or configuration error | bad flags, missing setting, `invalid` |
| 3 | Conflict: re-read and retry | `revision_conflict`, `idempotency_conflict`, `conflict` |
| 4 | Not allowed | `forbidden` |
| 5 | Not found | `not_found` |
| 6 | Not authenticated. Only the remote mode returns it | `unauthenticated` |

## 6.2 MCP *(designed for 1.0, not built)*

`cohivela mcp` runs a Model Context Protocol server over **stdio**, started by the coding agent as a child process. It is a client of the server ([§9.6](09-server-mode.md#96-clients)): it needs `COHIVELA_SERVER_URL`, `COHIVELA_WORKSPACE` and an agent token in `COHIVELA_TOKEN`, never a database URL, and refuses to start unless the token's principal is of kind `agent`.

| Tool | Service call (through the API) | Effect |
|---|---|---|
| `get_task_brief` | `brief.Get` | Read |
| `get_task` | `task.Get` | Read |
| `create_task` | `task.Create` | Creates a task; takes `idempotency_key` |
| `add_task_subject` | `task.AddSubject` | Adds a subject; takes `idempotency_key` |
| `show_decision` | `decision.Show` | Read |
| `propose_decision` | `decision.Propose` | Creates a `proposed` revision; requires `expected_latest_revision` and `idempotency_key` |

There is deliberately **no** tool to accept, reject, validate, declare a dependency, record a dependency version or change permissions, and the server refuses those operations for an agent anyway. Tool descriptions are hints for the model, not controls. Search and listing tools arrive with search (M2). Protocol details (target revision, SDK version, compatibility tests) are recorded in a decision record when the work package starts.

## 6.3 HTTP API

*Designed for 1.0, being built: every route of [§9.4](09-server-mode.md#94-requests-and-errors) exists, with agent tokens and OIDC ID tokens; of its clients, the CLI's remote mode, with a token or a person's login, with `login`, `logout` and step-up exists, and MCP does not ([§9.6](09-server-mode.md#96-clients)).*

The HTTP API is specified in [§9.4](09-server-mode.md#94-requests-and-errors) and [ADR-0017](decisions/0017-http-api-v1-and-api-clients.md): every route under `/v1/workspaces/{slug}/…`, strict JSON bodies named like the response documents ([ADR-0018](decisions/0018-http-request-documents-use-response-field-names.md)), expected revisions in the body, the `Idempotency-Key` header, and the CLI's `--json` documents as responses. People authenticate with OIDC ID tokens, agents with issued tokens; a workspace in a URL selects a target, and a credential authenticates only within it.

**The web dashboard and every other client use only this public API.** No client gets a private endpoint, so anything the dashboard can do, a script can do with the same rights.

## 6.4 Error model

Every service error wraps exactly one kind from `platform/errs`. Adapters map kinds, never messages.

| Kind | Meaning | CLI exit | HTTP | MCP |
|---|---|---|---|---|
| `invalid` | Input breaks a rule; fix the input | 2 | 400 | tool error result |
| `not_found` | Does not exist **or** is not visible to the actor | 5 | 404 | tool error result |
| `unauthenticated` *(server mode)* | No valid credential for this workspace, or a step-up operation without a recent login ([ADR-0016](decisions/0016-unauthenticated-error-kind.md)). Every 401 has one body, except the step-up case, which carries `rule=recent_login_required` ([§9.4](09-server-mode.md#94-requests-and-errors)). In the CLI's remote mode also a missing, expired or refused login, with a rule of its own ([§9.6](09-server-mode.md#login-errors), [ADR-0019](decisions/0019-cli-remote-mode-mapping-egress-errors.md)) | 6 | 401, with `WWW-Authenticate: Bearer` | tool error result |
| `forbidden` | The actor's kind or role may not do this. When the actor's kind may not act (`tenancy.RequireKind`), on every route, step-up or not, the details carry `actor_kind` and `rule=kind_not_allowed` | 4 | 403 | tool error result |
| `revision_conflict` | Based on a stale revision, version or hash; details carry the current value | 3 | 409 | tool error result |
| `idempotency_conflict` | Key reused with a different request | 3 | 409 | tool error result |
| `conflict` | Unique constraint on a natural key (e.g. handle taken) | 3 | 409 | tool error result |
| `unavailable` | Database unreachable, timeout, exhausted retries; with `rule=rate_limited`, too many requests; with `rule=issuer_unavailable` *(server mode)*, an ID token arrived while the issuer's discovery has not succeeded. In the CLI's remote mode also an answer that is not the server's (`rule=unexpected_response`) and the failure to reach the server; the failures to reach the issuer and to use the stored login, of `login`, a renewal and a step-up ([§9.6](09-server-mode.md#answers-and-errors), [Login errors](09-server-mode.md#login-errors)) | 1 | 503; 429 when rate limited | protocol error |

Domain errors in MCP are returned as tool results with `isError` set and a structured body, because the model needs to read and act on them. Only transport failures become protocol errors. No custom protocol error numbers are invented.

Error messages contain identifiers and the conflicting values (e.g. "latest revision is 4"), never content such as titles, rationales or reasons.

## 6.5 Compatibility

- Before 1.0, any interface may change; changes are listed in `CHANGELOG.md`.
- From 1.0: CLI command names, flags, exit codes, `--json` output and HTTP `/v1` follow [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html). Adding a field is compatible; removing or renaming one is not.
- JSON output includes `"schema": "cohivela.<thing>.v1"` so consumers can detect a shape change.
