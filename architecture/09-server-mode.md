# 9. Server mode (1.0)

> **Status: designed for 1.0, being built.** Built: row-level security (§9.5); the credentials of §9.3 (tables, `tenancy` operations taking principal IDs, local-mode CLI commands that resolve handles); `cohivela serve` with the start-up checks and TLS rules of §9.2, OIDC ID-token verification with issuer discovery and the step-up check of §9.3, every route of §9.4 with its request document, authentication with agent tokens and ID tokens and the error mapping, and the limits, logging, health checks and shutdown of §9.7; and the first-human identity flags of `workspace create` (§9.3, Bootstrap). Not built: the clients of §9.6 (the CLI's remote mode with `cohivela login`, `logout` and `whoami`, and MCP), so people and agents reach the server only through the HTTP API itself for now; and the `prune-idempotency` command and the operator guide of §9.7. [ADR-0014](decisions/0014-server-mode-identity.md), [ADR-0015](decisions/0015-row-level-security-by-workspace.md), [ADR-0016](decisions/0016-unauthenticated-error-kind.md), [ADR-0017](decisions/0017-http-api-v1-and-api-clients.md) and [ADR-0018](decisions/0018-http-request-documents-use-response-field-names.md) (the field names of request documents) are accepted.

Server mode is how a team runs Cohivela for real: one `cohivela serve` process holds the database credentials, people log in with their organization's OIDC provider, and agents hold only a token a person issued. It is the first mode that **enforces** "only humans decide" ([trust model](07-cross-cutting.md#71-trust-model)) under the condition stated in §9.1. Local mode stays for development, demos and single-user use, and keeps its warning.

Scope for 1.0: one team runs one server against its own PostgreSQL. A hosted service for many teams, the web dashboard, search and Markdown import (M2), the worker (M3) and a portable export and import format are not part of 1.0; they are added afterwards.

## 9.1 What 1.0 guarantees, and under which condition

**Condition.** An agent must not be able to read the configuration directory where a person's CLI keeps its login, nor use that person's browser session. Run agents under a separate operating-system account, in a container or in a VM. When an agent runs as the same OS user as a person, the step-up rule below still blocks the step-up operations of [03 §3.7](03-domain-model.md#37-authority-matrix) with a stolen refresh token, but not within the step-up window (§9.10).

| Guarantee | Mechanism |
|---|---|
| An agent cannot accept, reject, validate or declare | Agents hold only an agent token, which authenticates as a principal of kind `agent`; the services refuse those operations for that kind ([§3.7](03-domain-model.md#37-authority-matrix)) |
| A stolen login cannot be used to decide | Every step-up operation ([03 §3.7](03-domain-model.md#37-authority-matrix), the rows in bold) needs an ID token whose `auth_time` is no older than `COHIVELA_STEP_UP_MAX_AGE` (10 minutes by default, at most 60 minutes; **step-up**, §9.3). Refreshing a token keeps its original `auth_time`, so a refresh token alone cannot satisfy it |
| An agent cannot pretend to be a human | Database credentials exist only on the server. People authenticate with an OIDC ID token from the configured issuer; `--as` is refused in remote mode |
| A request reaches only its own workspace | A credential authenticates only within the workspace in the URL. Composite keys ([ADR-0007](decisions/0007-tenant-isolation-composite-keys.md)) and row-level security (§9.5) back this up in the database |
| Leaked tokens and departed people can be stopped | Agent tokens expire (at most 365 days) and a person revokes them; a person disables another principal. Both take effect on the next request |

What it does **not** guarantee: that the person behind an OIDC login is who the provider says (the provider's job); that operators, or anyone with the server's database credentials, cannot act as anyone; that agent-written text is true (it is data, labeled with its author).

## 9.2 Deployment

```mermaid
flowchart LR
  human["Person: cohivela CLI<br/>(OIDC login)"] -- "HTTPS, Bearer ID token" --> proxy
  agent["Coding agent: cohivela mcp or CLI<br/>(agent token)"] -- "HTTPS, Bearer agent token" --> proxy
  proxy["TLS: reverse proxy<br/>or built-in"] --> serve["cohivela serve<br/>HTTP API /v1"]
  serve -- "application role" --> pg[("PostgreSQL 18")]
  human -. "authorization code + PKCE" .-> idp["OIDC provider"]
  serve -. "discovery, JWKS (HTTPS)" .-> idp
```

- One binary, one process: `cohivela serve` listens on `COHIVELA_HTTP_ADDR` (default `127.0.0.1:8080`). Plain HTTP is allowed only on a loopback IP literal (`127.0.0.0/8`, `::1`) for a reverse proxy on the same host, or with the explicit opt-in `COHIVELA_HTTP_ALLOW_PLAINTEXT=1`, which logs a warning at every start. Otherwise it requires `COHIVELA_TLS_CERT_FILE` and `COHIVELA_TLS_KEY_FILE` and refuses to start without them. An empty host, `0.0.0.0` and a name such as `localhost` are not loopback IP literals. The opt-in takes `0` or `1`; certificate and key are both set or neither, and the pair is loaded before the database is touched. TLS 1.2 is the minimum.
- At start, before it opens the port, `serve` refuses to run unless its database role is not a superuser, has no `BYPASSRLS`, is not a member of `pg_write_all_data` (which would write past the grants, so immutable rows could change) or of `cohivela_owner`, and owns no table, view, sequence or other relation, directly or through a role it belongs to (an owner bypasses row-level security silently); that refusal is `invalid` with the broken rule (`role_is_superuser`, `role_bypasses_rls`, `role_writes_all_data`, `role_is_owner_member`, `role_owns_tables`). It also refuses a member of `pg_execute_server_program`, `pg_read_server_files` or `pg_write_server_files`, which run programs and read or write files on the database server as its operating-system user and which PostgreSQL warns could be used to gain superuser-level access ([PostgreSQL 18: predefined roles](https://www.postgresql.org/docs/18/predefined-roles.html)), with the rules `role_runs_server_programs`, `role_reads_server_files` and `role_writes_server_files`, checked in that order after the five above. Membership of `pg_read_all_data` is allowed: it does not bypass row-level security, and the role reads its tables anyway. It also refuses unless the database has applied exactly this binary's migrations: `unavailable` with `rule=schema_behind` (one is pending, also when the version table is missing or unreadable) or `schema_ahead` (the database has one this binary does not know). The versions are read from `goose_db_version`, on which migration 00013 grants the application role `SELECT` only.
- Migrations stay a separate operator step with the owner role (`cohivela migrate up`).
- Machines where agents run need only `COHIVELA_SERVER_URL`, `COHIVELA_WORKSPACE` and an agent token; never a database URL.

## 9.3 Identities and credentials

### People: OIDC

- One configured issuer (`COHIVELA_OIDC_ISSUER`, `https` only) and the client ID the CLI uses (`COHIVELA_OIDC_CLIENT_ID`). `serve` refuses to start without both: there is no mode with agent tokens only. Any standard OIDC provider; multi-tenant "common" issuers are not supported.
- **Discovery.** The server fetches `<issuer>/.well-known/openid-configuration` itself (the issuer without a final `/`, then that path) and reads it once per process, so a provider that changes its `jwks_uri` or its algorithms needs a restart of `serve`. The document's `issuer` must equal the configured one exactly, its `jwks_uri` must be an `https` URL with a host and no user information, and its `id_token_signing_alg_values_supported` must list at least one of `RS256`, `PS256` and `ES256`: the ones it lists among these three are the only algorithms accepted. `/readyz` does not depend on the issuer.
  - **At start**, `serve` validates its settings, checks its database role and schema (§9.2), reads the discovery document within 10 seconds and only then opens the port. An issuer that cannot be reached (a network error, a timeout or an HTTP status other than 200) is a warning: `serve` starts, and ID tokens get 503 until discovery succeeds. A document that was fetched but cannot be used (an `issuer` that differs, no accepted algorithm, a `jwks_uri` that is not usable, a body over 1 MiB, JSON that cannot be read) stops `serve` with `invalid` and exit code 2, before anything listens: `cohivela: invalid: httpapi.DiscoverIssuer (rule=<rule> variable=COHIVELA_OIDC_ISSUER)`, where `<rule>` is `issuer_mismatch`, `no_allowed_algorithm`, `jwks_uri_invalid`, `body_too_large`, `malformed_document` or `issuer_url_invalid`. The last one means that no request could be built from the issuer; the settings check of §9.7 makes it unreachable, and it stays a failure so that such a bug stops the start instead of passing.
  - **Later**, an ID token that arrives while discovery has not succeeded makes the server try again, at most once every 10 seconds (counted from the end of the last attempt) and one attempt at a time. The request that makes the attempt waits for it, for at most the 10-second timeout of a request to the issuer. A request that cannot make one does not wait and is answered at once. An attempt belongs to the process and not to the request that made it: that request ending does not fail it, and the verifier keeps the context `serve` gave it (without its cancellation) for these attempts and for the fetches of the key set, and nothing of any request. While discovery has not succeeded, the answer to an ID token is `unavailable` with `rule=issuer_unavailable` (503). A document that is fetched but cannot be used is not fatal at this point: the server writes an error line (§9.7), answers 503 and tries again as above.
- **Requests to the issuer** use `GET` over `https` only, go only to the host of the issuer and the host of `jwks_uri` (host names compared without regard to case, with port 443 when none is given), follow no redirects, read at most 1 MiB of body and time out after 10 seconds. The server checks the issuer's certificate against the system's root certificates, with TLS 1.2 as the minimum; Cohivela has no setting that skips that check or adds a certificate authority. The standard environment of a Go program is honoured and belongs to the operator, whom §9.10 trusts: `SSL_CERT_FILE` and `SSL_CERT_DIR`, which on Linux and other Unix systems except macOS replace the system's root certificates, and `HTTPS_PROXY` (with `NO_PROXY`), which sends the requests through a proxy. The JWKS is requested at most once per 60 seconds per process, whatever the outcome of the request, so random tokens cannot turn into traffic against the provider; a request that this limit refuses is never sent. Discovery has its own limit, the 10-second spacing above. Each request logs one line with its target and outcome (§9.7).

**Verification.** The server verifies every ID token with `go-oidc`, in the order of this table, and makes the checks the library does not. No step touches the database, so no request to the issuer happens inside a transaction. Discovery must have succeeded before the first step (§9.4).

| Step | Check | Made by | `failure_reason` |
|---|---|---|---|
| 1 | At most 16 KiB; exactly three base64url segments; a JOSE header that is a JSON object with a string `alg` | Cohivela | `malformed_id_token` |
| 2 | `alg` is one of `RS256`, `PS256` and `ES256` (so `none` and `HS256` never reach the library) | Cohivela | `alg_not_allowed` |
| 3 | `typ`, when present, is not `at+jwt` or `application/at+jwt`, in any letter case ([RFC 9068 §4](https://www.rfc-editor.org/rfc/rfc9068#section-4): an OAuth access token is not an ID token). A missing `typ`, `JWT` and any other value pass | Cohivela | `id_token_rejected` |
| 4 | `alg` is listed by the discovery document | Cohivela | `alg_not_allowed` |
| 5 | The signature, against the key set at `jwks_uri` | `go-oidc` | `id_token_rejected` |
| 6 | `iss` equal to the issuer; `aud` containing the client ID; `exp` not in the past; `nbf`, when present, not more than 5 minutes ahead | `go-oidc` | `expired` for an `exp` in the past, otherwise `id_token_rejected` |
| 7 | `iss` equal to the issuer byte for byte (the library also takes `accounts.google.com` for Google's issuer; Cohivela does not); `exp` strictly in the future, so a token whose `exp` is the current second is expired | Cohivela | `id_token_rejected`, then `expired` |
| 8 | `azp`, when present, equal to the client ID (a value that is not a string is wrong), and present whenever `aud` has more than one value | Cohivela | `azp_mismatch` |
| 9 | `iat` present, a JSON number, at most 60 seconds in the future | Cohivela | `iat_invalid` |
| 10 | A lifetime (`exp − iat`) of at most 24 hours; exactly 24 hours passes | Cohivela | `lifetime_too_long` |
| 11 | `sub` of 1–255 characters of valid UTF-8 without NUL | Cohivela | `subject_invalid` |
| 12 | `auth_time`, when present, a JSON number | Cohivela | `id_token_rejected` |

`go-oidc` parses the token and its claims before it checks anything else. A token it cannot parse, whether the payload is not valid base64url or not a JSON object, or a claim has the wrong type (a `null` `iat`, a `sub` that is a number), is refused by the library as `id_token_rejected` (steps 5 and 6), and Cohivela's own claim checks (steps 7 to 12) never see it.

`iat` and `auth_time` are read by their exact names (`AZP` is not `azp`) as JSON numbers of seconds in the years 1970 to 9999, fractions dropped; a string is refused. A missing `auth_time` is not an error here: it fails a step-up route (below). `go-oidc` checks the signature before `iss`, `aud` and `exp`, and fetches the JWKS again after any signature failure, even for a key ID it already holds. Only the 60-second limit above bounds those fetches, and a token that is refused because that limit was in force is `id_token_rejected`, like one with an unknown key ID. The text of a library error is never matched, shown or logged (§9.7).

- An **identity** links `(issuer, subject)` to one human principal of one workspace. Only `sub` identifies; email and name claims are never used to match.
- **Step-up.** Every route of the HTTP API declares whether it needs a recent login, and a route that does not say needs one, so a route added without that thought fails closed. For the step-up operations of [03 §3.7](03-domain-model.md#37-authority-matrix) (the rows in bold: accept, reject, declare, validate, add or disable a principal, link an identity, issue or revoke a token), the ID token must carry an `auth_time` no older than `COHIVELA_STEP_UP_MAX_AGE`: a Go duration in whole seconds, from `1m` to `60m`, default `10m` (for example `90s` or `15m`). An age of exactly that passes, and so does an `auth_time` exactly 60 seconds ahead of the server's clock. The check runs after the person is authenticated (the token verified and its identity matched in this workspace) and after the principal's rate limit, so a refusal is charged to that limit like any request (§9.7), and it runs before the service is called. An agent or service gets `forbidden` (403) on a step-up route, before any `auth_time` check: `httpapi.requireStepUp (actor_kind=<kind> rule=kind_not_allowed)`. If a person's `auth_time` is missing, older than the window or more than 60 seconds in the future, the server answers `unauthenticated` with `rule=recent_login_required` (§9.4) and does not say which of the three it was; it says so only after the token has verified and matched, so it reveals nothing to a stranger. The CLI then runs a fresh login with `prompt=login` and `max_age=0` and retries with the same idempotency key *(the CLI's remote mode is not built yet, §9.6)*. Providers must honor `max_age` and return `auth_time`, as OIDC Core requires. The step-up routes are marked in the route table of §9.4. A test lists every route with its need written out, so a route that loses its step-up fails it; the mechanism itself is also tested with a route that exists only in tests.

### Agents and services: tokens

- A token is `chv_<id>_<secret>`: a UUIDv7 and 32 bytes from `crypto/rand`, both lower-case base32 without padding, decoded strictly. The secret is shown once, when issued.
- The database stores `SHA-256("cohivela.token.v1\n" ‖ secret bytes)`, a third hash form beside the two of [§7.5](07-cross-cutting.md#75-content-hashing). The server computes the hash before the lookup and compares in constant time, so an unknown ID costs the same work as a known one.
- A token belongs to one principal of kind `agent` or `service` (a `holder_kind` column with `CHECK (holder_kind IN ('agent', 'service'))` and a composite foreign key to `principals (workspace_id, id, kind)`). People have no tokens.
- Every token has a label, an expiry of 1 to 365 days (default 90) and the person who issued it (humans only, structural). Revocation is a row in an append-only `token_revocations` table, so no update can clear it.

### Tables (owned by `tenancy`)

| Table | Columns | Notes |
|---|---|---|
| `identities` | `workspace_id`, `principal_id`, `principal_kind` (`human`, structural), `issuer` (1–2,048 characters: `https://`, then printable ASCII without spaces, `^https://[!-~]+$`, checked by the service; the `CHECK` `^https://[^\s]+$` accepts every such value under any locale, so a value the service accepts never fails at the insert), `subject` (1–255 characters), `created_by` + `creator_kind` (humans only), `created_at` | PK `(workspace_id, issuer, subject)`; `UNIQUE (workspace_id, principal_id, issuer)`. Immutable |
| `tokens` | `workspace_id`, `id`, `principal_id`, `holder_kind`, `label` (1–200 characters), `secret_hash` (32 bytes), `created_by` + `creator_kind` (humans only), `created_at`, `expires_at` (`CHECK` 1–365 days after `created_at`) | PK `(id)`, `UNIQUE (workspace_id, id)`. Immutable |
| `token_revocations` | `workspace_id`, `token_id`, `revoked_by` + `revoker_kind` (humans only), `revoked_at` | PK `(workspace_id, token_id)`; FK to `tokens`. Immutable; `INSERT` only |
| `principal_disablements` | `workspace_id`, `principal_id`, `reason` (1–8,192 bytes), `disabled_by` + `disabler_kind` (humans only), `disabled_at` | PK `(workspace_id, principal_id)`. Immutable; `INSERT` only |

**Disabling a principal** is a human-only operation (`principal disable <handle> --reason`): it appends a `principal_disablements` row (who, why, when) and sets the existing `principals.disabled_at` once, in one transaction that first locks the workspace's active humans `FOR NO KEY UPDATE` (which the key-share locks of foreign-key checks do not wait for, so no deadlock), so the last active human can never be disabled, even by two humans disabling each other at once; an actor disabled while waiting may no longer act. An identity cannot be linked to, and a token cannot be issued to, a disabled principal: both lock the target `FOR SHARE`, so a concurrent disable waits for them. A disabled principal cannot act, in any mode.

**Bootstrap.** On the server host, the operator creates the workspace with the application role and binds the first human to an identity: `cohivela workspace create <slug> --name … --first-human <handle> --first-human-issuer <iss> --first-human-subject <sub>`. The two identity flags are given together or not at all (anything else is a usage error). The issuer must equal `COHIVELA_OIDC_ISSUER` string for string, so a final `/` makes a difference, or the command fails before it touches the database with `invalid` and `rule=issuer_mismatch`; an unset `COHIVELA_OIDC_ISSUER` is a mismatch too. The workspace, the first human and the identity are written in one transaction, and the identity's `created_by` is the first human themself, because no other principal exists yet. The command takes no idempotency key: running it again with the same slug is a `conflict` and writes nothing. The text result gains the line `<handle> linked to <issuer> <subject>`, and `--json` adds `first_human_identity` with `issuer` and `subject`. A person learns their own `sub` from `cohivela login` *(not built yet, §9.6)*, which prints the issuer and subject of the ID token it obtained, locally, before contacting the server; until it exists the `sub` has to come from the provider. That human then adds everyone else through the API (§9.4).

### Idempotency (§7.4)

| Operation | Key | A replay returns |
|---|---|---|
| `token issue` | yes | the token's document **without** the secret, with `secret_shown: false`; the CLI tells the person to revoke it and issue a new one |
| `token revoke` | no | naturally idempotent: revoking a revoked token returns the existing revocation |
| `identity link`, `principal disable` | yes | the original result |

## 9.4 Requests and errors

- Every route except `/healthz` and `/readyz` names its workspace: `/v1/workspaces/{slug}/…`. The server authenticates `Authorization: Bearer …` **within the workspace of the slug**: `tenancy` resolves the slug (the one read before a workspace is set, §9.5) when it matches the credential, for an ID token after the token is verified (§9.3, Verification) and then through `identities`, for a `chv_` token through `tokens`.
- **Before authentication succeeds, every failure is `unauthenticated`**, including an unknown slug, except the limits of §9.7 (429, `overloaded`, the 30-second deadline), a failure of the database or the server (`unavailable`, `internal`), the 503 `issuer_unavailable` below, and the two `not_found` answers given without authentication to a path outside `/v1/workspaces/` and to a non-canonical path (the last bullet of this list), none of which depends on the slug. So a caller without a credential cannot list workspaces. Any other error while a credential is authenticated, such as a grant that refuses the lookup of the credential (SQLSTATE `42501`) or another refusal of the database, is a bug or a broken deployment: it is answered as `internal` (500) with the generic body, and its SQLSTATE goes only to the log line (§9.7). After it, a resource that does not exist is `not_found`. A credential valid in another workspace is simply not valid here: `unauthenticated`.
- The result is the same `tenancy.Actor` the CLI builds, passed to the same services. **Step-up is enforced in `adapter/httpapi`**, per route, before the service is called: the adapter holds the verified `auth_time`, and the services and their kind checks stay unchanged. `adapter/httpapi` verifies ID tokens before any transaction (no network call inside a transaction); `tenancy` then matches the identity or token in the workspace's transaction.
- Bodies are JSON (`Content-Type: application/json`), at most 1 MiB, decoded strictly: an unknown field is `invalid`. Request documents use the field names of the response documents, with handles where the CLI takes handles (the rules are under Request documents below, [ADR-0018](decisions/0018-http-request-documents-use-response-field-names.md)); the expected revision of a proposal or a task move is a body field. The idempotency key is the `Idempotency-Key` header, required for every operation of §7.4, and part of the request scope exactly as in the CLI.
- Responses are the CLI's `--json` documents (`internal/adapter/wire`); a brief over HTTP is the same `cohivela.brief.v1`. They are the same documents once decoded: the server writes `<`, `>` and `&` in strings as JSON escapes (`\u003c` and so on), which the CLI writes as they are, and a JSON parser reads both as the same text. Every success is `200 OK`, for a first call and for a replay alike; a replay returns the result §7.4 and §9.3 define for it (a token without its secret). A document that carries `idempotency_key` in the CLI carries the value of the `Idempotency-Key` header. `GET /me` returns `cohivela.me.v1`: the workspace ID, the slug from the URL and the authenticated principal.
- Every 401 has the same body (`unauthenticated`, "authentication failed", no details), whatever went wrong, and carries `WWW-Authenticate: Bearer`. The one exception is the body of `rule=recent_login_required` (message "recent login required", §9.3), given only to a person whose ID token verified and matched an active human of the workspace; it carries the same header. The internal reason goes only to the server's log (§9.7).
- The server tells credentials apart by shape: a `chv_` prefix is an agent token; exactly three dot-separated segments, at most 16 KiB in all, is an ID token; anything else is refused. So is a request whose `Authorization` header is missing, repeated or not of the form `Bearer <credential>`. The reasons are in §9.7.
- For an ID token the server checks that discovery has succeeded **before** it resolves the slug and before it reads anything of the token but its shape. While it has not, the answer is the 503 `issuer_unavailable` for every slug, known or not, and for every credential of that shape, so that answer cannot be used to list workspaces.
- A path under a workspace that matches no route, including a known path with another method, is `not_found`, and only after authentication. A path outside `/v1/workspaces/` is `not_found` without authentication. A non-canonical path (with `//`, `.` or `..`) is `not_found` before authentication, the same for every slug; `/v1/workspaces/{slug}` without the final slash authenticates like any workspace path. Nothing is redirected. Responses the API writes carry `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.

| Kind | HTTP status |
|---|---|
| `invalid` (also a body over 1 MiB, a bad `Content-Type`, malformed JSON) | 400 |
| `unauthenticated` | 401, with `WWW-Authenticate: Bearer` |
| `forbidden` | 403 |
| `not_found` (also an unknown route under a valid workspace) | 404 |
| `revision_conflict`, `idempotency_conflict`, `conflict` | 409 |
| `unavailable` with `rule=rate_limited` | 429, with `Retry-After` |
| `unavailable` (also the 30-second request deadline; `rule=overloaded` with `Retry-After` when 256 requests are in flight; `rule=issuer_unavailable` when an ID token arrives while discovery has not succeeded, §9.3) | 503 |
| any other error (a bug) | 500, code `internal` |

Over HTTP an `unavailable` body carries at most its `rule` in `details` (a fixed word such as `schema_behind` or `deadline`), never a SQLSTATE or another detail of the database, because the caller may not be authenticated yet; the SQLSTATE is in the server's log line (§9.7). `rate_limited` and `overloaded` keep their own bodies. The CLI in local mode, which reaches the database itself, still prints the details. After authentication, every other error body is the CLI's error document: the kind, the operation and the details, which hold identifiers and conflicting values only (§6.4), including the `sqlstate` and `constraint` of a refusal by the database.

### Routes

All paths below start with `/v1/workspaces/{ws}`. Who may call each route is defined by [03 §3.7](03-domain-model.md#37-authority-matrix), and the services enforce it. **Step-up** marks the step-up operations of 03 §3.7 (the rows in bold); every other route is declared as needing none. **Key** says whether the route requires `Idempotency-Key` (§7.4).

| Method and path | Operation | Who | Step-up | Key | Request document | Response |
|---|---|---|---|---|---|---|
| `GET /me` | `tenancy.Self` | any | no | — | — | `cohivela.me.v1` |
| `GET /principals` | `tenancy.ListPrincipals` | any | no | — | — | `cohivela.principals.v1` |
| `POST /principals` | `tenancy.AddPrincipal` | human | **yes** | yes | `handle`, `kind`, `display_name` (optional; the handle when omitted) | `cohivela.principal.v1` |
| `POST /principals/{handle}/disable` | `tenancy.DisablePrincipal` | human | **yes** | yes | `reason` | `cohivela.principal.v1` |
| `POST /principals/{handle}/identities` | `tenancy.LinkIdentity` | human | **yes** | yes | `issuer`, `subject` | `cohivela.identity.v1` |
| `GET /tokens` | `tenancy.ListTokens` | human | no | — | — | `cohivela.tokens.v1` (never secrets) |
| `POST /tokens` | `tenancy.IssueToken` | human | **yes** | yes | `holder` (the handle of the agent or service), `label`, `expires_in` (optional: `90d` or a Go duration, 1 to 365 days, default 90 days) | `cohivela.token.v1` (the secret only the first time) |
| `POST /tokens/{id}/revoke` | `tenancy.RevokeToken` | human | **yes** | no (naturally idempotent) | none | `cohivela.token.revocation.v1` |
| `POST /tasks` | `task.Create` | any | no | yes | `title`, `objective`, `owner` (a handle), `kind` (optional, default `engineering`), `assignee` (optional, a handle) | `cohivela.task.v1` |
| `GET /tasks/{id}` | `task.Get` | any | no | — | — | `cohivela.task.v1` |
| `POST /tasks/{id}/transitions` | `task.Transition` | any; to `done` or `cancelled`, and reopening: human | no | no (expected revision) | `state`, `expected_revision`, `reason` (optional) | `cohivela.task.v1` |
| `POST /tasks/{id}/subjects` | `task.AddSubject` | any | no | yes | `subject_key` | `cohivela.done.v1` |
| `GET /tasks/{id}/brief` | `brief.Get` | any | no | — | — | `cohivela.brief.v1` |
| `POST /decisions/{subject}/revisions` | `decision.Propose` | any | no | yes | `title`, `context`, `chosen` (`key`, `summary`, `rationale`), `alternatives` (a list of `key`, `summary`, `rejection_reason`), `references` (a list of `label`, `url`), `expected_latest_revision`, `owner` (a handle, required for the first revision), `reconsiders`, `what_changed` | `cohivela.decision.proposed.v1` |
| `GET /decisions/{subject}` | `decision.Show`; with `?revision_no=n`, that revision only | any | no | — | — | `cohivela.decision.v1` |
| `POST /decisions/{subject}/revisions/{n}/decision` | `decision.Decide` | human | **yes** | yes | `outcome` (`accept` or `reject`), `content_hash`, `reason` (required to reject) | `cohivela.decision.decided.v1` |
| `POST /decisions/{subject}/dependencies` | `validity.Declare` | human | **yes** | yes | `dependency_key` | `cohivela.dependency.declared.v1` |
| `POST /dependencies/{key}/versions` | `validity.RecordVersion` | human, service | no | yes | `label`, `content_hash`, `observed_at` (optional, RFC 3339), `source` (optional) | `cohivela.dependency.version.v1` |
| `POST /decisions/{subject}/validations` | `validity.Validate` | human | **yes** | yes | `revision_no`, `content_hash`, `result`, `checks` (a list of `dependency_key`, `seq`), `rationale` | `cohivela.validation.v1` |
| `POST /revalidation/scan` | `validity.Scan` | human, service | no | no (naturally idempotent) | none | `cohivela.revalidation.scan.v1` |
| `GET /revalidation/items` | `validity.ListItems`; `?state=open`, `resolved` or `obsolete` filters | any | no | — | — | `cohivela.revalidation.items.v1` |

A path under a workspace that matches none of these, including one of them with another method, is `not_found` after authentication (above).

### Request documents

- **Fields.** The field names are the ones in the route table; this rule ([ADR-0018](decisions/0018-http-request-documents-use-response-field-names.md)) explains them. A field that carries a fact a response document of [§6.1](06-interfaces.md#output) also carries has that response field's name and shape (`display_name`, `chosen`, `alternatives` with `rejection_reason`, `references`, `reconsiders`, `content_hash`, `revision_no`, `checks`, `state`, `subject_key`, `dependency_key`). A principal named by its handle, where the response names it by ID, is the response field's name without `_id` (`owner`, `assignee`); the one exception is a token's holder, `holder`, which matches the token's `holder_kind`; `POST /principals` takes the new principal's own `handle`. An expected value is `expected_` and the name of the field it was read from: `expected_revision` from a task's `revision`, `expected_latest_revision` from the `latest_revision` of a subject in a brief ([03 §3.6](03-domain-model.md#36-briefs)), which is what an agent reads before it proposes. Two inputs have no counterpart in any response and keep one name each: `expires_in`, a token's lifetime, and `reason`, of a task move or of disabling a principal (a human decision's `reason` is the response field of the same name). The CLI's flags do not change; its remote mode maps them to these fields. Over HTTP a summary may contain `:`, which the CLI's packed `--alt` value cannot. A request document has no `schema` field: the version is the `/v1` of the path.
- **Required fields.** A required field that is missing is `invalid` with `rule=required`. A text field that is empty counts as missing, as a CLI flag given empty does. A required number or object can tell missing from empty, so a `0` is not a missing `expected_revision`, `expected_latest_revision`, `revision_no` or `checks[].seq`; a missing `chosen` is `field=chosen`, and its parts are `chosen.key`, `chosen.summary` and `chosen.rationale`. The rules the service checks keep their own words: a first proposal without `owner` is `invalid` with `field=owner` and `rule=required_for_first_proposal`, and a reject without `reason` has `rule=required_for_reject`.
- **Optional fields.** An optional field that is given must be valid: an empty `expires_in` is `invalid` with `rule=days_or_duration`, an empty `kind` is refused like a kind that does not exist, and an empty `observed_at` has `rule=rfc3339`. An empty `assignee` is none and an empty `source` is `manual`, as in the CLI.
- **Error fields.** The `field` of an error names a field of the request. Where the service names its own input, the adapter renames it: `owner_id` is `owner`, `assignee_id` is `assignee`, `principal_id` is `holder` when a token is issued and `handle` (the path parameter) when a principal is disabled or an identity linked, `to` is `state`, and `checked`, `checked.dependency_key` and `checked.seq` are `checks`, `checks.dependency_key` and `checks.seq`. The kind, the rule and the other details stay as the service gave them.
- **Decide.** `decision accept` and `decision reject` are one route, told apart by `outcome`.
- **Recorded versions.** `dependency record --content-file` has no field: the client computes the hash locally and sends `content_hash`, and the file is never uploaded. `observed_at`, when given, is an RFC 3339 time (`rule=rfc3339`) that is not the zero time (`rule=zero_time`, the service's check); when it is omitted the service takes the current time, and the request hash records it as omitted (§7.4).
- **Validations.** Each entry of `checks` names one declared dependency with `dependency_key` and the `seq` of the version that was checked (`checks.dependency_key`, `checks.seq`). A missing list is an empty one, which is right for a record that declares nothing.
- **Shared parsing.** The lifetime in `expires_in` (`90d` or a Go duration, 1 to 365 days) and the choice of one revision of a record (`revision_no`, `not_found` with `rule=no_such_revision`) are functions of `adapter/wire` (`ParseLifetime`, `OnlyRevision`), as is the reading of a hex SHA-256 (`ParseHash`); the CLI and the HTTP adapter both call them, so the two cannot differ.
- **Identities.** Over HTTP, `issuer` must equal `COHIVELA_OIDC_ISSUER` string for string, or the request is `invalid` with `rule=issuer_mismatch` and nothing is written, as in the bootstrap (§9.3): the server accepts only that issuer's tokens. The CLI's local-mode `identity link` does not check it.
- **No document.** `POST …/tokens/{id}/revoke` and `POST …/revalidation/scan` take no body: one that is not empty is `invalid` with `field=body` and `rule=unexpected`. A `GET` never reads its body.
- **Query parameters.** Only those in the table (`revision_no`, `state`). A query that does not parse is `invalid` with `field=query` and `rule=malformed`. A parameter the route does not list is `invalid` with `field=query` and `rule=unknown_parameter`, so its name is not echoed; a listed one given twice is `invalid` with its own name and `rule=repeated`. `revision_no`, here and as `{n}` in a path, is written in canonical decimal, with no sign and no leading zero (`rule=integer`), from 1 (`rule=min_1`) to 2,147,483,647, the largest the database holds (`rule=max_int32`); a revision the record does not have is `not_found` with `rule=no_such_revision`. An empty `state` is `invalid` with `rule=open_resolved_or_obsolete`, where the CLI takes `--state ""` for every state: a client that wants every item gives no `state`.
- **`Idempotency-Key`.** On a route that takes a key, a missing header, or more than one, is `invalid` with `field=idempotency_key` and `rule=required` or `rule=repeated`; the service checks its format. On a route without a key the header is ignored: those operations are naturally idempotent or guarded by an expected revision.

### Order of checks

A request on a route meets its checks in this order, so the first failure is the one reported, the same way every time:

1. Authentication, the principal's rate limit and, on a step-up route, the step-up check (§9.3). Until then nothing of the request has been read but its method, its path, its `Authorization` header and, from a trusted proxy, `X-Forwarded-For`: no query, no `Idempotency-Key` and no body.
2. Path parameters: a task or token `{id}` must be a UUID in its canonical form, 36 characters with hyphens (`field=task_id` or `field=token_id`, `rule=uuid`), because braces, a `urn:uuid:` prefix or no hyphens would give one resource several paths; `{n}` must be a revision number as under Query parameters (`field=revision_no`). Handles and keys are checked by the service; each key is one percent-encoded path segment (below).
3. Query parameters, then the `Idempotency-Key` header, then the body.
4. Handles resolved to principal IDs through `tenancy`, as the CLI does (§6.1), in their own read.
5. The service call. Its authority checks and its locks apply unchanged, so a token issued to, or an identity linked to, a principal disabled after step 4 is still refused (§9.3); as in the CLI, an owner or assignee may be a disabled principal.

### Lists

`GET /principals`, `GET /tokens` and `GET /revalidation/items` return every row, in a fixed order: principals by handle, tokens newest first, items in the order they were opened, ties broken by ID. Disabled principals and revoked or expired tokens are included, as in the CLI. Revalidation items are never deleted, so without `state` the list holds every resolved and obsolete item as well; a client that wants the open work passes `?state=open`. The default, every item, is the CLI's. HTTP v1 has no pagination; it can be added later as an optional parameter, which leaves the default response unchanged.

Plus `GET /healthz` (liveness) and `GET /readyz` (database reachable, schema current), unauthenticated and without data. Subject and dependency keys contain `/` and `:`; in a path each is one percent-encoded segment. Keys are **identifiers**: they appear in URLs, proxy logs and server logs, so they must not contain secrets (this closes the open point of §7.10).

## 9.5 Row-level security

Defense in depth for tenant isolation ([ADR-0015](decisions/0015-row-level-security-by-workspace.md)):

- Every tenant table enables row-level security with one policy for the application role, `USING` and `WITH CHECK (workspace_id = NULLIF(current_setting('cohivela.workspace_id', true), '')::uuid)`. An unset setting yields NULL, also on a pooled connection that carried a setting in an earlier transaction (where PostgreSQL returns `''`), so the database fails closed with no rows rather than an error.
- `workspaces` may be read without the setting (the slug lookup before a workspace is known); inserting requires `id` to equal the setting. This is the only read without a workspace: `tenancy` first resolves the slug to an ID in its own short transaction, then everything else runs with the setting.
- The policies apply to the application role in **every** mode, so the local CLI, the test helpers and raw-SQL constraint tests set the workspace too.
- The transaction helpers take the workspace explicitly, reject `uuid.Nil` at run time, and run `SELECT set_config('cohivela.workspace_id', $1, true)` first in every transaction (`true`: local to the transaction).
- The owner role owns the tables and bypasses the policies; migrations and maintenance run as the owner. `serve` refuses a role that bypasses them (§9.2).
- `workspaces` has no `UPDATE` policy, so a future `UPDATE` or row lock on it from the application role matches no row until a policy is added.
- Tests, under the application role: for every tenant table, a row of another workspace is invisible; inserting into another workspace is refused (tested on `principals`; the catalog test proves every table has the same policy expression); a transaction without the setting sees nothing, also on a connection reused after one with a setting; a schema test asserts that every tenant table has row-level security and its policy.

## 9.6 Clients

The CLI and MCP talk to the server through one HTTP client package, `internal/adapter/client`; only adapters import `go-oidc` and `oauth2`.

**CLI, remote mode** — chosen by `COHIVELA_SERVER_URL`:

| Rule | Behavior |
|---|---|
| Server URL | Must be `https`, or `http` to a loopback IP literal. Redirects are never followed on an authenticated request |
| Credential | `COHIVELA_TOKEN` if set (agents, scripts); otherwise the stored login. The CLI never falls back from a set but failing `COHIVELA_TOKEN` to the stored login |
| `--as`, `COHIVELA_ACTOR` | A usage error in remote mode |
| Workspace | `--workspace` or `COHIVELA_WORKSPACE`, as in local mode |
| Commands | The same names, flags, text and `--json` output. `principal disable`, `identity link`, `token issue`, `token list` and `token revoke` exist in local mode already and gain this remote mode; new commands: `login`, `logout`, `whoami` |

- `cohivela login` runs the authorization code flow with PKCE, `state` and `nonce`, on a loopback redirect (RFC 8252). It **prints the authorization URL** for the person to open; it starts no process. It prints the issuer and subject it obtained.
- The login is stored in the user's configuration directory (`os.UserConfigDir()/cohivela`, created `0700`), in a file created `0600` atomically and refused if its mode is wider or its owner differs. It records the server URL, issuer and client ID, and the CLI sends its ID token only to that server URL. Windows is not supported for stored logins in 1.0 (use `COHIVELA_TOKEN` or WSL). `cohivela logout` deletes the file and revokes the refresh token at the provider when discovery lists a revocation endpoint.
- If a refresh response has no ID token, the CLI asks the person to log in again.

**MCP.** `cohivela mcp` serves the Model Context Protocol over stdio for one coding agent, as a client of the server, with `COHIVELA_SERVER_URL`, `COHIVELA_WORKSPACE` and `COHIVELA_TOKEN`; it never reads a stored login. At start it calls `GET …/me` and refuses to run unless the token's principal is an `agent`. Its tools in 1.0: `get_task_brief`, `get_task`, `create_task`, `add_task_subject`, `show_decision`, `propose_decision`. There is no tool to accept, reject, validate or declare, and the server would refuse them anyway. Search and listing tools arrive with search (M2).

**Displaying untrusted text.** The CLI's text output escapes control characters (C0 and C1, except newline and tab) in every field written by a principal, so agent text cannot rewrite the terminal before a person decides.

## 9.7 Operations

| Concern | 1.0 behavior |
|---|---|
| Configuration | §7.7 gains `COHIVELA_HTTP_ADDR`, `COHIVELA_HTTP_ALLOW_PLAINTEXT`, `COHIVELA_TLS_CERT_FILE`, `COHIVELA_TLS_KEY_FILE`, `COHIVELA_OIDC_ISSUER`, `COHIVELA_OIDC_CLIENT_ID`, `COHIVELA_STEP_UP_MAX_AGE`, `COHIVELA_SERVER_URL`, `COHIVELA_TOKEN`, `COHIVELA_TRUSTED_PROXIES`; `COHIVELA_LOG_LEVEL` starts being read. `serve` requires `COHIVELA_OIDC_ISSUER` (an `https` URL of at most 2,048 characters, with no user information, query or fragment, in printable ASCII without spaces like an identity's issuer, §9.3) and `COHIVELA_OIDC_CLIENT_ID` (at most 255 characters, no whitespace or control characters). `COHIVELA_STEP_UP_MAX_AGE` is a Go duration in whole seconds, from `1m` to `60m`, default `10m`. Validated at start; secrets are never printed |
| Logging | `log/slog` JSON on stderr, timestamps in UTC, one line per request: `request_id` (a UUIDv7 the server generates and returns as `X-Request-Id`; a client's value is never used), `method`, `route` (the pattern, never the path), `workspace_id`, `actor_id` and `actor_kind`, `status`, `error` (kind), `duration_ms`, `token_id` of a presented agent token, `sqlstate` (the 5-character SQLSTATE code, never the database's message) for a 5xx caused by the database, including an error while a credential is authenticated that is answered as `internal` (§9.4) and a failed `/readyz`, whenever the error carries one (two do not, §9.10), and `failure_reason`, a fixed word from the list below this table, for a 401, for the 503 `issuer_unavailable` or for a failed `/readyz`. Three more kinds of line concern the issuer, and none carries a `request_id`: `issuer request` for each outbound request, with its `target` (`discovery` or `jwks`) and its `outcome` (`ok`: the issuer answered 200; `status`: it answered with another status; `refused`: the limits of §9.3 refused the request and nothing was sent, and a refused request for `jwks` is logged at most once per 60 seconds, so a flood of tokens with unknown key IDs cannot flood the log; `error`: it was sent and no answer came), at level info for `ok` and warn for the rest; a warning that discovery failed at start, with a `reason` of `request_failed` or `http_status`; and an error line `issuer discovery document unusable` with its `rule`, written when a later attempt fetches a document that cannot be used (at most once every 10 seconds). None of them contains a URL, a header, a token or the text of a library error. A request refused before routing (in-flight cap, rate limit) is logged with route `refused_before_routing`, a path no route matches with `unmatched`. A 500 is logged at error level with only the Go type of its cause; a panic is logged with its stack, never its value, and a panic after the response has started aborts the connection. Never secrets, ID tokens, request bodies, paths or content |
| Limits | Read-header 10 s, read 30 s, write 60 s, idle 120 s; headers 64 KiB; body 1 MiB; request deadline 30 s; at most 256 requests in flight. Every request first spends one of its client address's 10 tokens per second; a request that authenticates spends one of its principal's (20 per second, bursts of 40) and, only when that admits it, gets the address token back. So unauthenticated and failed requests, and requests of a principal over its limit, are limited per address; admitted ones per principal. The client address is the TCP peer; when the peer is in `COHIVELA_TRUSTED_PROXIES` (comma-separated IPs or CIDR prefixes), it is the rightmost `X-Forwarded-For` entry that is not a trusted proxy. IPv6 addresses count per /64. `/healthz` is exempt from the in-flight cap and the limits. Credential shape and ID-token signature are checked before any database query. Each limiter holds at most 65,536 keys: when it is full, a sweep drops the buckets that have refilled, at most once per second; until then a new key gets 429, so memory stays bounded and the server fails closed. Log fields stay classes: a non-standard method is logged as `other`. The database pool keeps pgx's default size (the larger of 4 and the number of CPUs) unless `COHIVELA_DATABASE_URL` sets `pool_max_conns`; requests beyond it wait for a connection within their deadline |
| Shutdown | `SIGTERM` stops accepting, lets in-flight requests finish for up to 25 s (the signal does not cancel them), then closes what is left, which cancels their requests, and closes the pool |
| Idempotency keys | `cohivela maintenance prune-idempotency --older-than 7d`, run by the operator with the owner role, e.g. daily from cron |
| Backup and upgrade | `pg_dump`; upgrade = stop, `cohivela migrate up` with the new binary, start. The operator guide documents both, the §9.1 condition and the limits of §9.10 |
| Egress | The server connects only to PostgreSQL and to the issuer's discovery document and `jwks_uri` (HTTPS, 10 s timeout, never inside a transaction), through the proxy that `HTTPS_PROXY` names when it is set, and, on Linux and other Unix systems except macOS, trusting the roots that `SSL_CERT_FILE` or `SSL_CERT_DIR` name when set (§9.3; operator-controlled, §9.10). The CLI connects only to the server and to the issuer's endpoints |

### Failure reasons

The `failure_reason` of a request line is one of these fixed words. The client never sees it (§9.4), except `recent_login_required` and `issuer_unavailable`, which are also the `rule` of their responses.

| Word | When |
|---|---|
| `no_bearer_credential` | The request has no `Authorization` header, more than one, or one that is not `Bearer <credential>` |
| `malformed_credential` | The credential is neither a `chv_` token nor three dot-separated segments in at most 16 KiB |
| `unsupported_credential` | An ID token reached a handler with no issuer configured (`serve` always has one) |
| `malformed` | The slug in the path is not a valid slug, or an agent token does not parse |
| `unknown_workspace`, `unknown_token`, `wrong_secret`, `revoked`, `expired`, `principal_disabled` | An agent token: the workspace or the token does not exist, the secret is wrong, the token is revoked or expired, or its principal is disabled. `expired` is also an ID-token word |
| `malformed_id_token`, `alg_not_allowed`, `expired`, `id_token_rejected`, `azp_mismatch`, `iat_invalid`, `lifetime_too_long`, `subject_invalid` | An ID token refused at the step of the table in §9.3 that names the word |
| `no_active_identity` | A verified ID token whose issuer and subject match no active human of the workspace in the URL: not linked, linked in another workspace, a disabled human, or an unknown slug |
| `recent_login_required` | A verified person on a step-up route without a recent login (§9.3) |
| `issuer_unavailable` | An ID token arrived while discovery has not succeeded (503) |
| `not_ready`, or a `rule` such as `schema_behind` | A failed `/readyz` |

## 9.8 Local mode after 1.0

Local mode (the CLI with a database URL and `--as`) remains for development, demos and single-user use. It verifies no one and is documented as such. The `cohivela_agent` database role planned for a local MCP server is dropped: MCP is an API client.

## 9.9 Work packages

1. **RLS:** explicit workspace in the transaction helpers, slug resolution first, policies on every tenant table, `goose_db_version` read grant, isolation tests. *(built)*
2. **Identities, tokens, disable:** tables, `tenancy` operations (issue, revoke, authenticate, link, disable; the last active human of a workspace cannot be disabled), `unauthenticated` with exit code 6, CLI commands in local mode. *(built)*
3. **`serve` skeleton:** routing, error mapping, limits, logging, health, shutdown, TLS and role checks; token authentication. *(built)*
4. **OIDC verification and step-up** (enforced per route in the adapter) with a fake issuer in tests; bootstrap flags. *(built: ID tokens are verified, the step-up check exists and the bootstrap flags exist)*
5. **Endpoints** for every route, with end-to-end tests over HTTP. *(built)*
6. **Client package and CLI remote mode:** `login`, `logout`, `whoami`, stored login rules, control-character escaping.
7. **MCP** over the API.
8. **Operations:** prune command, operator guide, configuration docs.
9. **1.0 readiness:** the combined architecture, security and QA review; semver freeze of CLI, JSON and HTTP; README and trust-model text.

## 9.10 Known limits of 1.0

| Limit | Why it is accepted |
|---|---|
| Within the step-up window, an agent running as the same OS user as a person who just logged in can use that login for step-up operations; outside it, it can still use the stored login for what needs no step-up (reads, proposals, human-only task moves) | The window is short and configurable; the §9.1 condition removes it |
| An agent token is a bearer token; whoever holds it acts as that agent until it expires or is revoked | Agents can only propose and read; revocation and expiry bound the damage |
| An ID token can be replayed until it expires | Lifetimes are capped at 24 hours; decisions and changes of authority need step-up |
| The stored login file is readable by root, backups and synced configuration directories | Stated in the operator guide; use `COHIVELA_TOKEN` on shared machines |
| Response timing shows whether a token ID exists | Token IDs are not secrets; the secret check is constant-time |
| Operators and anyone with the server's database credentials can act as anyone | Operators are trusted; agents never get database credentials |
| Revoking a token or disabling a principal does not stop a request already in progress | It takes effect on the next request |
| Keys appear in URLs and logs | Keys are identifiers by design (§9.4) |
| Behind a reverse proxy on the same host with `COHIVELA_TRUSTED_PROXIES` unset, every client has the proxy's address, so anyone can use up the 10 requests per second before authentication for everyone; the same holds for clients behind one NAT | `serve` warns at start when it serves plain HTTP without trusted proxies: on loopback, and off loopback with `COHIVELA_HTTP_ALLOW_PLAINTEXT=1`, where it also warns about plain HTTP; the operator guide says to set them |
| There is no cap on open connections; a slow client holds a connection until the read timeouts end it | The reverse proxy or the host limits connections; in-flight requests are capped at 256 |
| The start-up check looks at the role, not the tables: row-level security switched off on a table, or a policy changed after migration, is not detected at start, and a role changed after start is not detected until the next start | Migrations are the only schema changes; the catalog test checks every tenant table's policy |
| The JWKS fetch bound is per process, so a key the provider has just rotated in can be refused for up to a minute | The bound keeps unknown key IDs from becoming traffic against the provider; the person retries after a minute |
| The discovery document is read once per process, so a provider that changes its `jwks_uri` or its algorithms needs a restart of `serve` | Providers rarely change them; reading it once keeps the allowed algorithms and the key source from changing under a running server |
| A valid token that arrives while the key set is fetched for the first time can be refused once with `id_token_rejected` | `go-oidc` starts a new fetch for a token that looked at its empty key cache just before the first fetch finished, and the one-per-minute limit refuses that fetch. The first fetch has cached the keys by then, so the next request is verified. If the first fetch itself fails, no fetch follows for a minute (the row above) |
| `/readyz` does not tell whether the issuer is reachable: a server that could not read the discovery document is ready, and answers every ID token with 503 | Agent tokens and the database do not need the provider. The 503 and the log lines of §9.7 say what is wrong, and an operator who needs an alarm watches them |
| A provider that omits `iat` from its ID tokens cannot be used; one that omits `auth_time` cannot be used for step-up operations | Verification does not guess a missing time. OIDC Core requires `iat` in every ID token, and `auth_time` when `max_age` is requested |
| A request body is at most 1 MiB, so a proposal at every content limit whose text is mostly control characters, which JSON writes as six bytes each, can be refused over HTTP although the CLI in local mode stores it | Ordinary text at every limit of a proposal stays below 1 MiB; the bound keeps one request from holding unbounded memory |
| Lists are not paginated: `GET /principals`, `GET /tokens` and `GET /revalidation/items` return every row. Resolved and obsolete revalidation items are never deleted, so the list without `state` grows with the history of the workspace | One team's principals and tokens are few, and a client that wants the open items passes `?state=open`; the default is the CLI's. Paging can be added later as an optional parameter without changing the default response |
| Two log lines lack the `sqlstate`: a failed `/readyz` whose ping did not reach the database, and a 500 caused by a database error of a class that `postgres.Classify` does not map, which is not an `errs` error | The status, the `failure_reason` of `/readyz` and the Go type of the cause are logged; carrying the SQLSTATE in both cases is planned |
