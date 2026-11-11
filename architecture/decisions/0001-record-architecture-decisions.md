# ADR-0001: Record architecture decisions

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

Cohivela will be developed in the open by people who were not present when early choices were made. Its own product thesis is that decisions lose value when the rejected alternatives and their reasons are lost.

## Decision

Significant design decisions are recorded as ADRs in `architecture/decisions/`, using the template in `0000-template.md` and the process in the folder's README. Each ADR lists the alternatives considered, why each was not chosen, and when to revisit it.

## Consequences

- Contributors can find why the design is the way it is before proposing a change.
- Changing an accepted decision requires a superseding ADR, which keeps history intact.
- Some overhead per significant change; small choices inside a module are exempt.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Decisions only in pull request descriptions | Hard to find later; no single index; no supersession | Never for invariants |
| A wiki | Drifts from the code; not reviewed with the code | — |
| Record decisions in Cohivela itself | The product is not ready; the repository must be readable without it | Cohivela can import and export ADR Markdown |
