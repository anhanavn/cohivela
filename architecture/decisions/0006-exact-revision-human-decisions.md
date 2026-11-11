# ADR-0006: Human decisions bind an exact revision and content hash

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

An approval is meaningful only for the content the approver saw. If content can change after approval, or an approval can be attributed to the wrong revision, the approval is worthless. Agents must never be able to approve.

## Decision

- A human decision references `(workspace_id, decision_id, revision_no, content_hash)` through a composite foreign key to the revision, so it cannot exist for content that differs from what was reviewed.
- At most one human decision exists per revision (`UNIQUE`).
- Only the latest revision of a record can be decided.
- Only principals of kind `human` can decide or validate. The service checks it, and the schema enforces it structurally with a constant kind column in the foreign key to `principals`.
- A decision is final. A changed mind is a new revision with a new decision. Expiry never implies approval.

## Consequences

- Concurrent deciders produce exactly one decision.
- A human must pass the hash they reviewed; interfaces must show it.
- A bug in the service still cannot record an agent as the decider.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Approve the record, not a revision | Approval silently applies to later edits | — |
| Allow editing or revoking a decision | Rewrites history; use a new revision instead | — |
| Authority checked only in code | One missed check is enough to break the core promise | — |
