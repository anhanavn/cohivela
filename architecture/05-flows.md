# 5. Key flows

Each flow shows which module does what, in which transaction, and what happens when things go wrong. All flows enter through an adapter, which resolves the actor and maps errors ([interfaces](06-interfaces.md)).

## 5.1 The end-to-end scenario (M1)

The first milestone proves this story with synthetic data:

1. Agent A, working on task T1, **proposes** a decision for subject `contract:reserve-ip`: choose `v2-async`, reject `v1-sync` because "callers time out under load".
2. A human **accepts** revision 1. The rejected alternative and its reason are now data.
3. The human **declares** the dependency `contract:reserve-ip-api` and **validates** the decision against its recorded version 1: `supported`.
4. Someone **records** version 2 of that contract. The decision's validity becomes `needs_revalidation`, and the **scan** routes one item to the owner.
5. Agent B starts task T2, which depends on the same subject, and reads the **brief**: the decision, the rejected `v1-sync` with its reason, and `needs_revalidation`.
6. Agent B proposes `v1-sync` without acknowledging the earlier rejection. The revision is stored and flagged **not acknowledged**.
7. Agent B proposes again as a **reconsideration**, stating what changed. It is linked to the original rejection and waits for a new human decision.

## 5.2 Propose a revision (agent)

```mermaid
sequenceDiagram
  autonumber
  participant Agent
  participant Adapter as CLI / MCP adapter
  participant Dec as decision.Service
  participant Idem as platform/idempotency
  participant DB as PostgreSQL

  Agent->>Adapter: propose(subject, chosen, alternatives,<br/>expected_latest_revision, idempotency_key)
  Adapter->>Dec: Propose(ctx, actor, input)
  Dec->>Dec: validate shape, normalize option keys (no I/O)
  Dec->>DB: BEGIN
  Dec->>Idem: Do(scope = ws, actor, "decision.propose", key, request_hash)
  Idem->>DB: claim: INSERT idempotency_keys … ON CONFLICT DO NOTHING<br/>(waits if an uncommitted claim holds the key)
  alt claim not inserted, stored hash equal
    Idem-->>Dec: original result
    Dec-->>Adapter: same revision as the first call
  else claim not inserted, stored hash different
    Idem-->>Dec: idempotency_conflict
  else claim inserted (new key)
    Dec->>DB: lock record: UPDATE decision_records<br/>SET latest_revision_no = n+1<br/>WHERE subject AND latest_revision_no = expected
    alt 0 rows (someone proposed meanwhile)
      Dec-->>Adapter: revision_conflict (latest is now newer), claim rolls back
    else 1 row (or new record inserted for n = 0)
      Dec->>DB: read rejected options for the subject
      Dec->>Dec: compute content hash, re-proposal match (pure)
      Dec->>DB: INSERT revision, alternatives, references, reproposal_match
      Idem->>DB: UPDATE idempotency_keys SET result_ref = record:revision
    end
  end
  Dec->>DB: COMMIT
  Dec-->>Adapter: {decision_id, revision_no, content_hash, flag}
```

Notes:

- The idempotency row and the effect are in one transaction: either both exist or neither does. The key is **claimed before** the effect. Two concurrent calls with the same key therefore produce one revision: the second call's claim waits on the first call's uncommitted row, then finds it committed and returns the first result. If the first call rolls back, the second call's claim succeeds and it performs the effect itself. (Claiming after the effect would make the second call fail with `revision_conflict` instead of returning the original result.)
- `expected_latest_revision = 0` means "I believe this subject has no record yet". The `INSERT` of the record then races on `UNIQUE (workspace_id, subject_key)`, and the loser gets `revision_conflict`.
- The re-proposal check reads inside the same transaction, after the record row is locked, so no rejection can be decided between the check and the insert.

## 5.3 Accept or reject a revision (human)

```mermaid
sequenceDiagram
  autonumber
  participant Human
  participant Adapter
  participant Dec as decision.Service
  participant Idem as platform/idempotency
  participant DB as PostgreSQL

  Human->>Adapter: accept(subject, revision_no, content_hash, reason?, idempotency_key)
  Adapter->>Dec: Decide(ctx, actor, input)
  Dec->>Dec: validate shape, then actor.kind == human? else forbidden
  Dec->>DB: BEGIN
  Dec->>Idem: Do(scope = ws, actor, "decision.decide", key, request_hash)
  alt key claimed before
    Idem-->>Dec: original decision (same hash) or idempotency_conflict
  else claim inserted (new key)
    Dec->>DB: UPDATE decision_records<br/>SET accepted_revision_no = r (accept only)<br/>WHERE subject AND latest_revision_no = r
    alt 0 rows
      Dec->>DB: re-read the record in the same transaction to classify
      Dec-->>Adapter: not_found (no record, or r is beyond the latest),<br/>or revision_conflict (latest is r')
    else 1 row
      Dec->>DB: INSERT human_decisions (revision_no = r, content_hash = h)
      alt unique violation (already decided)
        Dec-->>Adapter: revision_conflict
      else FK violation (hash does not match revision r)
        Dec-->>Adapter: revision_conflict (content changed)
      end
      Idem->>DB: UPDATE idempotency_keys SET result_ref = human decision id
    end
  end
  Dec->>DB: COMMIT (the deferred accepted-pointer FK is checked here)
  Dec-->>Adapter: {decision_id, human decision}
```

- The human supplies the **content hash** of what they reviewed (the CLI shows it and passes it on). A mismatch means they reviewed something else, so nothing is recorded.
- For `reject`, the `UPDATE` still runs (setting no new accepted revision, but touching the row) so that concurrent deciders serialize on the same row lock.
- Two humans deciding the same revision: the first commits; the second's `UPDATE` waits for the row lock, still matches (a decision does not change the latest revision), and its `INSERT` hits the unique key and gets `revision_conflict`. Exactly one decision exists.
- A decision racing a newer proposal: if the proposal commits first, the decision's `UPDATE` matches no row and returns `revision_conflict` with the new latest revision; if the decision commits first, the proposal is stored on top of the decided revision.
- A retry with the same idempotency key and request returns the original decision, even after newer revisions; the same key with a different request returns `idempotency_conflict`.

## 5.4 Record a dependency version, then scan

```mermaid
sequenceDiagram
  autonumber
  participant Human
  participant Val as validity.Service
  participant Dec as decision (read functions)
  participant DB as PostgreSQL

  Human->>Val: RecordVersion(dependency_key, label, hash, observed_at, idempotency_key)
  Val->>DB: BEGIN, idempotency claim
  Val->>DB: INSERT dependencies … ON CONFLICT DO UPDATE<br/>SET latest_seq = latest_seq + 1 RETURNING seq
  Val->>DB: INSERT dependency_versions (seq), COMMIT
  Note over Val: Nothing else happens yet. Recording is not detecting.

  Human->>Val: Scan()
  Val->>Dec: AcceptedRevisions(tx, ws) in a short read-only transaction
  loop each record
    Val->>DB: BEGIN REPEATABLE READ (this record only)
    Val->>Dec: RecordForShare(tx) — re-read the accepted revision in this snapshot
    Val->>DB: declared dependencies, latest validation + checks, latest versions
    Val->>DB: open items of the record FOR UPDATE
    Val->>Val: Assess() — pure derivation of validity and fingerprints
    Val->>DB: close open items by the ordered rules → obsolete / resolved (+ transition rows)
    Val->>DB: INSERT revalidation_items … ON CONFLICT DO NOTHING (open-item index)
    Val->>DB: COMMIT (on 40001: retry this record)
  end
  Val-->>Human: created n, resolved m, obsolete k
```

- The scan is safe to repeat and safe to run concurrently with itself: deduplication is the open-item fingerprint index, and two scans closing the same item conflict with a serialization failure, after which the loser retries that record and finds it already closed.
- Each record is processed in its own short `REPEATABLE READ` transaction: all its reads see one snapshot, so an item is never closed on a mix of old and new state. A serialization failure retries that record only.
- Items are closed before new ones are inserted, so a fingerprint that returns after its item was closed in the same run opens a fresh item.
- Closing rules and their order are defined in the [domain model](03-domain-model.md#34-validity-and-revalidation).
- If the scan stops with an error, the records it already committed keep their changes; running it again completes the rest.

## 5.5 Validate a decision (human)

1. The human reads the decision and the latest versions of its declared dependencies (`cohivela decision show`).
2. They submit `result`, `rationale`, the accepted revision number and content hash, the sequence they checked for each declared dependency, and an idempotency key.
3. In one transaction, the service claims the idempotency key, then reads the record and the `dependencies` rows **`FOR SHARE`**, so no decision or new version can commit in between. It checks that the revision is still the accepted one, that the submitted dependencies are exactly the declared set, that each has a recorded version, and that each submitted sequence is the latest. A stale revision or sequence returns `revision_conflict`; a missing or extra dependency, or one without any version, returns `invalid` (shape errors are reported before stale sequences). Nothing is written on error.
   A dependency declared while the validation runs is not locked by it (a declaration inserts a new row and changes no locked one). The validation then does not cover it, as for any dependency declared after a validation; the derived state follows the [validity rules](03-domain-model.md#validity-state-derived).
4. It inserts the observation and one check row per dependency (each check's foreign key includes the version's hash).
5. The next scan resolves open items that this validation answers.

## 5.6 Read a brief

```mermaid
sequenceDiagram
  autonumber
  participant Agent
  participant Brief as brief.Service
  participant Task as task (read)
  participant Dec as decision (read)
  participant Val as validity (read)
  participant DB as PostgreSQL

  Agent->>Brief: Get(task_id)
  Brief->>DB: BEGIN REPEATABLE READ, READ ONLY
  Brief->>Task: GetTx(tx, task_id), SubjectsOf(tx, task_id)
  loop each subject
    Brief->>Dec: ViewBySubject(tx, subject) — accepted, rejected options, pending, flags
    Brief->>Val: Assess(tx, record, accepted revision), OpenItems(tx, record) — state, last validation, versions
  end
  Brief->>DB: COMMIT
  Brief->>Brief: assemble sections and omissions (pure)
  Brief-->>Agent: brief + generated_at + latest_revision per record
```

The snapshot guarantees that the brief never shows, for example, an accepted revision together with a validation of a different revision.

## 5.7 Reconsider a rejected option (agent)

1. Agent B reads the brief and sees `v1-sync` rejected because "callers time out under load".
2. It proposes revision n+1 choosing `v1-sync`, with `reconsiders = true` and `what_changed = "callers now use a 30 s timeout and retry with backoff"`, and `expected_latest_revision = n`.
3. The service checks that `v1-sync` is in the rejected set (otherwise `invalid`), stores the revision and a `reproposal_match` with `acknowledged = true`.
4. The revision is `proposed`. Nothing changes for the accepted revision until a human decides revision n+1.

## 5.8 Failure behavior summary

| Situation | Result | State change |
|---|---|---|
| Agent tries to accept, reject or validate | `forbidden` | None |
| Proposal based on a stale latest revision | `revision_conflict` with the current latest | None |
| Decision on a revision that is no longer latest | `revision_conflict` | None |
| Decision with a content hash that does not match | `revision_conflict` | None |
| Decision on a revision that is already decided | `revision_conflict` | None |
| Same idempotency key, same request | Original result | None (no second effect) |
| Same idempotency key, different request | `idempotency_conflict` | None |
| Validation against a version that is no longer latest | `revision_conflict` | None |
| Target in another workspace | `not_found` | None |
| Database unreachable or timeout | `unavailable` | Transaction rolled back |
| Serialization failure (`40001`) or deadlock (`40P01`) | Retried by the transaction helper, at most 3 attempts in total (the first try and up to 2 retries), then `unavailable` | None or one effect |
