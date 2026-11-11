# ADR-0010: Revalidation from declared dependencies

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

A decision checked against one version of a contract can become wrong when the contract changes. Inferring relevance from file edits or elapsed time produces noise (every commit invalidates everything) or silence (nothing ever expires).

## Decision

- A decision record **declares** the dependency keys it relies on.
- Dependency versions are **recorded** facts (append-only, with sequence numbers), never detected in the core.
- A human validation stores the exact version of every dependency it checked.
- Validity is **derived** by comparing the latest validation with the latest version of each declared dependency. No validation is `unknown`; time alone never changes validity; an undeclared change changes nothing.
- An idempotent scan routes one revalidation item per change fingerprint to the record's owner and closes items that no longer apply.

## Consequences

- Revalidation is precise and explainable: every `needs_revalidation` points at one version pair.
- It depends on people or integrations declaring dependencies and recording versions; missing declarations show as `not_tracked`, never as `current`.
- Detection from source systems (e.g. a contract file changing in a repository) can be added later as a recorder of versions, without changing the model.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Infer relevance from changed file paths | Noisy and incomplete without precise anchors | A repository integration provides path-level declarations |
| Time-based expiry | Elapsed time does not make a decision wrong; creates alert fatigue | A team needs scheduled review in addition, as a separate signal |
| Store validity as a column | Can drift from its inputs (see ADR-0005) | — |
