# ADR-0019: CLI remote mode: where flags are mapped, where the CLI connects, what its login errors say

- **Status:** Proposed
- **Date:** 2026-11-24
- **Deciders:** to be filled in by the maintainer who accepts it

## Context

The detailed design of the CLI's remote mode, written for [09 §9.6](../09-server-mode.md#96-clients), needs something other than what these sentences of three accepted ADRs say, all written before that design existed:

- [ADR-0018](0018-http-request-documents-use-response-field-names.md): "The CLI's remote mode maps its flags to these fields in one place, the client package of 09 §9.6." One command implementation serves local and remote mode, so that text and `--json` exist once. Both modes then need the request document, and the client package is only one of its two users.
- [ADR-0014](0014-server-mode-identity.md), Egress: "the CLI connects to the server and to the issuer's authorization, token and revocation endpoints". The person's browser opens the authorization endpoint, not the CLI. The CLI verifies the ID token's signature and finds the endpoints by discovery, so it also needs the discovery document and the key set. Two more sentences of ADR-0014 are too strict for one case, because §9.6 lets the server URL be `http` when its host is a loopback IP literal: "Clients authenticate to it over HTTPS" (Decision) and "All over HTTPS with a timeout, never inside a transaction" (Egress).
- [ADR-0016](0016-unauthenticated-error-kind.md): "The message and details never say which case occurred", with one exception. The rule keeps the **server** from telling a stranger what was wrong. The CLI in remote mode also reports, with the same kind, what happened to a login on the person's own machine. A bare "not authenticated" would not tell a person whether to log in, remove a file or use the right account.

Design invariants are not affected: authority stays on the server, and a client-side rule grants nothing.

## Decision

This ADR supersedes those sentences and nothing else. Everything else in ADR-0014, ADR-0016 and ADR-0018 stands.

- **Mapping (instead of the sentence in ADR-0018).** Each command that has a remote mode maps its flags to the request of its route once, in `adapter/cli`, for both modes, using the request documents of `adapter/wire`. `adapter/client` takes request documents and encodes them; it maps no flags. The CLI's flags do not change.
- **Egress of the CLI (instead of the clause in ADR-0014).** The CLI in remote mode connects to the server and, only for a login, a renewal or a logout, to the hosts of the issuer (its discovery document), of `token_endpoint`, of `jwks_uri` and of `revocation_endpoint`. It never connects to the authorization endpoint: it prints that URL for the person's browser. This replaces both HTTPS sentences of ADR-0014 for the clients: a client connects to the server over HTTPS, or over `http` when the server URL has a loopback IP literal as its host, and to the issuer's hosts over HTTPS only; every connection has a timeout and none is made inside a transaction. The egress of the server does not change.
- **What `unauthenticated` says (instead of the first sentence of that rule in ADR-0016).** The **server's** message and details never say which case occurred, with the one exception of `recent_login_required`, as before. An `unauthenticated` error that the **CLI** makes itself, about a login, carries a `rule`, one of the fixed words that [09 §9.6](../09-server-mode.md#96-clients) lists. It holds no token, code, claim value, path, URL or text of the provider.

## Consequences

- A command's flags are mapped in one place for both modes; MCP, which has no flags, builds the same request documents itself.
- `adapter/client` stays free of the CLI's flags and of logins.
- The CLI makes one or two more kinds of request to the provider than ADR-0014 listed, and one fewer. Tests assert the hosts it contacts.
- A person sees why a login failed; the server's 401 is unchanged and tested as it is.
- The login rules are part of the CLI's contract from 1.0: a word never changes its meaning, and new ones can be added.
- On acceptance, the status lines of ADR-0014, ADR-0016 and ADR-0018 and their index rows say which sentences are superseded by this ADR, as ADR-0017's do for ADR-0018; the design pages drop the word "proposed". No code that relies on this ADR merges before that.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Correct the sentences in place | They are decisions, not factual errors: the mapping, the egress and what an error may say change, and a reader of the history should see that and why | — |
| Map the flags inside `adapter/client` | Local mode would need its own mapping, so two mappings and two renderings of every command; or local mode would go through the API client | Local mode is removed |
| Rely on TLS to the token endpoint and skip the signature, so the CLI needs no key set | [OIDC Core §3.1.3.7](https://openid.net/specs/openid-connect-core-1_0.html#IDTokenValidation) allows it, but the subject the CLI prints is what an operator links, and the same checks on both sides can be tested with one table | — |
| One bare `unauthenticated` for every login failure | Every cause looks the same to the person who must fix it, and hides nothing from anyone: the caller is that person | — |
