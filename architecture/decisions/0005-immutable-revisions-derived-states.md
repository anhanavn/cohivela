# ADR-0005: Immutable revisions and derived states

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

A decision is evidence. If its text, its rejection reasons or the record of who checked it can be edited in place, nobody can trust what an agent read last week. Several independent facts (revision status, lifecycle, validity, task state) are easy to collapse into one misleading status.

## Decision

- Evidence-bearing rows (revisions, alternatives, human decisions, validations, dependency versions, transition logs) are **immutable**. Corrections create new rows. The application database role has no `UPDATE` or `DELETE` on them.
- Mutable aggregates guard every change with a conditional update (tasks on a revision counter, revalidation items on their `open` state) and append a transition row for every change.
- **Revision status and validity are derived on read** from the immutable rows, never stored as columns.
- Independent dimensions are owned by different modules and never computed from each other.

## Consequences

- History is complete by construction; "what did the brief say on Tuesday" is answerable.
- Derived states cannot drift from their sources.
- Reads do more work (derivation per request). Acceptable at the target size; can be cached later with invalidation, never by storing a second truth.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Mutable rows with an audit table | The audit table becomes the real truth and is easy to bypass | — |
| Full event sourcing | Rebuilding state from events adds complexity the domain does not need | Many read models need replay |
| Stored status columns updated by triggers | Two truths that can disagree after a bug | A measured read performance problem, with a consistency test |
