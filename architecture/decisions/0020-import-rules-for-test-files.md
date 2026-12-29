# ADR-0020: Import rules for test files and test helpers

- **Status:** Accepted
- **Date:** 2026-12-29
- **Deciders:** maintainers (accepted 2026-11-24)

## Context

[ADR-0004](0004-module-boundaries.md) requires an architecture test, `internal/archtest`, for the module boundaries ([issue #14](https://github.com/anhanavn/cohivela/issues/14)). It enforces the forbidden edges of [08 §8.6](../08-system-design.md#86-lld-1--go-packages-and-imports), which mostly do not say how they apply to `_test.go` files or to the `<package>test` helper packages. Read literally, they conflict with other rules and with existing tests:

- GO-LAYOUT-05 forbids `platform/*` to import a domain module, and TEST-ARCH-02 classifies a helper package like its parent. Tests must create workspaces through `tenancy`'s service (TEST-DB-05, TEST-DB-08), so the test of `platform/idempotency` imports `tenancy/tenancytest`.
- Adapters must not import `platform/postgres`, but tests of `cli`, `client`, `httpapi` and `login` import `platform/postgres/postgrestest`.
- GO-LAYOUT-12 lets only `_test.go` files import helpers, but `tenancytest`, whose code is not in a `_test.go` file, imports `postgrestest` and `clocktest`.

No design invariant is affected.

## Decision

The forbidden edges apply to the **direct** imports of each file. A helper package is a `<package>test` subpackage (GO-LAYOUT-12), and its parent is `<package>`.

| Files | Rule |
|---|---|
| Production files | The forbidden edges of §8.6, with the rule for indirect imports below. They never import a helper package |
| `_test.go` files under `internal/` and `cmd/` | The forbidden edges of the package in their directory, with exactly one exception: they may import any helper package |
| Files of a helper package other than its `_test.go` files | The forbidden edges of the parent; they may also import other helper packages |
| `test/e2e` | Not restricted: it is outside `internal/` and holds only test code |

For example, the test of `platform/idempotency` may import `tenancy/tenancytest`, but not `tenancy`.

This narrows the earlier wording of §8.6, which let every test file import `adapter/login`. That exception would let a platform or domain test import an adapter, and nothing needs it: the only test files that import `adapter/login` are in `adapter/cli`, which may import it, and in `test/e2e`, which is not restricted.

One rule covers **indirect** imports, because a direct check cannot see them: through no chain of production imports in this module do `adapter/client`, `adapter/login` or `adapter/mcp` reach `app`, `adapter/httpapi` or `adapter/cli`, and `adapter/client` and `adapter/mcp` do not reach `adapter/login`. The clients of the API then link neither the HTTP server nor the composition root, and MCP does not link the code that reads a stored login. They still link `platform/postgres` and one or more domain modules, through the types of `adapter/wire` and `tenancy`.

## Consequences

- Existing imports comply, so no test has to move.
- No helper package can reach the binary, because no production file imports one.
- A test can reach a forbidden package indirectly, through a helper. This is accepted: the helper is shared, reviewed code, and the test still cannot name the forbidden package itself.
- `internal/archtest` parses the import declarations of the source files. Unlike `go list`, this covers files that a build constraint excludes on the current operating system.
- The change that implements this ADR updates 08 §8.6, [02 §2.7](../02-modules.md#27-enforcing-the-boundaries), GO-LAYOUT-05, GO-LAYOUT-12, GO-LAYOUT-13, TEST-ARCH-01, TEST-ARCH-02 and TEST-DB-05 where their wording differs. 08 §8.6, 02 §2.7 and GO-LAYOUT-12 link here.

## Alternatives considered

| Option | Why not chosen | Revisit when |
|---|---|---|
| Move the table tests of `platform/idempotency` to a package that may import `tenancy` | It separates the tests from the code they cover, and leaves the adapter tests and `tenancytest` unresolved | `platform/idempotency` stops being a platform package |
| Exempt all test files from the rules | A platform test could then import any domain module, and tests would couple packages that the design keeps apart | — |
| List each exception by package | The list grows with every new test and records history, not a rule; TEST-ARCH-03 forbids exceptions that exist only in the test | A helper package needs a narrower audience than all tests |
