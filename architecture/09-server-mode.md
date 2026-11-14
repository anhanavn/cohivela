# 9. Server mode (1.0)

Server mode is how a team runs Cohivela for real: one `cohivela serve` process holds the database credentials, people log in with their organization's OIDC provider, and agents hold only a revocable token. It is the first mode in which **"only humans decide" is enforced**, not just stated ([trust model](07-cross-cutting.md#71-trust-model)). Local mode stays for development, demos and single-user use, and keeps its warning.

Scope for 1.0: one team runs one server against its own PostgreSQL. Hosting many teams as a service is out of scope.

## 9.1 What 1.0 guarantees

| Guarantee | Mechanism |
|---|---|
| An agent cannot accept, reject, validate or declare | Agents hold only an agent token. The token authenticates as a principal of kind `agent`, and the services refuse those operations for that kind ([§3.7](03-domain-model.md#37-authority-matrix)) |
| An agent cannot pretend to be a human | Human requests authenticate with an OIDC ID token signed by the configured issuer; `--as` has no effect in server mode. Database credentials exist only on the server |
| A request reaches only its own workspace | The workspace in the URL selects the target; the credential must belong to it, or the request is `not_found`. Composite keys ([ADR-0007](decisions/0007-tenant-isolation-composite-keys.md)) and row-level security ([§9.5](#95-row-level-security)) back this up in the database |
| A leaked agent token can be stopped | Tokens expire (at most 365 days) and a human revokes them; revocation takes effect on the next request |

What it does **not** guarantee: that the person behind an OIDC login is who the identity provider says (that is the provider's job); that someone with shell access to the server host or its database credentials cannot act as anyone (operators are trusted); that text written by agents is true (it is data, labeled with its author).

## 9.2 Deployment

```mermaid
flowchart LR
  human["Person: cohivela CLI<br/>(OIDC login)"] -- "HTTPS, Bearer ID token" --> proxy
  agent["Coding agent: cohivela mcp / CLI<br/>(agent token)"] -- "HTTPS, Bearer agent token" --> proxy
  proxy["TLS terminator<br/>(reverse proxy) or built-in TLS"] --> serve["cohivela serve<br/>HTTP API /v1"]
  serve -- "application role" --> pg[("PostgreSQL 18")]
  human -. "authorization code + PKCE" .-> idp["OIDC provider"]
  serve -. "discovery, JWKS" .-> idp
```

- One binary, one process. `cohivela serve` listens on `COHIVELA_HTTP_ADDR`. It serves plain HTTP only on a loopback address, for a reverse proxy on the same host; on any other address it requires TLS (`COHIVELA_TLS_CERT_FILE`, `COHIVELA_TLS_KEY_FILE`) and refuses to start without it.
- The server connects with the application role (`COHIVELA_DATABASE_URL`). Migrations stay a separate operator step with the owner role (`cohivela migrate up`); `serve` refuses to start while a migration is pending.
- Clients never hold a database URL. Machines where agents run need only `COHIVELA_SERVER_URL` and an agent token.

## 9.3 Identities and credentials

**Humans** authenticate with OIDC, with any standard OIDC provider ([ADR-0014](decisions/0014-server-mode-identity.md)).

- The server is configured with one issuer (`COHIVELA_OIDC_ISSUER`) and the client ID the CLI uses (`COHIVELA_OIDC_CLIENT_ID`). It discovers the provider's keys (JWKS) and verifies every ID token: signature, `iss`, `aud` equal to the client ID, `exp` and `iat` with at most 60 seconds of clock skew.
- An **identity** links `(issuer, subject)` to one human principal of one workspace. The `sub` claim is the identity; email and name claims are never used to match, because providers let users change them.
- The CLI obtains tokens itself with the authorization code flow, PKCE and a loopback redirect (RFC 8252), and refreshes them with the provider's refresh token. The server is stateless: it keeps no sessions.

**Agents and services** authenticate with **tokens** a human issues.

- A token is `chv_<id>_<secret>`: a UUIDv7 and 32 random bytes from `crypto/rand`, both base32 without padding. The secret is shown once, when created. The database stores only `SHA-256("cohivela.token.v1\n" ‖ secret)`; the server compares in constant time.
- A token belongs to one principal of kind `agent` or `service` (structural: a constant kind column and a foreign key, as for humans-only keys). Humans have no tokens.
- Every token has a label, an expiry (1 to 365 days; default 90), the human who issued it (humans only, structural) and, once revoked, who revoked it and when. Expired or revoked tokens fail authentication.
- Only humans issue and revoke tokens, for agent or service principals of their own workspace.

**Bootstrap.** The operator creates the workspace on the server host with the application role, binding the first human to an identity: `cohivela workspace create <slug> --name … --first-human <handle> --first-human-issuer <iss> --first-human-subject <sub>`. That human then logs in and adds everyone else through the API. A disabled principal fails authentication like an unknown one.

### Tables (owned by `tenancy`)

| Table | Columns | Notes |
|---|---|---|
| `identities` | `workspace_id`, `principal_id`, `principal_kind` (`human`, structural), `issuer` (1–2,048 characters, `https://`), `subject` (1–255 characters), `created_by`, `created_at` | PK `(workspace_id, issuer, subject)`; `UNIQUE (workspace_id, principal_id, issuer)`. Immutable in 1.0 |
| `tokens` | `workspace_id`, `id`, `principal_id`, `holder_kind` (`agent`\|`service`, structural), `label` (1–200 characters), `secret_hash` (32 bytes), `created_by` + `creator_kind` (humans only), `created_at`, `expires_at`, `revoked_at`, `revoked_by` + `revoker_kind` | PK `(id)`, `UNIQUE (workspace_id, id)`. Mutable: `revoked_at`, `revoked_by` only, set once (`CHECK` that both are set together) |

## 9.4 Requests and errors

- Every request names its workspace in the path: `/v1/workspaces/{slug}/…`. The server resolves the slug, then authenticates the `Authorization: Bearer …` credential **within that workspace**: an ID token through `identities`, a `chv_` token through `tokens`. The result is the same `tenancy.Actor` the CLI builds, passed to the same services.
- A new error kind, **`unauthenticated`**: no credential, a malformed, expired, revoked or unknown one, an identity not linked in this workspace, or a disabled principal. HTTP 401, CLI exit code 6, MCP tool error. The message never says which of these it was, so it cannot be used to probe ([ADR-0016](decisions/0016-unauthenticated-error-kind.md)).
- An unknown workspace slug is `not_found` (404), the same as a workspace the credential does not belong to.
- Request bodies are JSON, at most 1 MiB, decoded strictly (unknown fields are `invalid`). Expected revisions, idempotency keys and every other input are body fields, so the request hash covers them as in the CLI; `Idempotency-Key` is a header and required where §7.4 lists the operation.
- Responses are the same versioned documents as the CLI's `--json` output (`internal/adapter/wire`), with the HTTP status of §6.4. A brief over HTTP is byte-for-byte the CLI's `cohivela.brief.v1`.

### Routes

| Method and path | Service call | Who |
|---|---|---|
| `GET /v1/me` | the authenticated actor | any |
| `GET\|POST /v1/workspaces/{ws}/principals` | `ListPrincipals`, `AddPrincipal` | any \| human |
| `POST /v1/workspaces/{ws}/principals/{handle}/identities` | link an identity (new) | human |
| `POST /v1/workspaces/{ws}/tokens`, `POST …/tokens/{id}/revoke`, `GET …/tokens` | issue, revoke, list (new; secrets are never listed) | human |
| `POST /v1/workspaces/{ws}/tasks`, `GET …/tasks/{id}`, `POST …/tasks/{id}/transitions`, `POST …/tasks/{id}/subjects`, `GET …/tasks/{id}/brief` | `task.Create`, `Get`, `Transition`, `AddSubject`, `brief.Get` | per §3.7 |
| `POST /v1/workspaces/{ws}/decisions/{subject}/revisions`, `GET …/decisions/{subject}`, `POST …/decisions/{subject}/revisions/{n}/decision` | `Propose`, `Show`, `Decide` | per §3.7 |
| `POST /v1/workspaces/{ws}/decisions/{subject}/dependencies`, `POST …/dependencies/{key}/versions`, `POST …/decisions/{subject}/validations` | `Declare`, `RecordVersion`, `Validate` | per §3.7 |
| `POST /v1/workspaces/{ws}/revalidation/scan`, `GET …/revalidation/items?state=` | `Scan`, `ListItems` | per §3.7 |
| `GET /healthz`, `GET /readyz` | liveness; readiness (database reachable, schema current) | unauthenticated, no data |

Subject and dependency keys contain `/` and `:`; in a path they are percent-encoded as one segment.

## 9.5 Row-level security

Defense in depth for tenant isolation ([ADR-0015](decisions/0015-row-level-security-by-workspace.md)):

- Every tenant table gets `ENABLE ROW LEVEL SECURITY` and one policy for the application role: `USING (workspace_id = current_setting('cohivela.workspace_id', true)::uuid)` with the same `WITH CHECK`. An unset setting yields NULL and therefore **no rows**: the database fails closed.
- `workspaces` is the exception: any row may be read (a slug is not a secret inside one server, and it must be resolved before the workspace is known); inserting requires `id = current_setting(…)`.
- The transaction helpers take the workspace explicitly and run `SELECT set_config('cohivela.workspace_id', $1, true)` as the first statement of every transaction (`true`: local to the transaction, so a pooled connection never carries it to the next one). Every service already has the actor's workspace; workspace creation sets the new workspace's ID.
- The owner role owns the tables and bypasses the policies; migrations and operator maintenance run as the owner.
- Tests: for every tenant table, a row of another workspace is invisible and cannot be inserted under the application role, and a transaction without the setting sees nothing.

## 9.6 Clients

- **CLI, remote mode.** With `COHIVELA_SERVER_URL` set, every domain command is an HTTP request; the command names, flags, text and `--json` output stay the same. Credentials: a human runs `cohivela login` (browser, PKCE, loopback) and the CLI keeps the refresh token in the user's configuration directory, file mode `0600`; `cohivela logout` deletes it. An agent or script sets `COHIVELA_TOKEN`. `--as` is a usage error in remote mode. New commands: `login`, `logout`, `whoami`, `token create <agent-handle> --label [--expires-in 90d]`, `token list`, `token revoke <id>`, `identity link <handle> --issuer --subject`.
- **MCP.** `cohivela mcp` runs a Model Context Protocol server over stdio for one coding agent, as a client of the server: it needs `COHIVELA_SERVER_URL` and an agent token, calls `/v1/me` at start and refuses to run unless the token's principal is an `agent`. Its tools are those of §6.2; there is still no tool to accept, reject, validate or declare, and the server would refuse them anyway.

## 9.7 Operations

| Concern | 1.0 behavior |
|---|---|
| Configuration | §7.7 gains `COHIVELA_HTTP_ADDR`, `COHIVELA_TLS_CERT_FILE`, `COHIVELA_TLS_KEY_FILE`, `COHIVELA_OIDC_ISSUER`, `COHIVELA_OIDC_CLIENT_ID`, `COHIVELA_SERVER_URL`, `COHIVELA_TOKEN`, `COHIVELA_LOG_LEVEL`. Validated at start; values that contain secrets are never printed |
| Logging | `log/slog` JSON on stderr, one line per request: request ID, method, route pattern (not the raw path, which contains keys), workspace ID, actor ID and kind, status, error kind, duration. Never tokens, ID tokens, request bodies or content (§7.8) |
| Limits and timeouts | Read-header 10 s, read 30 s, write 60 s, idle 120 s; body 1 MiB; per-request context deadline 30 s; a per-credential rate limit of 20 requests per second with bursts of 40, answered with `429` and `Retry-After` |
| Shutdown | `SIGTERM` stops accepting, lets in-flight requests finish for up to 25 s, then closes the pool |
| Idempotency keys | `cohivela maintenance prune-idempotency --older-than 7d`, run by the operator with the owner role (the application role has no `DELETE`), for example daily from cron |
| Backup and upgrade | `pg_dump` of the database; upgrade = stop, `cohivela migrate up` with the new binary, start. The operator guide documents both |

## 9.8 Work packages

Each is designed here and built in the usual way (tests against real PostgreSQL, one review at merge):

1. **RLS:** explicit workspace in the transaction helpers, policies on every tenant table, isolation tests.
2. **Tokens and identities:** tables, `tenancy` services (issue, revoke, authenticate, link), `unauthenticated` error kind, CLI commands in local mode.
3. **HTTP server skeleton:** `cohivela serve`, routing, error mapping, limits, logging, health, shutdown, TLS rules; token authentication.
4. **OIDC verification** in the server, with a fake issuer in tests; bootstrap flags.
5. **Endpoints** for every route of §9.4, with end-to-end tests through HTTP.
6. **CLI remote mode** and `login` / `logout` / `whoami`.
7. **MCP** over the API.
8. **Operations:** prune command, operator guide, configuration docs.
9. **1.0 release readiness:** the combined architecture, security and QA review; semver freeze of CLI, JSON and HTTP; README and trust-model text updated to what 1.0 enforces.
