# ADR-0014: Server mode: OIDC with step-up for people, issued tokens for agents, credentials on the server

- **Status:** Accepted; its sentences on clients over HTTPS and on the CLI's egress are superseded by [ADR-0019](0019-cli-remote-mode-mapping-egress-errors.md)
- **Date:** 2026-11-14
- **Deciders:** maintainers (accepted 2026-11-15)

## Context

Cohivela's core promise is that only humans accept, reject or validate decisions. In local mode the actor is whatever `--as` says, so a coding agent with shell access can act as any human ([07 §7.1](../07-cross-cutting.md#71-trust-model)). A 1.0 for teams must enforce the promise. Teams already run an identity provider; agents run unattended and cannot complete an interactive login. Coding agents often run on a developer's machine as the developer's own OS user, where they can read the developer's files and reach their browser session.

## Decision

- `cohivela serve` is the only holder of database credentials. Clients authenticate to it over HTTPS ([§9](../09-server-mode.md)).
- **People** authenticate with an OIDC ID token from the one configured issuer; any standard provider, no provider-specific code. The server verifies signature (an allow-list of algorithms), `iss`, `aud` and `azp`, `exp`, `iat` and lifetime, and maps `(iss, sub)` to a human principal through an `identities` row. Email and name claims are never used to match.
- **Step-up.** The step-up operations, defined once in [03 §3.7](../03-domain-model.md#37-authority-matrix) (accept, reject, declare, validate, add or disable a principal, link an identity, issue or revoke a token), require an ID token whose `auth_time` is recent (default 10 minutes). Refreshed tokens keep the original `auth_time`, so a stored refresh token alone cannot perform them. Other human-only operations (task moves to `done` or `cancelled`, reopening, listing tokens) need no step-up: they change no decision and no authority. `adapter/httpapi` enforces step-up per route.
- **Agents and services** authenticate with tokens a person issues: high-entropy, stored only as a tagged SHA-256, bound structurally to a principal of kind `agent` or `service`, expiring within 365 days, revoked by an append-only row. People have no tokens.
- The services and their kind checks do not change; the HTTP adapter turns a credential into the same `tenancy.Actor` the CLI builds. ID tokens are verified in `adapter/httpapi` before any transaction; only adapters import the OIDC libraries.
- **The guarantee is conditional, and documented as such:** it holds fully when agents cannot read the person's CLI login or use their browser session (a separate OS account, a container, a VM). Without that, step-up still blocks a stolen refresh token, except within the step-up window.
- **Egress** (GO-SEC-04): the server connects to PostgreSQL and to the issuer's discovery document and `jwks_uri`; the CLI connects to the server and to the issuer's authorization, token and revocation endpoints. All over HTTPS with a timeout, never inside a transaction.
- **Dependencies** (GO-DEP-01): `github.com/coreos/go-oidc/v3` (Apache-2.0) to verify ID tokens with JWKS caching and key rotation, and `golang.org/x/oauth2` (BSD-3-Clause, Go project) for the CLI's authorization code flow with PKCE. JWT and JWKS verification is security-critical code with known pitfalls (algorithm confusion, key rotation) that the standard library does not cover. Exact versions and their audit go into the pull request that adds them.

## Consequences

- "Agents cannot decide" holds against any agent that has only its token, including one that runs arbitrary shell commands, under the stated condition.
- People re-authenticate (`prompt=login`) before step-up operations after the window expires: a small, deliberate friction.
- People need an OIDC provider that honors `max_age` and returns `auth_time`; a team without one can self-host Keycloak or Dex.
- The server keeps no sessions, so there are no cookies and no CSRF surface.
- New `tenancy` tables (`identities`, `tokens`, `token_revocations`, and `principal_disablements`, which records who disabled a principal and why), new commands and routes, and two module dependencies.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| A separate database role for a local agent connection | Prevents misuse through MCP only; an agent with a shell still has the CLI's credentials | — |
| No step-up, only the documented condition | A refresh token in a readable file would let any same-user agent decide | — |
| Interactive re-authentication for every human-only action | Strongest, but tiring when deciding several revisions in a row | A team asks for it (a window of zero) |
| Server-side sessions with cookies | Adds session storage and CSRF handling; no browser client in 1.0 | A web client is built on the API |
| Access tokens instead of ID tokens | Many providers issue opaque access tokens that cannot be verified without provider-specific introspection | A provider-neutral way to verify access tokens is needed |
| Personal tokens for people | A token copied to an agent machine reopens the hole | Never for human-only actions |
| GitHub login | OAuth2 without ID tokens; a second, provider-specific security path | Teams ask for it |
