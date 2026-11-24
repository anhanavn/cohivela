# ADR-0016: An `unauthenticated` error kind

- **Status:** Accepted; the first sentence of its rule on what a message says is superseded by [ADR-0019](0019-cli-remote-mode-mapping-egress-errors.md)
- **Date:** 2026-11-14
- **Deciders:** maintainers (accepted 2026-11-15)

## Context

Server mode authenticates every request. A missing or bad credential is not `forbidden` (the caller is not known, so there is nothing to forbid) and must not look like `not_found` (clients need to know to log in again). The error kinds and exit codes are a public contract ([06 §6.4](../06-interfaces.md#64-error-model)).

## Decision

- Add the kind `unauthenticated`: no credential; a malformed, expired, revoked or unknown token; an ID token that fails verification; an identity not linked in the workspace; a disabled principal; and, before authentication succeeds, an unknown workspace slug, so slugs cannot be listed.
- HTTP status 401 with `WWW-Authenticate: Bearer`; CLI exit code **6**; an MCP tool error.
- The message and details never say which case occurred. The one exception is `rule=recent_login_required`, given only after the ID token verified, when a step-up operation needs a recent login ([ADR-0014](0014-server-mode-identity.md)). The server logs the internal reason, never the credential.

## Consequences

- Clients can react to one kind: refresh or log in again.
- Exit code 6 is new and keeps its meaning once released; existing codes do not change.
- `platform/errs`, the CLI exit-code map, the HTTP status map and §6.4 are updated together.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Reuse `forbidden` | Conflates "who are you?" with "you may not"; clients cannot tell when to log in | — |
| Reuse `not_found` for everything | Hides the need to authenticate from legitimate clients | Per-record permissions need masking (07 §7.10) |
