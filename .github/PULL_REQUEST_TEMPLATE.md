<!--
Thank you for contributing. Please fill in every section; write "n/a" where a
section does not apply. See CONTRIBUTING.md for the full workflow.
-->

## What and why

<!-- What does this change do, and why is it needed? Link the issue. -->

Closes #

## How

<!-- The approach, and any alternative you considered and rejected (with the reason). -->

## Invariants and risk

- [ ] Does not weaken any design invariant (architecture/README.md), or an accepted decision record is linked: <!-- ADR-NNNN -->
- [ ] Tenant-owned queries filter by `workspace_id`; new foreign keys are composite
- [ ] Versioned writes use expected revisions; creates use idempotency keys
- [ ] Authority checks cover the `agent` kind with a negative test
- [ ] No content, secrets or connection strings in logs or error messages

## Evidence

<!-- Paste the real output. Output that was not actually run is not evidence. -->

<details><summary><code>make check</code></summary>

```text
```

</details>

<details><summary><code>make test-db</code> (required when persistence changes)</summary>

```text
```

</details>

## Checklist

- [ ] Commits follow Conventional Commits and are signed off (`git commit -s`)
- [ ] Tests cover failure paths, and concurrency where relevant
- [ ] `architecture/` updated if behavior or design changed
- [ ] `CHANGELOG.md` updated under *Unreleased* for user-visible changes
