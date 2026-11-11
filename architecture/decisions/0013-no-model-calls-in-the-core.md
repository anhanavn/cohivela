# ADR-0013: No model calls in the core

- **Status:** Accepted
- **Date:** 2026-11-11
- **Deciders:** maintainers

## Context

Coding agents already bring their own models. A core that calls a model needs an egress policy, a provider choice, budgets and evaluation, and its output can never be authority anyway.

## Decision

The core makes **no model calls** through the first milestones. Agents call Cohivela, not the other way round. Any later model step (for example drafting a candidate from imported text) runs behind a gateway with an explicit egress policy, budget and timeout, and its output is only ever a proposal.

## Consequences

- The core is deterministic and fully testable.
- No customer content leaves the deployment because of Cohivela.
- Features that would need a model (semantic matching, summarization) wait for an explicit decision.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Built-in LLM summarization of decisions | Requires egress policy and provider choice; adds non-determinism | An egress policy is accepted and an evaluation harness exists |
| Embedding-based re-proposal detection | Advisory at best; needs evaluation against misses | Search work in M2 shows exact matching is insufficient |
