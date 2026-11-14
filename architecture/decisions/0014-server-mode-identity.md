# ADR-0014: Server mode: OIDC for people, issued tokens for agents, credentials on the server

- **Status:** Proposed
- **Date:** 2026-11-14
- **Deciders:** maintainers

## Context

Cohivela's core promise is that only humans accept, reject or validate decisions. In local mode the actor is whatever `--as` says, so a coding agent with shell access can act as any human ([07 §7.1](../07-cross-cutting.md#71-trust-model)). A 1.0 for teams must enforce the promise. Teams already run an identity provider; agents run unattended and cannot complete an interactive login.

## Decision

- `cohivela serve` is the only holder of database credentials in server mode. Clients authenticate to it over HTTPS.
- **People** authenticate with an OIDC ID token from the one configured issuer. Any standard OIDC provider is supported; no provider-specific code. The server verifies signature (JWKS from discovery), `iss`, `aud` (the configured client ID), `exp` and `iat`, and maps `(iss, sub)` to a human principal through an `identities` row. Claims such as email or name are never used to match.
- **Agents and services** authenticate with tokens issued by a human: high-entropy, stored only as a tagged SHA-256, bound structurally to a principal of kind `agent` or `service`, with an expiry of at most 365 days and human-only revocation. Humans have no tokens.
- The services and their kind checks do not change: the HTTP adapter turns a credential into the same `tenancy.Actor` the CLI builds.
- Dependencies: `github.com/coreos/go-oidc/v3` (Apache-2.0, maintained, widely used; verifies ID tokens with JWKS caching and key rotation over `github.com/go-jose/go-jose/v4`) for verification, and `golang.org/x/oauth2` (BSD-3-Clause, Go project) for the CLI's authorization code flow with PKCE. Writing JWT and JWKS verification by hand is security-critical code with known pitfalls (algorithm confusion, key rotation), which the standard library does not cover.

## Consequences

- "Agents cannot decide" holds against any agent that has only its token, including one that runs arbitrary shell commands, as long as database credentials stay off agent machines. The operator guide states that condition.
- People need an OIDC provider; a team without one can run a self-hosted provider such as Keycloak or Dex.
- The server is stateless: no sessions, no cookies, no CSRF surface. ID tokens are short-lived; the CLI refreshes them.
- New tables `identities` and `tokens` in `tenancy`; new commands and routes ([§9](../09-server-mode.md)); two module dependencies.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Keep local mode and add a separate database role for agents | Prevents misuse through MCP only; an agent with a shell can still use the CLI's credentials | — (kept as a development convenience, documented as untrusted) |
| Server-side sessions with cookies | Adds session storage and CSRF handling; no browser client in 1.0 | A web client is built on the API |
| Access tokens instead of ID tokens | Many providers issue opaque access tokens that a resource server cannot verify without provider-specific introspection | A provider-neutral way to verify access tokens is needed |
| Personal tokens for humans | A token can be copied to an agent machine, which reopens the hole | Never for decisions; possibly read-only tokens later |
| GitHub login | OAuth2 without ID tokens; a second, provider-specific security path | Teams ask for it |
