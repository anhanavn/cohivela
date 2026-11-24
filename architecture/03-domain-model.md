# 3. Domain model

This page defines the concepts, their states and who may change them. Terms are also listed in the [glossary](glossary.md). Table layouts are in the [data model](04-data-model.md).

```mermaid
flowchart LR
  ws["Workspace"] --> pr["Principal<br/>human · agent · service"]
  ws --> dr["Decision record<br/>(one subject)"]
  dr --> rev["Revision 1..n<br/>immutable"]
  rev --> ch["Chosen option"]
  rev --> alt["Alternatives<br/>with rejection reasons"]
  rev --> hd["Human decision<br/>accept / reject<br/>(0 or 1 per revision)"]
  dr --> dep["Declared dependencies"]
  dep --> ver["Recorded versions<br/>append-only"]
  rev --> val["Validations<br/>human, bound to versions"]
  val -. "compared with latest versions" .-> state["Validity (derived)"]
  ws --> task["Task"] --> subj["Subjects it depends on"]
  subj -. "matches" .-> dr
```

## 3.1 Workspaces, principals and actors

- A **workspace** is the tenant boundary. Every other record belongs to exactly one workspace and can reference only records in the same workspace.
- A **principal** is someone or something that acts in a workspace. Principals are rows per workspace; the same person in two workspaces is two principals. Each has a **kind**:

  | Kind | Meaning | May decide or validate |
  |---|---|---|
  | `human` | A person accountable for what they do | Yes |
  | `agent` | A coding agent or other model-driven client | No, never |
  | `service` | A deterministic automation (importer, worker) | No |

- An **actor** is the principal performing the current operation, resolved by the adapter before the service is called. A disabled principal cannot act: resolution returns `not_found` in local mode, exactly as for an unknown handle or workspace, so the response does not reveal which one it was; in server mode authentication fails with `unauthenticated` ([§9.4](09-server-mode.md#94-requests-and-errors)).

The kind is the first and coarsest authority check. Roles and delegation may be added after 1.0; they can only narrow what the kind allows, never widen it.

## 3.2 Decision records and revisions

A **decision record** holds one question in a workspace, identified by a **subject key** such as `contract:reserve-ip` or `storage:session-store`.

- A subject key is lowercase, 1–128 characters of `a-z 0-9 . _ : / -`, and is unique within the workspace.
- The record has an accountable **owner** (a human principal) who receives revalidation items.
- A record is created by the first proposal for its subject, which must name the owner. Two concurrent first proposals for one subject: one creates the record, the other gets `revision_conflict` and re-reads.
- The record has a **lifecycle**: `active` or `archived`. *(Planned after M1.)* In M1 every record is active; archiving (human only, with a reason, history kept) is designed when a team needs it, including what happens to its subject key, its open items and briefs that reference it.

A **revision** is one proposed answer. Revisions are numbered 1, 2, 3… per record and are **immutable** once written. A revision contains:

| Field | Rule |
|---|---|
| Title | 1–200 characters |
| Context | The question and constraints, 1 byte to 8 KB of text |
| Chosen option | `option_key`, summary and rationale |
| Alternatives | Zero or more `option_key`, summary and **rejection reason** (required, non-empty) |
| Reconsiders | Optional: a declaration that the chosen option was rejected before and is deliberately brought back, with **what changed** (required when present) |
| References | Optional labeled links supplied by the author: absolute `http` or `https` URLs only, so no client is ever handed a `javascript:` or `data:` link. They are stored as text and **never fetched**; a link is not evidence that its content supports the decision |
| Proposed via | From the author's kind: `human`, `agent`, or `import` for a service (M2 import) |
| Author, created at | The actor and the server clock |
| Content hash | SHA-256 over the canonical content fields above ([cross-cutting](07-cross-cutting.md#75-content-hashing)) |

**Option keys** let the system recognize the same option across revisions. They are normalized: lowercase, every run of characters outside `a-z 0-9` becomes `-`, leading and trailing `-` removed, 1–64 characters. Keys are unique within a revision (the chosen option and its alternatives are all different).

### Linear history

Revisions form a single line. Only the **latest** revision of a record can be decided:

- A proposal carries the `expected_latest_revision` it was based on. If someone proposed in the meantime, the proposal fails with `revision_conflict`, so the proposer re-reads before competing.
- A human decision names the revision it decides. If a newer revision exists, it fails with `revision_conflict`.
- A proposed revision that was never decided before a newer one appeared is `bypassed`. It stays in history and can be proposed again as a new revision.

**Why linear:** an approval must bind one exact content, and a reviewer must see the newest thinking before deciding. Parallel open proposals per subject would need merge rules and a way to decide between siblings; that is deferred until a real team needs it ([ADR-0011](decisions/0011-one-record-per-subject-linear-revisions.md)).

### Revision status (derived)

The status of each revision is derived from the human decisions on the record. It is never stored as a column, so it cannot disagree with its source. (The record keeps one cached pointer, `accepted_revision_no`, for fast reads; the schema binds it to an `accept` decision, so it cannot exist without one — see the [data model](04-data-model.md#44-decision-module).)

```mermaid
stateDiagram-v2
  [*] --> proposed: propose
  proposed --> accepted: human accepts
  proposed --> rejected: human rejects
  proposed --> bypassed: newer revision proposed first
  accepted --> superseded: a later revision is accepted
  rejected --> [*]
  bypassed --> [*]
  superseded --> [*]
```

| Status | Condition |
|---|---|
| `proposed` | Latest revision, no human decision |
| `accepted` | Has an `accept` decision and no later revision is accepted. At most one revision per record is `accepted` |
| `superseded` | Has an `accept` decision and a later revision is accepted |
| `rejected` | Has a `reject` decision |
| `bypassed` | Not the latest revision and no human decision |

### Human decisions

A **human decision** is `accept` or `reject` on one exact revision, with a reason (required for `reject`, optional for `accept`), by a human actor, at a server time.

- It references the revision number **and** the content hash the human saw. The database enforces that pair exists, so a decision can never point at content that differs from what was reviewed (invariant 4).
- There is at most one human decision per revision. Two humans deciding the same revision concurrently: exactly one succeeds, the other gets `revision_conflict`.
- A decision is final. Changing one's mind means proposing a new revision, which goes through a new decision.

## 3.3 Re-proposals and reconsideration

Every human decision gives **verdicts** on options:

| Human decision on revision r | Verdict |
|---|---|
| `accept` | r's chosen option: **accepted**. Each of r's alternatives: **rejected**, with the alternative's reason |
| `reject` | r's chosen option: **rejected**, with the human's reason. r's alternatives: no verdict |

An option is a **rejected option** of the subject when its **most recent verdict**, in revision order, is *rejected*. The matched rejection is that most recent one. So an option rejected in revision 1 but accepted on reconsideration in revision 2 is no longer rejected, and later revisions are never flagged with revision 1's outdated reason.

When a new revision's chosen option is in that set:

| The revision… | Result |
|---|---|
| declares **reconsiders** with a non-empty **what changed** | Stored as a **reconsideration**. The brief shows it linked to the original rejection and its reason |
| does not | Stored, and flagged **not acknowledged**. The brief shows the earlier rejection beside it |

A `reconsiders` declaration with an empty "what changed" is invalid and the proposal is refused. Declaring `reconsiders` for an option that was never rejected is also invalid, so the flag cannot be used as noise. A flagged proposal is not blocked: an agent may have a good reason it failed to state. The human deciding it sees the flag and the earlier reason. The flag is written once, at proposal time, as a `reproposal_match` row, because it records what the proposer could have seen at that moment; later history does not rewrite it.

Matching is an exact `option_key` match within one subject. Similar wording under different keys is **not** detected in M1. Lexical and semantic matching are M2 candidates, and their misses will be documented, not hidden.

## 3.4 Validity and revalidation

Validity answers: *is the accepted revision still known to hold against what it depends on?*

- A **declared dependency** links a decision record to an opaque, stable **dependency key**, such as `contract:reserve-ip`. Dependency keys use the subject-key format (lowercase, 1–128 characters of `a-z 0-9 . _ : / -`), so they never contain a newline or `=`. M1 supports kind `contract`. Declaring requires a **human**; declaring the same dependency twice returns `conflict`. In M1 a declaration is permanent: undeclaring is not offered, because removing a changed dependency would clear a `needs_revalidation` signal; when it is added later it will be human-only, with a reason.
- A **dependency version** is an append-only fact: dependency key, sequence number, version label, content hash, observed time, who recorded it and how (`manual` or `fixture`). Versions are **recorded** by a command, never detected. Recording the same hash again (for example a revert v1 → v2 → v1) is allowed and gets a new sequence number.
- A **validation** is an immutable observation by a **human**: the accepted revision it checked, the result (`supported`, `unsupported`, `uncertain`), the rationale, and the exact version (sequence and hash) of every declared dependency it checked. Rules:
  - It must check **exactly** the declared dependencies of the record, each at its **latest** sequence. The validator states the sequences; if a newer version was recorded meanwhile, it fails with `revision_conflict` instead of claiming something nobody looked at.
  - A declared dependency with **no recorded version** cannot be checked, so validation is refused (`invalid`) until a version is recorded. A record with no declared dependency can still be validated (validity then stays `not_tracked`).

### Validity state (derived)

Validity is computed on read for the record's accepted revision. It is never stored.

| Situation (checked in this order) | State |
|---|---|
| The record has no accepted revision | `not_applicable` |
| No declared dependency | `not_tracked` — the last validation is shown, but currency is never claimed |
| No validation of the accepted revision | `unknown` |
| Latest validation is `unsupported` | `invalidated` |
| Latest validation is `uncertain` | `uncertain` |
| Latest validation is `supported`, every declared dependency is covered by its checks, and each latest hash equals the checked hash | `current` — scoped to those versions, never timeless |
| Latest validation is `supported`, and any declared dependency is **not covered** by its checks (declared later, possibly with no version yet) or its latest hash differs | `needs_revalidation` |

"Latest validation" means the validation of the accepted revision with the greatest `validated_at`, ties broken by the greater `id`.

Consequences worth stating:

- Accepting a new revision resets validity to `unknown`: validations bind to the revision they checked.
- Time alone never changes validity. An old validation of an unchanged dependency stays `current`.
- A change to an undeclared dependency changes nothing. Relevance is an exact dependency-key match.

### Revalidation items

A **revalidation item** routes one change to the record's owner.

- The **change fingerprint** is `SHA-256("cohivela.revalidation.v1\n" ‖ dependency_key ‖ "\n" ‖ validated_hash ‖ latest_hash)`, where each hash is 32 raw bytes and 32 zero bytes stand for a hash that does not exist (dependency not checked, or no version recorded). The exact byte layout is in [cross-cutting §7.5](07-cross-cutting.md#75-content-hashing).
- The **scan** (`cohivela revalidation scan`) computes validity for every record with an accepted revision and, for each dependency that makes it `needs_revalidation`, ensures **one open item** per fingerprint. It is idempotent: running it twice, or recording the same version twice, creates no duplicates. Only *open* items are deduplicated, so a change that comes back after its earlier item was closed (v1 → v2 → v1 → v2) opens a new item and the owner is told again.
- Items are created only by the scan, never by recording a version. Recording is a fact; routing is a separate, repeatable step.
- The same scan closes open items. The rules are applied **in this order**, first match wins:
  1. The record's accepted revision is no longer the one the item was computed for → `obsolete`.
  2. The **latest validation** of the same accepted revision checked the item's dependency at a sequence **greater than or equal to** the item's `latest_seq` (an item whose `latest_seq` is NULL — no version recorded — never matches this rule) → `resolved`, whatever the validation's result (an `unsupported` result shows as `invalidated` validity, not as an open item). Comparing sequences, not clock times, keeps this correct when a validation and a scan run concurrently.
  3. The item's fingerprint is no longer among the current fingerprints (for example, the dependency was reverted) → `obsolete`.

```mermaid
stateDiagram-v2
  [*] --> open: scan finds a fingerprint with no open item
  open --> obsolete: rule 1 — new accepted revision
  open --> resolved: rule 2 — validated against the latest version
  open --> obsolete: rule 3 — fingerprint no longer applies
  resolved --> [*]
  obsolete --> [*]
```

Every item transition is appended to a transition log with the rule that closed it.

## 3.5 Tasks

A **task** is the unit of work an agent or person picks up. Cohivela tasks are deliberately small: title, objective, kind (`engineering`, `research`, `operations`, `other`), an accountable human owner, an optional assignee (any principal), a state and a revision counter. A disabled principal may still be named owner or assignee: disabling stops a principal from acting, not from being accountable for existing work.

A task declares the **subjects** it depends on. The brief for a task contains the decision records with those subject keys. Relevance is explicit: nothing is inferred from text.

```mermaid
stateDiagram-v2
  [*] --> backlog
  backlog --> ready
  ready --> in_progress
  in_progress --> in_review
  in_review --> in_progress: changes requested
  in_review --> done: human only
  backlog --> blocked
  ready --> blocked
  in_progress --> blocked
  in_review --> blocked
  blocked --> ready
  blocked --> in_progress
  backlog --> cancelled: human only
  ready --> cancelled: human only
  in_progress --> cancelled: human only
  in_review --> cancelled: human only
  blocked --> cancelled: human only
  done --> ready: reopen, human only
  cancelled --> ready: reopen, human only
```

- Every transition carries the task's expected revision and increments it.
- `blocked`, `cancelled`, reopening and `in_review → in_progress` require a reason.
- Every transition appends a row to `task_transitions` (from, to, actor, reason, time) in the same transaction, keyed by the revision **after** the transition. Creating a task writes the first row (revision 1, no `from` state).
- The full machine is in M1 even though a brief needs only the task and its subjects: the shared exit criterion "concurrent transitions of the same task revision, exactly one succeeds" needs real transitions, and the rules are pure code that later workflows reuse.
- Moving a task to `done` says nothing about whether its decisions are accepted or valid. These are independent facts.

## 3.6 Briefs

A **brief** is what an agent reads before working on a task. For each subject the task depends on, it contains:

| Section | Content |
|---|---|
| Accepted decision | The accepted revision: chosen option, rationale, who accepted it and when, its content hash |
| Rejected alternatives | Each rejected option with its reason, the revision and decision that rejected it, and any later reconsideration |
| Validity | The derived state, the last validation (who, when, result, which versions) and the latest recorded versions |
| Pending proposal | A `proposed` latest revision, with its re-proposal flag if any |
| Open revalidation items | Count and fingerprints for this record |
| Omissions | Every subject with no decision record, every record with no accepted revision, stated explicitly |

A brief also carries the `generated_at` time and, per record, the `latest_revision` number an agent must use as `expected_latest_revision` when it proposes. Every free-text field is labeled with its author, the author's kind and `proposed_via` (empty for the reason of a human decision, whose author is always a human), so a reading agent can treat proposal text as data rather than instructions. A rejected option's reason is read at its source: an alternative's rejection reason was written by the proposer of that revision, a reject's reason by the human who decided; the option's summary is always the proposer's. The task's title and objective are labeled with its creator, who may be an agent or a service. Text only a human can write (the reason of an accept, a validation's rationale) is labeled by its author's ID; the schema guarantees the kind.

The brief is built in one read-only snapshot. In M1 the reader must belong to the workspace; per-record permissions and redaction of restricted reasons come after 1.0 and follow invariant 9.

## 3.7 Authority matrix

| Operation | human | agent | service |
|---|---|---|---|
| Create workspace | ✓ (bootstrap via CLI) | — | — |
| **Add a principal** | ✓ | — | — |
| List principals | ✓ | ✓ | ✓ |
| Create task (with optional assignee), add subject | ✓ | ✓ | ✓ |
| Move task (except below) | ✓ | ✓ | ✓ |
| Move task to `done` or `cancelled`, reopen | ✓ | — | — |
| Propose revision (the first one creates the record) | ✓ | ✓ | ✓ (import) |
| **Accept or reject a revision** | ✓ | — | — |
| **Declare a dependency** | ✓ | — | — |
| Record a dependency version | ✓ | — | ✓ |
| **Record a validation** | ✓ | — | — |
| Run the revalidation scan | ✓ | — | ✓ |
| List revalidation items | ✓ | ✓ | ✓ |
| Read a brief, a record or history | ✓ | ✓ | ✓ |
| *Server mode (§9):* **disable a principal**, **link an identity**, **issue or revoke a token** | ✓ | — | — |
| *Server mode (§9):* list tokens (never their secrets) | ✓ | — | — |

A forbidden operation returns `forbidden` and changes nothing. **The operations in bold are the step-up operations:** in server mode each also needs a recent interactive login ([§9.3](09-server-mode.md#93-identities-and-credentials)). This table is their only definition. Human-only task moves and listing tokens are not step-up operations: they change no decision and no authority. Tests cover every operation the matrix denies (—) to the `agent` or `service` kind. Workspace creation takes no actor, so it has no agent case.

**Linking an identity.** Any human may link an identity to any active human of the workspace who has no identity of that issuer yet, themself included (in local mode; over HTTP the caller already has one); no other role or approval is needed. The service checks the kinds and that the target is active, and the schema allows one identity per principal and issuer, and one principal per workspace, issuer and subject ([§9.3](09-server-mode.md#93-identities-and-credentials)). The risks that remain are in [§9.10](09-server-mode.md#910-known-limits-of-10).

## 3.8 Independent states

| Dimension | Values | Owned by | Stored or derived |
|---|---|---|---|
| Revision status | proposed, accepted, rejected, superseded, bypassed | `decision` | Derived from human decisions |
| Record lifecycle *(after M1)* | active, archived | `decision` | Stored, with reason |
| Validity | not_applicable, not_tracked, unknown, current, needs_revalidation, uncertain, invalidated | `validity` | Derived on read |
| Revalidation item | open, resolved, obsolete | `validity` | Stored, with transition log |
| Task state | backlog, ready, in_progress, in_review, blocked, done, cancelled | `task` | Stored, with transition log |
| Implementation | (planned: planned, in_pr, merged, deployed, reverted, unknown) | later | — |

No code path computes one dimension from another. A brief shows them side by side.
