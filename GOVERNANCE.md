# Governance

This document describes how decisions are made in the Cohivela project and how people take on responsibility. It will evolve as the community grows; changes to it go through a pull request like any other change.

## Roles

| Role | Who | Can |
|---|---|---|
| **User** | Anyone using Cohivela | Open issues, join discussions |
| **Contributor** | Anyone whose pull request was merged | Everything a user can; be assigned issues |
| **Maintainer** | The founding maintainer, who owns the repository, and anyone added under [Becoming a maintainer](#becoming-a-maintainer). A published list of maintainers (`CODEOWNERS` or `MAINTAINERS.md`) is planned; it does not exist yet | Review and merge pull requests, triage issues, accept decision records, cut releases |

## How decisions are made

1. **Everyday changes** are decided in pull request review. A change merges when it meets the merge criteria of [conventions/review.md](conventions/review.md#verdict--verdict-and-merge-criteria) (REV-VERDICT-02), which include the required reviews, real test evidence and a maintainer's approval.
2. **Significant design changes** (see [CONTRIBUTING.md §8](CONTRIBUTING.md#8-changes-that-need-extra-care)) are proposed as an [architecture decision record](architecture/decisions/README.md) and discussed in its pull request for at least five working days, unless urgent for security.
3. Maintainers seek **consensus**. If consensus is not reached, the project lead decides and records the reasoning and the rejected options in the decision record.
4. Decisions are reversible by the same process: a new decision record that supersedes the old one.

While the project is pre-alpha, the founding maintainer acts as **project lead**. This is expected to change to a maintainer vote once there are at least three active maintainers.

## Becoming a maintainer

A contributor who has made sustained, high-quality contributions (code, review or documentation) over several months, and who understands the design invariants, can be nominated by an existing maintainer. Maintainers accept the nomination by consensus. Maintainers who are inactive for six months may be moved to emeritus status and can return by asking.

## Scope of the open-source project

The core in this repository (domain model, storage, CLI, MCP server and HTTP API) is developed in the open. Everything needed to run Cohivela securely for a team (authorization, tenant isolation, audit history, data export) belongs in this repository. Clients such as a web dashboard may be developed separately and use only the public API; the core never depends on them.

## Code of Conduct

All participants follow the [Code of Conduct](CODE_OF_CONDUCT.md). Maintainers enforce it.
