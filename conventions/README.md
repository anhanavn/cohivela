# Engineering conventions

These documents are the rules every change to Cohivela follows, and the rules every review checks. People and review agents use the same rules, the same rule IDs, the same severity scale and the same report format, so two reviews of the same change reach the same verdict.

The [architecture](../architecture/README.md) says **what** the system is. These conventions say **how** code, SQL, tests and documents are written, and **how** they are reviewed. Where a convention and the architecture disagree, the architecture wins and the convention is fixed.

## Documents

| Document | Rule prefix | Covers |
|---|---|---|
| [Go](go.md) | `GO-` | Package layout (`LAYOUT`), naming (`NAME`), service and module contracts (`API`), errors (`ERR`), context (`CTX`), concurrency (`CONC`), time and identifiers (`TIME`), logging (`LOG`), command-line interface (`CLI`), security (`SEC`), comments (`DOC`), dependencies (`DEP`), formatting and static checks (`FMT`) |
| [SQL and migrations](sql.md) | `SQL-` | Tables, columns and constraints (`SCHEMA`), tenant keys and references (`KEY`), queries (`QRY`), transactions (`TX`), concurrency, locks and idempotency (`LOCK`), mapping database errors (`ERR`), roles and privileges (`GRANT`), migrations (`MIG`), indexes (`IDX`) |
| [Testing](testing.md) | `TEST-` | General (`GEN`), pure rules (`UNIT`), database tests (`DB`), concurrency (`CONC`), negative and authority tests (`NEG`), end to end through the CLI and the HTTP API (`E2E`), architecture tests (`ARCH`), evidence (`EVID`), bug fixes (`FIX`) |
| [Documentation](documentation.md) | `DOC-` | What lives where (`WHERE`), keeping documents true (`SYNC`), writing only what is true (`TRUTH`), design pages (`DESIGN`), architecture decision records (`ADR`), writing and formatting (`STYLE`), nothing private in public files (`PUBLIC`), reviewing documentation (`REVIEW`) |
| [Review](review.md) | `REV-` | When reviews happen and who reviews (`PROC`), review order (`ORDER`), what is reviewed (`SCOPE`), evidence (`EVID`), findings (`FIND`), verdict and merge criteria (`VERDICT`), conduct (`CONDUCT`), rules for review agents (`AGENT`), the report template, checklists |

## Rule IDs

Every rule has a stable ID: `<PREFIX>-<AREA>-<NN>`, for example `GO-ERR-02` or `SQL-TX-01`.

- Each area is a section `## <AREA> — <title>` with a table `| ID | Rule | Severity | Why |` and a *How to check* line that says how a reviewer verifies the area from a diff.
- An ID is never reused or renumbered. A new rule takes the next free number in its area.
- A removed rule keeps its row and ID. Its Rule cell reads `*Retired:* <reason>`, followed by `; see <ID>` when another rule replaces it, and its Severity cell reads `—`. A finding never cites a retired rule.
- Review findings cite the rule ID. A finding that no rule covers cites `REV-NEW` and proposes a rule.

## Severity

| Severity | Meaning | Merge |
|---|---|---|
| **blocker** | Breaks a [design invariant](../architecture/README.md#design-invariants), security, tenant isolation or authority; can lose or corrupt data; or the evidence is missing or not real | Must be fixed before merge |
| **major** | A correctness risk, a missing failure-path or concurrency test, or a break in a public contract (CLI, exit codes, JSON, schema) | Must be fixed before merge |
| **minor** | Hurts maintainability or clarity, but behavior is correct | Fixed before merge, unless deferred to a linked issue with a reason |
| **nit** | A style or consistency issue, whether a rule or a preference, with no effect on correctness or clarity | Optional; the author decides |

Each rule declares its **default** severity. A reviewer may raise it when the context makes the impact worse, and says why.

## Changing a convention

Conventions change through a pull request that edits the document, explains why in its description, and gets maintainer approval. A change that affects a design invariant needs a [decision record](../architecture/decisions/README.md) first.
