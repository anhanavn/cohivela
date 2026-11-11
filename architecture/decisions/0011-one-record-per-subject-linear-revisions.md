# ADR-0011: One record per subject with linear revisions

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

To detect that a rejected idea came back, the system must know which proposals answer the same question. To bind approvals exactly, a reviewer must decide one specific content, and should see the newest thinking first.

## Decision

- A decision record answers one question, identified by a **subject key** unique within the workspace. The first proposal for a subject creates the record.
- Revisions form a **single line**. A proposal states the latest revision it was based on; only the latest revision can be decided; older undecided revisions become `bypassed`.
- Options carry normalized **option keys**. A proposal whose chosen option was previously rejected under the same subject is either a declared reconsideration (with what changed) or flagged as not acknowledged. Matching is exact on option keys in the first version.

## Consequences

- Re-proposal detection is deterministic and testable.
- Competing proposals must be serialized: the second proposer re-reads and proposes on top.
- Similar ideas under different option keys or subjects are not detected; this limit is documented and is the target of later search work.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Several open proposals per subject (branches) | Needs merge and sibling-decision rules; harder to bind approvals | A team regularly needs to compare parallel proposals |
| Free-text similarity for re-proposals | Non-deterministic, unexplainable misses and false positives | M2 search, as an advisory signal next to exact matching |
| Records without subjects, linked by tags | No stable notion of "the same question" | — |
