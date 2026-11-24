# ADR-0018: HTTP request documents use the field names of the response documents

- **Status:** Accepted; its sentence on where the remote mode maps flags is superseded by [ADR-0019](0019-cli-remote-mode-mapping-egress-errors.md)
- **Date:** 2026-11-19
- **Deciders:** maintainers (accepted 2026-11-19)

## Context

[ADR-0017](0017-http-api-v1-and-api-clients.md) decided that HTTP request bodies are strict JSON documents "with the same fields as the CLI's flags". Specifying every route ([09 §9.4](../09-server-mode.md#94-requests-and-errors)) showed that the CLI's flags and the CLI's `--json` documents ([06 §6.1, Output](../06-interfaces.md#output)) name the same facts differently: `--choose` and `chosen`, an `--alt` reason and `alternatives[].rejection_reason`, `--ref` and `references`, `--reconsider` and `reconsiders`, `--hash` and `content_hash`, `--revision` and `revision_no`, `--name` and `display_name`, `--checked` and `checks`. Several flags also pack parts into one value (`key:summary:reason`, `label=url`, `<dependency>=<seq>`), which has no JSON form of its own, so request fields named after flags would need invented names for those parts anyway.

A client that reads a document and then writes a request about the same thing (a script, the dashboard, the CLI's remote mode) would have to translate between two vocabularies. `/v1` freezes at 1.0, so the choice is made once.

## Decision

- This ADR supersedes one rule of ADR-0017, and only that one: request bodies have "the same fields as the CLI's flags". Everything else ADR-0017 decided stands: routes under `/v1/workspaces/{slug}/…`, strict JSON, expected revisions in the body, the `Idempotency-Key` header, one HTTP status per error kind, responses that are the CLI's `--json` documents, and the CLI and MCP as clients.
- A field of a request document that carries a fact a response document also carries has that response field's name and shape: for example `chosen` (`key`, `summary`, `rationale`), `alternatives` (a list of `key`, `summary`, `rejection_reason`), `references` (a list of `label`, `url`), `reconsiders`, `what_changed`, `content_hash`, `revision_no`, `display_name`, `checks` (a list of `dependency_key`, `seq`).
- A principal named by its handle, where the response names it by ID, is the response field's name without `_id`: `owner`, `assignee`. The one exception is a token's holder, `holder`, matching the token's `holder_kind`.
- An expected value is `expected_` followed by the name of the response field it was read from: `expected_revision` from a task's `revision`, `expected_latest_revision` from the `latest_revision` of a subject in a brief, the document an agent reads before it proposes. That is also the name the domain model and the MCP tool `propose_decision` already use.
- An input that no response document carries keeps one name, listed in the route table of §9.4: `expires_in` (a token's lifetime) and the `reason` of a task move or of disabling a principal.
- A request document has no `schema` field; the version is the `/v1` of the path.
- The CLI's flags do not change. The CLI's remote mode maps its flags to these fields in one place, the client package of [09 §9.6](../09-server-mode.md#96-clients).

## Consequences

- One vocabulary for reading and writing: a client can copy a field from a document into the next request unchanged, and the dashboard learns one set of names.
- The CLI's flags and the HTTP fields differ for some facts; the mapping lives in one place, and the route table of §9.4 lists every request field.
- §9.4 states the naming rule so that a reviewer can check every request field against the response documents.
- The request fields freeze with `/v1` at 1.0 ([06 §6.5](../06-interfaces.md#65-compatibility)).

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Fields named after the CLI's flags, as ADR-0017 said | Two names for one fact between a request and its response; the packed flag values need invented names anyway | — |
| Rename the CLI's flags to the response names | Breaks every CLI script for a cosmetic gain, and long flags such as `--rejection-reason` inside a repeatable `--alt` are no clearer | The CLI's flags are redesigned for another reason |
| Accept both spellings in requests | Two spellings forever, against one spelling per name ([DOC-DESIGN-03](../../conventions/documentation.md#design--design-pages)) | — |
