# ADR-0017: HTTP API v1, with the CLI and MCP as its clients

- **Status:** Accepted. Its rule that request bodies have the same fields as the CLI's flags is to be superseded by [ADR-0018](0018-http-request-documents-use-response-field-names.md) (Proposed); the rest stands
- **Date:** 2026-11-14
- **Deciders:** maintainers (accepted 2026-11-17)

## Context

1.0 needs one network interface that people, agents and later the dashboard use with the same rights ([06 §6.3](../06-interfaces.md#63-http-api-designed-for-10-being-built-healthz-readyz-and-get-me-with-agent-tokens-and-oidc-id-tokens-exist)). The earlier sketch used workspace-less paths and `If-Match` for expected revisions, and planned a local MCP server connected to the database with its own `cohivela_agent` role. `/v1` freezes at 1.0 ([§6.5](../06-interfaces.md#65-compatibility)).

## Decision

- Every route is under `/v1/workspaces/{slug}/…`, except `/healthz` and `/readyz`; a credential authenticates only within that workspace ([§9.4](../09-server-mode.md#94-requests-and-errors)).
- Request bodies are strict JSON documents with the same fields as the CLI's flags. Expected revisions are body fields, not `If-Match`; the idempotency key is the `Idempotency-Key` header. Each error kind has one HTTP status.
- Responses are exactly the CLI's `--json` documents (`internal/adapter/wire`), so a script, an agent and the CLI see one shape.
- The CLI in remote mode and `cohivela mcp` are clients of this API through one package, `internal/adapter/client`. MCP no longer connects to the database; the planned `cohivela_agent` role is dropped.

## Consequences

- One contract to version, test and freeze; the CLI's remote mode tests the API as a side effect.
- An agent machine never needs a database URL, which is the condition for the guarantee of [ADR-0014](0014-server-mode-identity.md).
- Every remote command costs an HTTP round trip; acceptable for interactive and agent use.
- `serve` and `/readyz` check that the schema is current, so the application role gets `SELECT`, and only `SELECT`, on goose's `goose_db_version` (migration 00013); it still cannot change it or migrate.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| `If-Match` for expected revisions | A second place for an input the request hash must cover; the CLI and API would differ | — |
| Workspace-less paths with the workspace taken from the credential | A person linked in two workspaces is ambiguous; RLS needs the workspace before authentication | — |
| Local MCP over a `cohivela_agent` database role | Puts database credentials on the agent's machine and is no boundary against a shell | — |
| gRPC | A second toolchain and generated code for no gain for one team | High-volume integrations need it |
