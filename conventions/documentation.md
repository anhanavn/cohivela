# Documentation conventions

Cohivela is documentation-first. The design is written and reviewed before the code, and a change is not done until every document it affects is true again. These rules cover what is written where, how documents stay accurate and in sync with the code, how they are written, what must never appear in a public file, and what a documentation review checks. They apply to every tracked file that people or agents read: Markdown documents, code comments, test messages, templates, configuration comments and agent instruction files. Pull request descriptions follow them too. The STYLE rules apply to Markdown documents only; code comments also follow the comment rules of their language, such as the `GO-DOC` rules in [go.md](go.md). Rule IDs and severities follow [the conventions index](README.md).

## WHERE — What lives where

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-WHERE-01 | Each kind of content has one home (table below), and other files link to that home instead of restating it. The exceptions are a repetition an architecture page requires (DOC-WHERE-02) and a checkable restatement that DOC-WHERE-02 allows. Such a copy matches its source and links back to it. | minor | Copies drift apart, and readers cannot tell which copy is true. |
| DOC-WHERE-02 | Only `architecture/` defines the design. Conventions, `CONTRIBUTING.md`, `README.md` and agent instruction files link to the design section instead of defining design rules. A convention or summary may restate a design rule as a checkable rule only when it links the architecture section and keeps its meaning; a restatement that changes the meaning is the finding. Where an architecture page requires public documentation to repeat one of its sections, as [§7.1](../architecture/07-cross-cutting.md#71-trust-model) does for the trust-model table, the copy is unchanged, links back to its source, and claims no more than the source; any other public document links to the section instead of copying it. | major | A second wording of a design rule that changes its meaning is how wrong implementations start. |
| DOC-WHERE-03 | When two documents disagree, the source wins and the other document is fixed in the same pull request. Accepted ADRs and the prose pages of `architecture/` win over `08-system-design.md`, `architecture/` wins over `conventions/`, and a home wins over any summary of it, such as the coding standards in `CONTRIBUTING.md` or the rules in `CLAUDE.md` and `.claude/agents/`. | major | People and agents need one answer. The order matches [08-system-design.md](../architecture/08-system-design.md) and [the conventions index](README.md). |
| DOC-WHERE-04 | A code comment explains *why*: the constraint, the invariant it protects or the alternative it rejects. When it enforces a design rule that is not obvious from the code, it cites the architecture section or ADR. It does not restate what the code does or narrate change history. Go comments follow GO-DOC-03 in [go.md](go.md), which states the same rule. | minor | The code shows *what* and git keeps the history. Only a comment keeps the reason next to the code. |
| DOC-WHERE-05 | Every public document is linked from `README.md` or `CONTRIBUTING.md`, the [architecture reading order](../architecture/README.md#reading-order), the [conventions index](README.md#documents) or the [ADR index](../architecture/decisions/README.md#index). | minor | Nobody reads an unlinked document, so it goes stale without anyone noticing. |

| Content | Home |
|---|---|
| Pitch, status, development quick start, roadmap | `README.md` |
| The design: what the system is and the rules it follows (binding) | `architecture/` (pages 01–08) |
| Every domain term, one definition each | [`architecture/glossary.md`](../architecture/glossary.md) |
| Why a significant design choice was made and what was rejected | [`architecture/decisions/`](../architecture/decisions/README.md) (ADRs) |
| How code, SQL, tests and documents are written and reviewed | `conventions/` |
| Workflow: setup, branches, commits, pull requests, releases | `CONTRIBUTING.md` |
| User-visible changes per release | `CHANGELOG.md`, in the [Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/) format |
| Governance, security reporting, conduct | `GOVERNANCE.md`, `SECURITY.md`, `CODE_OF_CONDUCT.md` |
| Instructions for coding agents | `CLAUDE.md`, `.claude/agents/`: summaries that link to the homes above |
| Local development settings | `.env.example`. The variables themselves are defined in [architecture §7.7](../architecture/07-cross-cutting.md#77-configuration) |
| The reason behind a piece of code | A code comment next to it |

How to check: for each added paragraph, find its home in the table. Search for an existing definition of the same rule or term (`git grep -n '<term>'`). For a restated design rule, confirm that it links its architecture section and means the same thing. When the diff touches a section that an architecture page requires public documentation to repeat (the §7.1 trust-model table), or a public document that summarizes it (such as `SECURITY.md`), compare it with the source row by row: a copy matches every row, and a summary claims no more than any row. Confirm that each new document is linked from one of the places DOC-WHERE-05 names.

## SYNC — Keeping documents true

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-SYNC-01 | A change to behavior, an interface or the design updates every affected document (map below) in the same pull request. The work is not done, and is not merged, while one of them is stale. | major | Readers and agents act on the documents. A stale document gives wrong instructions to every one of them. |
| DOC-SYNC-02 | The design changes first. When code must differ from `architecture/`, the affected page changes in the same or an earlier pull request, with an accepted ADR where [When to write one](../architecture/decisions/README.md#when-to-write-one) requires it. | major | [The architecture](../architecture/README.md) is binding. Code that quietly departs from it makes the design untrustworthy. |
| DOC-SYNC-03 | Every user-visible change adds an entry under `## [Unreleased]` in `CHANGELOG.md`, in one of the Keep a Changelog categories (`Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, `Security`). The entry is written for users, and a breaking change says that it breaks. | minor | Users read the changelog, not the commit log. Before 1.0, breaking changes are allowed but always listed ([CONTRIBUTING §10](../CONTRIBUTING.md#10-releases)). |
| DOC-SYNC-04 | A rename or a removal leaves no stale reference. Search the whole repository for the old name, path, flag, variable or heading anchor, and update every hit. History keeps the name it was written with: accepted ADRs after the first public release (DOC-ADR-05), released sections of `CHANGELOG.md`, and a changelog entry that names the old item. | minor | A link or name that no longer resolves sends readers and agents to something that is not there. History that is rewritten no longer says what was true at the time. |
| DOC-SYNC-05 | A version stated in a document matches its source of truth: Go in `go.mod`, PostgreSQL in the `compose.yaml` image tag, libraries in `go.mod`. Changing the source updates every document that states it. | minor | Contributors set up the stated version. A wrong one costs them hours. |
| DOC-SYNC-06 | Agent instruction files (`CLAUDE.md`, `.claude/agents/`) change in the same pull request as the rules they summarize. | minor | Agents follow instructions literally, so a stale instruction produces wrong work every time it runs. |

| When this changes | Update in the same pull request |
|---|---|
| CLI command, flag, output, `--json` shape or exit code | [06-interfaces.md §6.1](../architecture/06-interfaces.md#61-cli); [07-cross-cutting.md §7.4](../architecture/07-cross-cutting.md#74-idempotency) when the command takes an idempotency key; `README.md` if the quick start or an example changes; `CHANGELOG.md` |
| Error kind or its mapping | [02-modules.md §2.3](../architecture/02-modules.md#23-platform-packages) (`platform/errs`), [04-data-model.md §4.9](../architecture/04-data-model.md#49-mapping-database-errors), [06-interfaces.md §6.4](../architecture/06-interfaces.md#64-error-model), [08-system-design.md §8.7](../architecture/08-system-design.md#87-lld-2--types-per-module) and [§8.10](../architecture/08-system-design.md#810-lld-5--error-flow) |
| Module, package, import rule or table ownership | [02-modules.md](../architecture/02-modules.md) (§2.2, §2.3, §2.7, §2.8), [04-data-model.md](../architecture/04-data-model.md) (the owning module's section), [08-system-design.md](../architecture/08-system-design.md) §8.3 and §8.6 |
| Table, column, constraint, role, grant or migration rule | [04-data-model.md](../architecture/04-data-model.md); the ownership tables in [02-modules.md §2.2](../architecture/02-modules.md#22-domain-modules) and [08-system-design.md §8.3](../architecture/08-system-design.md#83-hld-3--components) for a new table; [07-cross-cutting.md §7.3](../architecture/07-cross-cutting.md#73-concurrency) and [08-system-design.md §8.9](../architecture/08-system-design.md#89-lld-4--transaction-map) when locks or isolation change |
| Domain concept, state, transition or authority rule | [03-domain-model.md](../architecture/03-domain-model.md), the glossary, and [05-flows.md](../architecture/05-flows.md) when a flow changes |
| New or renamed domain term | [glossary](../architecture/glossary.md), and every page and identifier that uses it, except the history DOC-SYNC-04 keeps |
| Environment variable | [07-cross-cutting.md §7.7](../architecture/07-cross-cutting.md#77-configuration), `.env.example`, the `export` line in `Makefile` when a Make target needs it, and [CONTRIBUTING §7](../CONTRIBUTING.md#7-testing) when tests read it |
| Make target or setup step | `CONTRIBUTING.md` §2, the `CLAUDE.md` command table, the `README.md` quick start |
| Input limit | [07-cross-cutting.md §7.9](../architecture/07-cross-cutting.md#79-limits) and the matching `CHECK` constraints in [04-data-model.md](../architecture/04-data-model.md) |
| What is hashed, a hash tag or its version | [07-cross-cutting.md §7.5](../architecture/07-cross-cutting.md#75-content-hashing), and §7.4 for a request hash |
| Go, PostgreSQL or dependency version | `go.mod` or `compose.yaml`, plus every document that states the version ([§7.12](../architecture/07-cross-cutting.md#712-dependencies) for the reason a dependency was added) |
| A known limit is found or closed | [07-cross-cutting.md §7.10](../architecture/07-cross-cutting.md#710-known-limits-to-close-later) |
| Milestone status | The `README.md` roadmap, the [architecture milestones](../architecture/README.md#milestones-covered) |
| Any user-visible change | `CHANGELOG.md` under *Unreleased* |

How to check: map each changed file to a row of the table. Confirm that the listed documents are in the diff or are unaffected. Read the `CHANGELOG.md` diff. For each renamed or removed item, run `git grep -n '<old name>' -- ':!architecture/decisions/' ':!CHANGELOG.md'`, which must return nothing, then read the hits in those two places by hand: only the history DOC-SYNC-04 keeps may still use the old name.

## TRUTH — Writing only what is true

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-TRUTH-01 | Anything not implemented on the target branch is labeled with its milestone or *(planned)* and is never written as available. This covers commands, flags, variables, modules, tables, files and guarantees. | major | Readers act on documents. A planned feature presented as real is a false statement. |
| DOC-TRUTH-02 | Claims about authority, security and isolation state exactly what the current mode guarantees, as the [trust model](../architecture/07-cross-cutting.md#71-trust-model) does, and never more. | blocker | A decision layer is useful only if its authority claims are honest. Overclaiming security misleads the people who deploy it. |
| DOC-TRUTH-03 | No invented facts: numbers, benchmarks, versions, dates, contacts, email addresses, domains, URLs, user counts, quotes or testimonials. Each factual claim can be verified in the repository or links to its source. | major | One invented fact makes every other statement suspect. |
| DOC-TRUTH-04 | A command or output shown as real was run against the current code and pasted unchanged. Any other output is labeled as target output. | major | The same rule as for pull request evidence: output that was not run is not evidence. |
| DOC-TRUTH-05 | Examples use synthetic data: placeholder people (`alice`, `bob`), reserved domains (`example.com`, `example.org`, `example.net`, RFC 2606), visibly fake identifiers and secrets, and no real host names. Real people, real credentials and customer names in an example are DOC-PUBLIC-02, DOC-PUBLIC-01 and DOC-PUBLIC-03 findings, not findings under this rule. | major | Examples are copied and run. A host that is not reserved can be real and gets the traffic, and an identifier or secret that looks real is mistaken for real data. |
| DOC-TRUTH-06 | Limits and open questions are stated, not hidden or understated. A design limit goes into [§7.10](../architecture/07-cross-cutting.md#710-known-limits-to-close-later), and an undecided point is written as "not specified". | major | Missing data is explicit ([design invariant 5](../architecture/README.md#design-invariants)), and that applies to documents too. |
| DOC-TRUTH-07 | An external link points to the authoritative source. Where a specification is versioned, it points to the version the project follows, for example Keep a Changelog 1.1.0 or Conventional Commits 1.0.0. | minor | Specifications change, and an unversioned link can come to say something else. |

Good (two separate lines from `README.md`, each labeled):

```text
Only `doctor` exists today. The domain commands arrive with the first milestone; see the [roadmap](#roadmap).
```

```text
*Target output for the first milestone; not implemented yet.*
```

Bad: `Run cohivela brief <task> to see what your agent will read.` (presented as available before the command exists).

How to check: for each claim in the diff, find the file that proves it (`go.mod`, `compose.yaml`, `Makefile`, `cmd/`, `internal/`, `architecture/`). Verify each command shown as runnable as DOC-REVIEW-02 describes, and `git grep -n` each named command, flag, variable or package to confirm that it exists or is labeled.

## DESIGN — Design pages

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-DESIGN-01 | Each concept, rule, table layout and state machine is defined once, on the page that owns it in the [reading order](../architecture/README.md#reading-order). Other pages link to that section instead of repeating it. The exception is [08-system-design.md](../architecture/08-system-design.md): its views and summary tables (such as the §8.3 ownership table, which repeats [02-modules.md §2.2](../architecture/02-modules.md#22-domain-modules)) may repeat a definition at another zoom level, and the prose page stays the definition. | minor | One definition cannot disagree with itself. |
| DOC-DESIGN-02 | A diagram that illustrates one rule (a state machine, a flow, a table layout) is drawn once, next to that rule, and `08-system-design.md` links to it, as [§8.11](../architecture/08-system-design.md#811-lld-6--state-machines) does for state machines. The C4 and LLD views in `08-system-design.md` may redraw the system at another zoom level (§8.1 and [§1.5](../architecture/01-overview.md#15-system-context), §8.4 and [§1.7](../architecture/01-overview.md#17-deployment-shapes), §8.6 and [§2.1](../architecture/02-modules.md#21-layers)). When such a view disagrees with a prose page, the prose page wins and `08-system-design.md` is fixed. | minor | A diagram kept apart from its rule drifts away from it. The precedence matches the introduction of [08-system-design.md](../architecture/08-system-design.md). |
| DOC-DESIGN-03 | A name is spelled the same everywhere: documents, glossary, Go, SQL, CLI and JSON. This covers error kinds, states, commands, flags, environment variables, tables and columns. A Go identifier differs only by Go's naming conventions: case, initialisms (`ID`) and the type-name prefix of enumeration constants (GO-NAME-07 in [go.md](go.md)), for example `revision_conflict` → `errs.RevisionConflict`, `workspace_id` → `WorkspaceID`, `in_progress` → `task.StateInProgress`. | major | A second spelling reads as a second concept, and agents match names literally. Names in the CLI and JSON are a public contract. |
| DOC-DESIGN-04 | A new or changed domain term gets its single glossary row, in alphabetical order, in the same pull request. Documents use the term with that meaning only, and never use synonyms for it. | minor | The [glossary](../architecture/glossary.md) promises one meaning in code, documentation and user interfaces. |
| DOC-DESIGN-05 | A design rule is stated so that a reviewer can check code against it. It uses concrete names and values, and says how the rule is enforced (schema, code, test or review) where that is known. | minor | A rule that cannot be checked is not followed. Compare the enforcement table in [§2.7](../architecture/02-modules.md#27-enforcing-the-boundaries). |

How to check: `git grep -n` each concept or name the diff touches, across `architecture/`, `conventions/`, `cmd/` and `internal/`. Expect one definition and one spelling, apart from the repetitions in `08-system-design.md` that DOC-DESIGN-01 and DOC-DESIGN-02 allow. Compare any changed diagram with the rule text beside it, and any changed view in `08-system-design.md` with the prose page it redraws. Confirm that each new term has a glossary row.

## ADR — Architecture decision records

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-ADR-01 | A change to a [design invariant](../architecture/README.md#design-invariants) needs an accepted ADR before it merges. | blocker | The invariants are binding, and changing one is never just a code change. |
| DOC-ADR-02 | A change to anything else listed under [When to write one](../architecture/decisions/README.md#when-to-write-one) needs an accepted ADR before it merges, and the pull request that implements it links the ADR. | major | These changes are expensive to reverse, and reviewers need the rejected alternatives to judge them. |
| DOC-ADR-03 | An ADR is a copy of [`0000-template.md`](../architecture/decisions/0000-template.md) named `NNNN-short-title.md`, with the next free four-digit number. Every section is filled in, the decision is stated so that code can be checked against it, and at least one alternative is listed with why it was not chosen and when to revisit it. | minor | The rejected alternatives and their reasons are the part of a decision that gets lost ([ADR-0001](../architecture/decisions/0001-record-architecture-decisions.md)). |
| DOC-ADR-04 | The status is one of the template values: *Proposed*, then *Accepted* or *Rejected*; an accepted ADR can later become *Superseded by ADR-NNNN*. Only a maintainer accepts. A proposed ADR's pull request contains only the ADR, or the ADR plus a spike. | minor | One status flow keeps the index readable. A small pull request keeps the discussion on the decision. |
| DOC-ADR-05 | After the first public release, an accepted ADR is never edited except for its status. A change is a new ADR that supersedes the old one, and the old ADR's status becomes "Superseded by ADR-NNNN". Before that release, factual corrections found in review may be made in place, in a commit that says so. | major | History stays intact, so readers can see what was decided at the time and why it changed. |
| DOC-ADR-06 | The [ADR index](../architecture/decisions/README.md#index) lists every ADR with its current status, updated in the same pull request as the ADR or its status change. | minor | The index is how readers find decisions. |
| DOC-ADR-07 | The pull request that implements an accepted ADR updates the affected architecture pages, and those pages link to the ADR. | minor | The pages say *what*, the ADR says *why*, and the link joins them. |

How to check: when a diff touches an item under *When to write one*, find the linked accepted ADR. When a diff touches `architecture/decisions/`, compare the ADR with the template, check its number against `ls architecture/decisions`, confirm its row in the index, and confirm that an accepted ADR only had its status changed (after the first public release).

## STYLE — Writing and formatting

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-STYLE-01 | Documents are in English and use glossary terms. They use plain words, short sentences and the active voice, and describe what the system does in the present tense. | minor | Many readers are not native speakers, and agents read every word literally. |
| DOC-STYLE-02 | Headings are in sentence case. A file has one `#` title and does not skip heading levels. Architecture pages keep their section numbers (`## 7.4 Idempotency`). Templates under `.github/` and agent definition files under `.claude/agents/` have no `#` title; their top-level headings are `##`. | nit | Consistent headings give stable anchors and a predictable outline. A template becomes part of another page, and an agent file starts with front matter. |
| DOC-STYLE-03 | Rules, mappings, options and comparisons are tables. Prose carries the reasoning. | nit | Tables can be scanned and checked row by row. |
| DOC-STYLE-04 | Diagrams are Mermaid in fenced blocks tagged `mermaid`, never images. Diagram text contains no semicolons, puts labels with punctuation in double quotes, and breaks lines with `<br/>`. | minor | Mermaid is text, so it is reviewed in the diff. A `;` can end a Mermaid statement and break the diagram. |
| DOC-STYLE-05 | A link to a repository file is relative to the linking file and resolves, including its section anchor. External links use `https`. | minor | Relative links work on GitHub, in clones and in editors. A broken link is a dead end. |
| DOC-STYLE-06 | Markdown documents contain no `TODO`, `TBD` or `FIXME` placeholders. The one exception is a pre-release placeholder: an uppercase token ending in `_TBD`, followed by a sentence saying when it will be filled in (`CONDUCT_CONTACT_TBD` in `CODE_OF_CONDUCT.md`). Every such placeholder is resolved before the first public release. A token in inline code that names an identifier (`context.TODO`) or quotes a code rule is not a placeholder. A `TODO` in code follows GO-DOC-06 in [go.md](go.md). | minor | A placeholder that looks finished gets published by mistake. |
| DOC-STYLE-07 | Identifiers, commands, paths, flags, variables and literal values are in backticks. A fenced code block names its language (`sh`, `go`, `sql`, `text`, `mermaid`). | nit | Readers and agents can tell literal text from prose. |
| DOC-STYLE-08 | Dates use the `YYYY-MM-DD` format, and a stated instant gives its time zone (UTC). | nit | Dates written that way cannot be misread. |
| DOC-STYLE-09 | Markdown prose is not hard-wrapped: one paragraph per line. Files follow [`.editorconfig`](../.editorconfig): UTF-8, LF line endings and a final newline; tabs for Go and the `Makefile`, two-space indentation for Markdown, YAML, SQL and JSON. | nit | Diffs show the changed paragraph, not a re-wrapped block. |

How to check: read the rendered diff. Then run these from the repository root. The first three print nothing when the rules hold. The last one lists the `_TBD` placeholders that must be resolved before the first public release. The placeholder check skips `conventions/`, whose rules quote these tokens, so read placeholders there by hand.

```sh
# DOC-STYLE-05: relative links whose target file does not exist (anchors are checked by hand)
git ls-files '*.md' | while read -r f; do
  grep -oE '\]\([^)[:space:]]+\)' "$f" | sed -E 's/^\]\(//; s/\)$//; s/#.*//' |
    grep -vE '^(https?:|mailto:|$)' | while read -r l; do
      [ -e "$(dirname "$f")/$l" ] || echo "$f: broken link $l"
    done
done
# DOC-STYLE-04: semicolons inside Mermaid blocks
git ls-files '*.md' | xargs awk '/^```mermaid/{m=1;next} /^```/{m=0} m && /;/{print FILENAME":"FNR": "$0}'
# DOC-STYLE-06: placeholders (whole words only, so `_TBD` tokens are not matched)
git grep -nwE 'TODO|TBD|FIXME' -- '*.md' ':!conventions/' | grep -v 'context\.TODO'
# DOC-STYLE-06: pre-release placeholders still open
git grep -n '_TBD' -- '*.md' ':!conventions/'
```

An automated link and Markdown check in CI is *(planned, not enforced yet)*.

## PUBLIC — Nothing private in public files

Every tracked file is public, including code comments, test messages, templates, configuration comments and agent instruction files. Commit messages, branch names and pull request descriptions are public too, and a commit stays in history after a later commit removes its content.

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-PUBLIC-01 | No secrets or credentials. The exceptions are the documented local development values in `compose.yaml`, `.env.example` and `deploy/dev/`, bound to `127.0.0.1`, and visibly fake credentials in tests and examples (DOC-TRUTH-05), such as leak canaries that tests assert never appear in output. | blocker | A published secret is compromised and cannot be unpublished. |
| DOC-PUBLIC-02 | No personal data: names, email addresses, handles or other details of real people. The exceptions are authorship a person chose to publish, such as a commit sign-off or a maintainer listing, and the repository's own URL and Go module path. | blocker | Personal data in a public repository cannot be recalled. |
| DOC-PUBLIC-03 | No pricing, customer or prospect names, interview content, market research or business strategy. | major | This material is not part of the open-source project and cannot be withdrawn once published. |
| DOC-PUBLIC-04 | No references to material outside the public repository: paths listed in the private section of `.gitignore`, internal decision, task or work-package IDs, private trackers or chats. A public file links only to what any reader can open. The same holds for branch names, commit messages and merge messages: where they name a piece of work, they use a public issue number, never a work-package or task ID. The `.gitignore` entries themselves are exempt, but their comments are not. | minor | A reference a reader cannot follow is a dead end, and it reveals private structure. Raise it to major when the reference reveals private content. |
| DOC-PUBLIC-05 | A PUBLIC finding is fixed by rewriting the branch so that no commit contains the material; a fix-up commit is not enough. A leaked credential is also rotated. | major | A merge with `--no-ff` ([CONTRIBUTING §3](../CONTRIBUTING.md#3-branches)) keeps every branch commit, so removed material stays readable in history. Raise it to blocker when the material falls under DOC-PUBLIC-01 or DOC-PUBLIC-02. |

How to check: read every added line, including comments, string literals, commit messages and the branch name. Search for the private paths as paths, not as branch prefixes such as `docs/<slug>`: `git grep -nE '(^|[^[:alnum:]_./<-])/?(docs|pm)/|CLAUDE\.local\.md|settings\.local\.json'`, and expect only the `.gitignore` entries. Look for ID-like tokens that do not resolve to a file, ADR or issue in this repository, email addresses outside the reserved example domains, currency amounts and company names. For a PUBLIC finding, check every commit on the branch (`git log -p develop..HEAD`), not only the final diff.

## REVIEW — Reviewing documentation

| ID | Rule | Severity | Why |
|---|---|---|---|
| DOC-REVIEW-01 | Every documentation change gets an independent review before it is merged, by a maintainer or a review agent that did not write it. This is in addition to the maintainer approval that [CONTRIBUTING §5](../CONTRIBUTING.md#5-pull-requests) requires. | major | Authors read what they meant to write, not what they wrote. |
| DOC-REVIEW-02 | The reviewer checks every factual claim in the diff against its source (code, `go.mod`, `compose.yaml`, `Makefile`, `architecture/`, ADRs) and runs every command the diff presents as runnable, in a disposable clone with a local database. A command that destroys data, rewrites history, pushes or contacts an external service is verified by reading it against its source (`Makefile`, CLI code), not by running it. A claim that cannot be verified is a finding. | major | Reading a document is not verifying it, and verifying it must not damage the reviewer's work or anything outside it. |
| DOC-REVIEW-03 | The reviewer looks beyond the diff for documents the change made stale, using the DOC-SYNC-01 map and the DOC-SYNC-04 search. | major | Staleness lives in the files the diff did not touch. |
| DOC-REVIEW-04 | A change to `architecture/` or to an ADR also gets a design review for cross-document consistency, implementability and honest claims. | major | Design errors are the most expensive to find later. |
| DOC-REVIEW-05 | The reviewer checks the areas in this order: PUBLIC, TRUTH, SYNC, ADR, DESIGN, WHERE, STYLE. Nothing that fails PUBLIC is merged, or pushed when the author can run the review locally. | minor | Leaks cannot be undone and false claims mislead, while style can be fixed at any time. |
| DOC-REVIEW-06 | Findings cite `DOC-` rule IDs, use the severity scale in [the conventions index](README.md#severity) and follow the report format in [review.md](review.md). | minor | The same rules and format let two reviews of the same change reach the same verdict. |

How to check: the review report or pull request names the reviewer and lists its findings with rule IDs. The report shows that the PUBLIC, TRUTH and SYNC areas were checked, which commands were run, and which commands were verified by reading instead.
