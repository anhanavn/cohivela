# 8. System design: high level to low level

This page draws the whole system at four zoom levels, following the [C4 model](https://c4model.com/): **context → containers → components → code**, then adds the low-level views a contributor needs while coding: packages, types per module, request lifecycle, transactions and error flow.

The other pages explain the *why* in prose. This page is the map. When they disagree, the prose pages and their decision records win, and this page is fixed.

| Level | Question it answers | Section |
|---|---|---|
| HLD 1 — Context | Who uses Cohivela and what does it talk to? | [§8.1](#81-hld-1--system-context) |
| HLD 2 — Containers | Which processes and data stores exist, and how do they connect? | [§8.2](#82-hld-2--containers) |
| HLD 3 — Components | What is inside the binary, and who calls whom? | [§8.3](#83-hld-3--components) |
| HLD 4 — Deployment | Where does it run? | [§8.4](#84-hld-4--deployment) |
| HLD 5 — Data flow | How does a write and a read move through the system? | [§8.5](#85-hld-5--write-path-and-read-path) |
| LLD 1 — Packages | Which Go package may import which? | [§8.6](#86-lld-1--go-packages-and-imports) |
| LLD 2 — Types | The main types and methods of each module | [§8.7](#87-lld-2--types-per-module) |
| LLD 3 — Request lifecycle | One CLI command from `main` to exit code, and the same operation over HTTP | [§8.8](#88-lld-3--request-lifecycle) |
| LLD 4 — Transactions | Isolation, locks and tables per operation | [§8.9](#89-lld-4--transaction-map) |
| LLD 5 — Errors | How an error travels from SQL to the user | [§8.10](#810-lld-5--error-flow) |
| LLD 6 — States | Every state machine in one place | [§8.11](#811-lld-6--state-machines) |

---

## 8.1 HLD 1 — System context

```mermaid
flowchart TB
  classDef person fill:#dbeafe,stroke:#1e40af,color:#0b1d4d
  classDef system fill:#1e40af,stroke:#0b1d4d,color:#ffffff
  classDef external fill:#e5e7eb,stroke:#6b7280,color:#111827

  human["👤 Human<br/>engineer · reviewer · decision owner<br/><i>proposes, accepts, rejects, validates</i>"]:::person
  agent["🤖 Coding agent<br/>any vendor<br/><i>reads briefs, proposes</i>"]:::person

  cohivela["Cohivela<br/>decision layer<br/><i>decisions, alternatives, validity, briefs</i>"]:::system

  dashboard["Web dashboard<br/>separate project (later)"]:::external
  repo["Repository Markdown<br/>ADR / spec files (import, M2)"]:::external
  idp["OIDC identity provider<br/>(1.0)"]:::external

  human -- "CLI (M1) · dashboard (later)" --> cohivela
  agent -- "MCP over stdio (1.0)" --> cohivela
  dashboard -- "public HTTP API (1.0)" --> cohivela
  repo -- "import as candidates (M2)" --> cohivela
  cohivela -. "validate tokens (1.0)" .-> idp
```

**Boundaries:** Cohivela never calls a model, never fetches links and never sends messages. All arrows point *into* Cohivela except fetching the identity provider's keys in server mode and, with `cohivela login` (1.0), a person's login at the identity provider, and the renewal and revocation of the stored login.

## 8.2 HLD 2 — Containers

A container is something that runs or stores data. All Cohivela processes are the **same binary** started with different subcommands.

```mermaid
flowchart LR
  classDef proc fill:#1e40af,stroke:#0b1d4d,color:#fff
  classDef store fill:#065f46,stroke:#022c22,color:#fff
  classDef ext fill:#e5e7eb,stroke:#6b7280,color:#111827
  classDef later stroke-dasharray: 5 5

  human["Human"]:::ext
  agent["Coding agent"]:::ext
  dash["Dashboard (separate)"]:::ext

  subgraph bin["cohivela binary"]
    cli["cohivela {command}<br/>short-lived CLI<br/>(M1)"]:::proc
    mig["cohivela migrate<br/>(M1)"]:::proc
    mcp["cohivela mcp<br/>stdio server, one agent token<br/>(1.0)"]:::proc
    serve["cohivela serve<br/>HTTP API<br/>(1.0)"]:::proc
    worker["cohivela worker<br/>jobs · schedules · outbox<br/>(M3)"]:::proc
  end

  pg[("PostgreSQL 18<br/>system of record")]:::store

  human -- "shell" --> cli
  agent -- "JSON-RPC over stdio" --> mcp
  agent -. "HTTPS + OAuth" .-> serve
  dash -. "HTTPS JSON /v1" .-> serve

  mig -- "role: cohivela_owner (DDL)" --> pg
  cli -- "role: cohivela_app" --> pg
  mcp -- "HTTPS, agent token" --> serve
  cli -. "remote mode (1.0): HTTPS,<br/>agent token, or ID token<br/>with login" .-> serve
  serve -. "role: cohivela_app + RLS" .-> pg
  worker -. "role: cohivela_app" .-> pg

  class serve,worker later
```

| Container | Lifetime | Talks to | Database role | Milestone |
|---|---|---|---|---|
| `cohivela <cmd>` | One command | PostgreSQL; in remote mode (1.0) `cohivela serve` (HTTPS), and for `login` and a person's stored login the IdP, instead | `cohivela_app`; none in remote mode | M1 |
| `cohivela migrate` | One command | PostgreSQL | `cohivela_owner` | M1 |
| `cohivela mcp` | Life of the agent session | Agent (stdio), `cohivela serve` (HTTPS) | none | 1.0 (designed) |
| `cohivela worker` | Long-running | PostgreSQL | `cohivela_app` | M3 |
| `cohivela serve` | Long-running | Clients (HTTPS), PostgreSQL, IdP | `cohivela_app` + row-level security | 1.0 (being built) |
| PostgreSQL | Persistent | — | — | M1 |

**Processes that hold database credentials do not talk to each other.** They coordinate only through PostgreSQL rows, transactions and locks, which keeps them stateless and restartable. The clients of `cohivela serve` (the CLI's remote mode, built for agent and service tokens and for a person's login, and `cohivela mcp`, designed) talk to it over HTTPS and to nothing else of Cohivela. The only state a client keeps is a person's stored login ([§9.6](09-server-mode.md#stored-login)), which concurrent commands share through a file lock.

## 8.3 HLD 3 — Components

Inside the binary. Arrows mean "calls". Every arrow into `platform` is allowed for every module; only a few are drawn.

```mermaid
flowchart TB
  classDef adapter fill:#7c3aed,stroke:#3b0764,color:#fff
  classDef app fill:#0e7490,stroke:#083344,color:#fff
  classDef mod fill:#1e40af,stroke:#0b1d4d,color:#fff
  classDef readmodel fill:#2563eb,stroke:#0b1d4d,color:#fff,stroke-dasharray: 4 3
  classDef plat fill:#374151,stroke:#111827,color:#fff
  classDef db fill:#065f46,stroke:#022c22,color:#fff

  main["cmd/cohivela<br/>main · run"]

  subgraph adapters["Adapters"]
    cli["adapter/cli"]:::adapter
    mcp["adapter/mcp (1.0)"]:::adapter
    http["adapter/httpapi (1.0)"]:::adapter
    client["adapter/client (1.0)"]:::adapter
    login["adapter/login (1.0)"]:::adapter
  end

  app["app<br/>composition root"]:::app

  subgraph modules["Domain modules"]
    tenancy["tenancy<br/>workspaces · principals · Actor"]:::mod
    task["task<br/>tasks · transitions · subjects"]:::mod
    decision["decision<br/>records · revisions · alternatives<br/>human decisions · re-proposals"]:::mod
    validity["validity<br/>dependencies · versions · validations<br/>validity · revalidation items"]:::mod
    brief["brief<br/>read model, no tables"]:::readmodel
  end

  subgraph platform["Platform"]
    pgx["postgres<br/>pool · InTx · DBTX"]:::plat
    idem["idempotency"]:::plat
    errs["errs"]:::plat
    misc["ids · clock · hashing · config · migrations"]:::plat
  end

  db[("PostgreSQL")]:::db

  main --> cli & mcp
  cli --> http
  cli & mcp --> client
  cli --> login
  cli & http --> app
  client -. "HTTPS /v1" .-> http
  app --> tenancy & task & decision & validity & brief

  brief -- "GetTx(tx), SubjectsOf(tx)" --> task
  brief -- "ViewBySubject(tx)" --> decision
  brief -- "Assess(tx), OpenItems(tx)" --> validity
  validity -- "AcceptedRevisions(tx), RecordForShare(tx), RecordBySubject(tx), ValidSubjectKey" --> decision

  decision --> idem
  task --> idem
  validity --> idem
  tenancy --> idem
  modules --> pgx
  pgx --> db
  idem --> pgx
```

### Component responsibilities and ownership

| Component | Owns tables | Calls | Called by |
|---|---|---|---|
| `adapter/cli` | — | `app` services (local mode), `adapter/wire`, `adapter/httpapi` (`serve` only), `adapter/client` (remote mode, with `tenancy` to parse the token of `COHIVELA_TOKEN`), `adapter/login` (`login`, `logout`, the stored login a person's commands use, and step-up) | `cmd/cohivela` |
| `adapter/client` | — | The HTTP API; `adapter/wire` (request and response documents) | `adapter/cli`, `adapter/mcp` *(not built)* |
| `adapter/login` | — (the stored login file, [§9.6](09-server-mode.md#stored-login)) | The OIDC provider | `adapter/cli` only |
| `adapter/httpapi` | — | `app` services, `adapter/wire`, `tenancy` (token parsing, failure reasons, `RequireKind`, identity limits, the input types of its credential operations, `PrincipalByHandle` to resolve handles); the input and result types of `task`, `decision` and `validity` for the routes of [§9.4](09-server-mode.md#94-requests-and-errors) | `adapter/cli` (`serve`) |
| `adapter/wire` | — | domain result types (to build documents) | adapters only |
| `app` | — | constructors of every module | adapters |
| `tenancy` | `workspaces`, `principals`, `identities`, `tokens`, `token_revocations`, `principal_disablements` | `idempotency`, `postgres`, `hashing` | adapters (resolve actor), app |
| `task` | `tasks`, `task_transitions`, `task_subjects` | `idempotency`, `postgres` | adapters, `brief` |
| `decision` | `decision_records`, `decision_revisions`, `decision_alternatives`, `revision_references`, `human_decisions`, `reproposal_matches` | `idempotency`, `postgres`, `hashing` | adapters, `validity`, `brief` |
| `validity` | `dependencies`, `dependency_versions`, `decision_dependencies`, `validation_observations`, `validation_checks`, `revalidation_items`, `revalidation_item_transitions` | `decision` (read), `idempotency`, `postgres`, `hashing` | adapters, `brief` |
| `brief` | — | `task`, `decision`, `validity` (read, one snapshot) | adapters |
| `platform/idempotency` | `idempotency_keys` | `postgres` | modules |

**Allowed module-to-module calls:** `brief → task, decision, validity` and `validity → decision`. Nothing else. `decision` never calls `validity`, so validity can never influence whether a decision is accepted (invariant 3).

## 8.4 HLD 4 — Deployment

```mermaid
flowchart TB
  subgraph laptop["Developer machine (local mode)"]
    direction LR
    shell["Terminal<br/>cohivela CLI"]
    subgraph docker["Docker Compose"]
      pgdev[("postgres:18<br/>127.0.0.1:55432<br/>db: cohivela, cohivela_test")]
    end
    shell --> pgdev
  end

  subgraph team["Team server (1.0, designed)"]
    direction LR
    lb["TLS reverse proxy"] --> s1["cohivela serve"]
    w1["cohivela worker"]
    pgprod[("PostgreSQL<br/>backups · PITR")]
    s1 --> pgprod
    w1 --> pgprod
  end

  remoteagent["Agents (cohivela mcp, agent token)"] -.-> lb
  browser["Dashboard in browser"] -.-> lb
```

## 8.5 HLD 5 — Write path and read path

```mermaid
flowchart LR
  subgraph write["Write path (e.g. accept a revision)"]
    direction LR
    w1["Input"] --> w2["Adapter:<br/>parse, resolve actor"] --> w3["Service:<br/>validate shape,<br/>check kind"] --> w4["BEGIN"] --> w5["Idempotency claim"] --> w6["Conditional UPDATE<br/>(expected revision)"] --> w7["INSERT immutable rows"] --> w8["COMMIT"] --> w9["Result + new revision"]
  end
```

```mermaid
flowchart LR
  subgraph read["Read path (brief)"]
    direction LR
    r1["Task ID"] --> r2["Adapter"] --> r3["brief.Service"] --> r4["BEGIN REPEATABLE READ,<br/>READ ONLY"] --> r5["task: subjects"] --> r6["decision: view per subject"] --> r7["validity: assess per record"] --> r8["COMMIT"] --> r9["Assemble sections<br/>+ omissions (pure)"] --> r10["Brief"]
  end
```

Writes are short transactions that change one aggregate under a lock. Reads assemble data from several modules inside one snapshot, then derive states in pure code.

---

## 8.6 LLD 1 — Go packages and imports

Arrows mean "imports". The diagram **illustrates** the intended shape; the **rules** below are a deny-list. `internal/archtest` checks them on every run of `go test ./...` ([02 §2.7](02-modules.md#27-enforcing-the-boundaries)). `adapter/client` and `adapter/login` are built; `adapter/mcp` is designed and not built.

```mermaid
flowchart TB
  cmd["cmd/cohivela"]
  cli["internal/adapter/cli"]
  wire["internal/adapter/wire"]
  http["internal/adapter/httpapi"]
  mcp["internal/adapter/mcp"]
  client["internal/adapter/client"]
  login["internal/adapter/login"]
  app["internal/app"]
  tenancy["internal/tenancy"]
  task["internal/task"]
  decision["internal/decision"]
  validity["internal/validity"]
  brief["internal/brief"]
  pg["internal/platform/postgres"]
  errs["internal/platform/errs"]
  idem["internal/platform/idempotency"]
  ids["internal/platform/ids"]
  clock["internal/platform/clock"]
  hashing["internal/platform/hashing"]
  config["internal/platform/config"]
  migr["internal/platform/migrations"]
  text["internal/platform/text"]

  cmd --> cli & mcp & config
  cli --> app & errs & config
  mcp --> client & wire & tenancy & errs & config
  cli --> client & login
  client --> wire & errs & text
  login --> tenancy & errs & clock & text & config
  app & config & migr --> errs
  cli --> tenancy & task & decision & validity & brief
  cli --> wire
  cli --> http
  http --> app & wire & tenancy & task & decision & validity & errs & config & clock & ids & text
  wire --> tenancy & task & decision & validity & brief & errs
  app --> tenancy & task & decision & validity & brief & pg & ids & clock & migr & config
  brief --> task & decision & validity & tenancy
  validity --> decision & tenancy
  decision & task --> tenancy
  tenancy & task & decision & validity & brief --> pg & errs & ids & clock
  tenancy & task & decision & validity --> idem & hashing & text
  idem --> pg & errs
  pg --> errs
```

Forbidden edges:

| Rule | Why |
|---|---|
| `platform/*` must not import a domain module, an adapter or `app` | Platform has no business meaning |
| A domain module must not import an adapter, `app`, `cmd`, or a transport library (`net/http`, the MCP SDK) | Rules must not depend on how they are called |
| A domain module must not import another domain module, **except** `brief → task, decision, validity`, `validity → decision`, and any module `→ tenancy` | Keeps the module call graph of [§8.3](#83-hld-3--components) |
| Adapters must not import `platform/postgres` or `platform/idempotency` | Adapters reach the database only through services |
| `adapter/client`, `adapter/login` and `adapter/mcp` must not import `app` or `adapter/httpapi`. `adapter/client` imports no domain module (`adapter/wire` does); `adapter/login` only `tenancy`, for the identity limits; `adapter/mcp` only `tenancy`, to parse a token. Test files may import `adapter/httpapi/httpapitest` | The clients of the API are not the server, and need no service |
| Only `adapter/cli` imports `adapter/login`, and test files may; `adapter/client` and `adapter/login` do not import each other | MCP can never read a stored login, and the client takes a credential without knowing where it came from |
| Only `adapter/httpapi` and `adapter/login` import `go-oidc`, and only `adapter/login` imports `oauth2` | One place each for the server's and the person's side of OIDC ([ADR-0014](decisions/0014-server-mode-identity.md)). Each verifies ID tokens with its own code, and one table of ID tokens in `adapter/httpapi/httpapitest` tests both ([09 §9.6, Login](09-server-mode.md#login), step 6) |

**Test files and helpers** ([ADR-0020](decisions/0020-import-rules-for-test-files.md), *Proposed*). The rules apply to the direct imports of every file under `cmd/` and `internal/`. A `_test.go` file obeys the rules of the package in its directory, with exactly two exceptions: it may import any `<package>test` helper package, and `adapter/login`. The other files of a helper obey the rules of its parent and may also import other helpers; no other file imports a helper. `test/e2e` is not restricted.

**Indirect imports of the clients.** Through no chain of production imports in this module do `adapter/client`, `adapter/login` or `adapter/mcp` reach `app`, `adapter/httpapi` or `adapter/cli`, and `adapter/client` and `adapter/mcp` do not reach `adapter/login`.

Allowed and expected: adapters import domain modules for their **input, result and error types** (for example `decision.DecideInput`), and `tenancy` to resolve handles, parse tokens, read the reason of a failed authentication, require an actor kind and read the identity limits; the HTTP adapter imports `task`, `decision` and `validity` for the input types of its routes. Only `app` **constructs** services.

## 8.7 LLD 2 — Types per module

Names are the intended Go identifiers. Field lists are abridged; the [data model](04-data-model.md) is authoritative for stored fields.

### Platform contracts

```go
// platform/postgres
type DBTX interface {
    Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
    Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
    QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}
// Each sets cohivela.workspace_id transaction-locally as its first statement
// (row-level security, §9.5) and refuses uuid.Nil.
func InTx(ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, fn func(tx pgx.Tx) error) error         // READ COMMITTED
func InReadTx(ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, fn func(tx pgx.Tx) error) error     // REPEATABLE READ, READ ONLY
func InSnapshotTx(ctx context.Context, pool *pgxpool.Pool, ws uuid.UUID, fn func(tx pgx.Tx) error) error // REPEATABLE READ, read-write (scan)
func InUnscopedReadTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error          // no workspace: resolving a slug only
func SetWorkspace(ctx context.Context, tx DBTX, ws uuid.UUID) error                                       // what the scoped helpers run first; for test-held transactions
const WorkspaceSetting = "cohivela.workspace_id"
// All four run fn at most 3 times in total (first try + 2 retries), with jittered backoff, when the returned
// error chain contains a *pgconn.PgError with SQLSTATE 40001 or 40P01 (found with errors.As,
// also after a store has wrapped it in an errs.Error). After the last attempt they return
// errs.Unavailable. fn must therefore be safe to re-run: no network calls, no outside writes.

// platform/errs
type Kind string // invalid, not_found, forbidden, revision_conflict, idempotency_conflict, conflict, unavailable
type Error struct { Kind Kind; Op string; Detail map[string]string; Err error } // Err keeps the cause, e.g. *pgconn.PgError; Unwrap returns it
func E(kind Kind, op string, detail map[string]string, err error) error
func KindOf(err error) Kind
func InvalidField(op, field, rule string) error // errs.Invalid naming the field and rule, never the value
func (e *Error) Message() string                  // "op (key=value ...)", printed by the edge after the kind

// platform/idempotency
type Scope struct { WorkspaceID, PrincipalID uuid.UUID; Operation, Key string }
func Do(ctx context.Context, tx DBTX, s Scope, requestHash [32]byte, now time.Time,
        effect func() (resultRef string, err error)) (resultRef string, replayed bool, err error)
func DoID(ctx context.Context, tx DBTX, s Scope, requestHash [32]byte, now time.Time,
          effect func() (uuid.UUID, error)) (id uuid.UUID, replayed bool, err error) // Do for an effect that creates one row
// now comes from the caller's injected clock, so this package needs no clock of its own.

// platform/clock and platform/ids
type Clock interface { Now() time.Time }          // UTC, truncated to microseconds
type Generator interface { New() uuid.UUID }       // UUIDv7 in production

// platform/hashing
func Sum(tag string, v any) [32]byte              // tag + "\n" + canonical JSON of v (content and request hashes)
func Raw(tag string, parts ...[]byte) [32]byte    // tag + "\n" + parts concatenated, no separators added; the caller passes key, "\n", validated, latest (07 §7.5)
```

### `tenancy`

```mermaid
classDiagram
  direction LR
  class Kind {
    <<enumeration>>
    human
    agent
    service
  }
  class Workspace {
    +ID uuid
    +Slug string
    +Name string
  }
  class Principal {
    +WorkspaceID uuid
    +ID uuid
    +Kind Kind
    +Handle string
    +DisabledAt *time
  }
  class Actor {
    +WorkspaceID uuid
    +PrincipalID uuid
    +Kind Kind
    +IsHuman() bool
  }
  class Service {
    +CreateWorkspace(ctx, in) CreateWorkspaceResult
    +AddPrincipal(ctx, actor, in) Principal
    +ListPrincipals(ctx, actor) List~Principal~
    +ResolveActor(ctx, workspaceSlug, handle) Actor
    +PrincipalByHandle(ctx, actor, handle) Principal
    +DisablePrincipal(ctx, actor, DisablePrincipalInput) Principal
    +LinkIdentity(ctx, actor, LinkIdentityInput) Identity
    +IssueToken(ctx, actor, IssueTokenInput) IssuedToken
    +ListTokens(ctx, actor) List~Token~
    +RevokeToken(ctx, actor, tokenID) Revocation
    +AuthenticateToken(ctx, workspaceSlug, token) Actor
    +AuthenticateIdentity(ctx, workspaceSlug, issuer, subject) Actor
  }
  class Identity {
    +PrincipalID uuid
    +Issuer string
    +Subject string
    +CreatedBy uuid
  }
  class Token {
    +ID uuid
    +PrincipalID uuid
    +HolderKind Kind
    +Label string
    +ExpiresAt time
    +Revocation *Revocation
  }
  class IssuedToken {
    +Token
    +Secret string
    +SecretShown bool
  }
  class Revocation {
    +TokenID uuid
    +RevokedBy uuid
    +RevokedAt time
  }
  Workspace "1" o-- "*" Principal
  Principal ..> Kind
  Actor ..> Kind
  Service ..> Actor : resolves
```

`RequireKind(op, actor, kinds...) error` is the shared authority helper; it returns `errs.Forbidden` with `actor_kind` and `rule=kind_not_allowed` in its details, wherever it is called (the CLI, a step-up route or any other). `CreateWorkspaceInput` carries the slug, the name and the first human's handle and display name, and optionally `FirstHumanIssuer` and `FirstHumanSubject`, both or neither, which link the first human to that OIDC identity in the same transaction (the adapter checks the issuer against `COHIVELA_OIDC_ISSUER`; the service validates both values like `LinkIdentity`). `CreateWorkspaceResult` holds the new `Workspace`, its first human `Principal` and, when the input named an identity, that `Identity` (its `CreatedBy` is the first human).

### `task`

```mermaid
classDiagram
  direction LR
  class State {
    <<enumeration>>
    backlog
    ready
    in_progress
    in_review
    blocked
    done
    cancelled
  }
  class Task {
    +WorkspaceID uuid
    +ID uuid
    +Title string
    +Objective string
    +Kind Kind
    +State State
    +OwnerID uuid
    +AssigneeID *uuid
    +Revision int64
  }
  class Transition {
    +From State
    +To State
    +HumanOnly bool
    +ReasonRequired bool
  }
  class rules {
    <<pure functions>>
    +CheckTransition(from, to, actorKind, reason) error
    +AllowedTargets(from, actorKind) List~State~
    +CheckExpectedRevision(current, expected) error
  }
  class Service {
    +Create(ctx, actor, CreateInput) Task
    +Get(ctx, actor, id) Task
    +List(ctx, actor, filter) List~Task~
    +Transition(ctx, actor, TransitionInput) Task
    +AddSubject(ctx, actor, AddSubjectInput) error
  }
  class read {
    <<exported, takes DBTX>>
    +SubjectsOf(ctx, tx, ws, taskID) List~string~
    +GetTx(ctx, tx, ws, taskID) Task
  }
  Task --> State
  Transition --> State
  Service ..> rules : uses
  Service ..> Task
```

### `decision`

```mermaid
classDiagram
  direction TB
  class Record {
    +WorkspaceID uuid
    +ID uuid
    +SubjectKey string
    +OwnerID uuid
    +LatestRevisionNo int
    +AcceptedRevisionNo *int
  }
  class Revision {
    +RevisionNo int
    +Title string
    +Context string
    +Chosen Option
    +Alternatives List~Alternative~
    +References List~Reference~
    +Reconsiders bool
    +WhatChanged string
    +ProposedVia string
    +AuthorID uuid
    +ContentHash bytes32
  }
  class Option {
    +Key OptionKey
    +Summary string
    +Rationale string
  }
  class Alternative {
    +Key OptionKey
    +Summary string
    +RejectionReason string
  }
  class HumanDecision {
    +RevisionNo int
    +ContentHash bytes32
    +Outcome Outcome
    +Reason string
    +DecidedBy uuid
  }
  class Outcome {
    <<enumeration>>
    accept
    reject
  }
  class Status {
    <<enumeration>>
    proposed
    accepted
    rejected
    superseded
    bypassed
  }
  class ReproposalMatch {
    +OptionKey OptionKey
    +Acknowledged bool
    +MatchedRevisionNo int
    +MatchedSource string
  }
  class rules {
    <<pure functions>>
    +NormalizeOptionKey(s) OptionKey
    +ContentHash(subject, rev) bytes32
    +StatusOf(revNo, latest, decisions) Status
    +RejectedOptions(decided) map~OptionKey, Rejection~
    +MatchReproposal(op, chosen, reconsiders, rejected) ReproposalMatch
  }
  class Service {
    +Propose(ctx, actor, ProposeInput) ProposeResult
    +Decide(ctx, actor, DecideInput) DecideResult
    +Show(ctx, actor, subject) View
  }
  class read {
    <<exported, takes DBTX>>
    +ViewBySubject(ctx, tx, ws, subject) View
    +AcceptedRevisions(ctx, tx, ws) List~RecordRef~
    +RecordForShare(ctx, tx, ws, decisionID) Record
    +RecordBySubject(ctx, tx, ws, subject) Record
  }
  Record "1" *-- "1..*" Revision
  Revision *-- "1" Option : chosen
  Revision *-- "0..20" Alternative
  Revision "1" -- "0..1" HumanDecision
  Revision "1" -- "0..1" ReproposalMatch
  HumanDecision --> Outcome
  Service ..> rules : uses
```

`ProposeInput` carries `SubjectKey`, `ExpectedLatestRevision`, `OwnerID` (first proposal only; the adapter resolves the handle through `tenancy`), the revision content and `IdempotencyKey`. `DecideInput` carries `SubjectKey`, `RevisionNo`, `ContentHash`, `Outcome`, `Reason` and `IdempotencyKey`. `ProposeResult` carries `DecisionID`, `RevisionNo`, `ContentHash` and the `Reproposal` match, if any. `DecideResult` carries `DecisionID` and the recorded `HumanDecision`. `View` is the record with every revision, its derived `Status`, its human decision and its match; the adapter selects a revision for `--revision`.

### `validity`

```mermaid
classDiagram
  direction TB
  class Dependency {
    +Key string
    +Kind string
    +LatestSeq int
  }
  class Version {
    +DependencyKey string
    +Seq int
    +Label string
    +ContentHash bytes32
    +ObservedAt time
    +Source string
    +RecordedBy uuid
    +RecordedAt time
  }
  class Declaration {
    +DecisionID uuid
    +DependencyKey string
    +DeclaredBy uuid
    +DeclaredAt time
  }
  class Validation {
    +ID uuid
    +DecisionID uuid
    +RevisionNo int
    +ContentHash bytes32
    +Result Result
    +Rationale string
    +ValidatedBy uuid
    +ValidatedAt time
    +Checks List~Check~
  }
  class Check {
    +DependencyKey string
    +Seq int
    +ContentHash bytes32
  }
  class Result {
    <<enumeration>>
    supported
    uncertain
    unsupported
  }
  class State {
    <<enumeration>>
    not_applicable
    not_tracked
    unknown
    current
    needs_revalidation
    uncertain
    invalidated
  }
  class Assessment {
    +State State
    +LastValidation *Validation
    +Latest List~LatestVersion~
    +Fingerprints List~Fingerprint~
  }
  class LatestVersion {
    +DependencyKey string
    +Seq int
    +ContentHash bytes32
  }
  class Fingerprint {
    +DependencyKey string
    +ValidatedSeq *int
    +LatestSeq *int
    +Hash bytes32
  }
  class Item {
    +ID uuid
    +DecisionID uuid
    +DependencyKey string
    +AcceptedRevisionNo int
    +ValidatedSeq *int
    +LatestSeq *int
    +Fingerprint bytes32
    +State ItemState
    +CloseRule string
  }
  class rules {
    <<pure functions>>
    +Derive(accepted, latestVersions, lastValidation) Assessment
    +FingerprintOf(key, validatedHash, latestHash) bytes32
    +CloseRuleFor(item, accepted, lastValidation, currentFingerprints) CloseRule
  }
  class Service {
    +Declare(ctx, actor, DeclareInput) Declaration
    +RecordVersion(ctx, actor, RecordInput) Version
    +Validate(ctx, actor, ValidateInput) Validation
    +Scan(ctx, actor) ScanResult
    +ListItems(ctx, actor, ItemFilter) List~Item~
  }
  class read {
    <<exported, takes DBTX>>
    +Assess(ctx, tx, ws, decisionID, acceptedRev) Assessment
    +OpenItems(ctx, tx, ws, decisionID) List~Item~
  }
  Dependency "1" *-- "*" Version
  Declaration --> Dependency
  Validation *-- "*" Check
  Check --> Version
  Validation --> Result
  Assessment --> State
  Service ..> rules : uses
```

`DeclareInput` carries `SubjectKey`, `DependencyKey` and `IdempotencyKey`. `RecordInput` carries `DependencyKey`, `Label`, `ContentHash`, an optional `ObservedAt` (default: the clock), `Source` (default `manual`) and `IdempotencyKey`. `ValidateInput` carries `SubjectKey`, `RevisionNo`, `ContentHash`, `Result`, `Rationale`, the `Checked` sequence per dependency key and `IdempotencyKey`. `ScanResult` counts the records scanned and the items created, resolved and made obsolete; `ItemFilter` selects a state or all. `decision` exports `AcceptedRevisions`, `RecordBySubject`, `RecordForShare` and `ValidSubjectKey` (dependency keys share the subject-key format) for them, so `validity` never reads `decision`'s tables.

### `brief`

```mermaid
classDiagram
  direction LR
  class Brief {
    +Schema string
    +GeneratedAt time
    +Task TaskSummary
    +Subjects List~SubjectSection~
    +Omissions List~Omission~
  }
  class SubjectSection {
    +SubjectKey string
    +DecisionID uuid
    +LatestRevision int
    +Accepted *AcceptedView
    +RejectedOptions List~RejectedOption~
    +Pending *PendingView
    +Validity Assessment
    +OpenItems List~Item~
  }
  class AcceptedView {
    +RevisionNo int
    +Title, Context string
    +Chosen Option
    +ContentHash bytes32
    +Proposal Written
    +AcceptedBy uuid
    +AcceptedAt time
    +Reason string
  }
  class RejectedOption {
    +OptionKey OptionKey
    +Summary string
    +SummaryBy Written
    +Reason string
    +ReasonBy Written
    +RevisionNo int
    +Source MatchedSource
    +DecidedBy uuid
    +DecidedAt time
    +Reconsiderations List~Reconsideration~
  }
  class PendingView {
    +RevisionNo int
    +Title, Context string
    +Chosen Option
    +Alternatives List~Alternative~
    +ContentHash bytes32
    +Proposal Written
    +Reproposal *ReproposalMatch
    +EarlierRejection *Rejection
    +WhatChanged string
  }
  class Written {
    +By uuid
    +Kind Kind
    +ProposedVia ProposedVia
  }
  class Omission {
    +SubjectKey string
    +Reason string
  }
  class Service {
    +Get(ctx, actor, taskID) Brief
  }
  Brief *-- SubjectSection
  Brief *-- Omission
  SubjectSection *-- AcceptedView
  SubjectSection *-- RejectedOption
  SubjectSection *-- PendingView
```

Omission reasons: `no_decision_record`, `no_accepted_revision`. A record without an accepted revision still has a section (its pending proposal and latest revision) and is also listed as an omission. The unexported `build` is the pure assembly; `Get` reads in one `InReadTx` snapshot, using `task.GetTx`, `task.SubjectsOf`, `tenancy.PrincipalTx` (the task creator's kind), `decision.ViewBySubject`, `validity.Assess` and `validity.OpenItems`. `Subjects`, `Omissions`, `RejectedOptions`, `Reconsiderations`, `OpenItems` and `Pending.Alternatives` are never nil; sections and omissions are sorted by subject key.

## 8.8 LLD 3 — Request lifecycle

One CLI command, `cohivela decision accept`, end to end.

```mermaid
sequenceDiagram
  autonumber
  participant OS as Shell / OS
  participant Main as cmd/cohivela main()
  participant Run as run()
  participant CLI as adapter/cli
  participant App as app.New
  participant Ten as tenancy.Service
  participant Dec as decision.Service
  participant PG as platform/postgres
  participant DB as PostgreSQL

  OS->>Main: argv, env, SIGINT/SIGTERM
  Main->>Run: ctx with signal cancellation
  Run->>CLI: dispatch "decision accept"
  CLI->>CLI: parse flags → DecideInput (no I/O)
  CLI->>App: build services (config, pool, clock, ids)
  App->>PG: Open(ctx, COHIVELA_DATABASE_URL) (only `serve` builds a logger)
  CLI->>Ten: ResolveActor(ctx, workspace, --as)
  Ten->>DB: InUnscopedReadTx: SELECT workspace id by slug
  Ten->>DB: InReadTx(workspace): SELECT principal (handle, not disabled)
  CLI->>Dec: Decide(ctx, actor, input)
  Dec->>Dec: validate shape, then RequireKind(actor, human)
  Dec->>PG: InTx(actor.WorkspaceID, fn): set_config first
  PG->>DB: BEGIN … idempotency claim … UPDATE … INSERT … COMMIT
  PG-->>Dec: nil or *errs.Error
  Dec-->>CLI: DecideResult or error
  CLI->>CLI: result to stdout (text or --json), error to stderr
  CLI-->>Run: exit code from errs.KindOf(err)
  Run-->>Main: code
  Main->>OS: os.Exit(code), after pool.Close()
```

The same decision over HTTP, `POST /v1/workspaces/{ws}/decisions/{subject}/revisions/{n}/decision`. The order of the checks is that of [§9.4](09-server-mode.md#94-requests-and-errors).

```mermaid
sequenceDiagram
  autonumber
  participant C as Client (CLI remote mode)
  participant L as httpapi observe, limit
  participant A as httpapi authed
  participant V as OIDC verifier
  participant Ten as tenancy.Service
  participant H as httpapi handler
  participant Dec as decision.Service
  participant DB as PostgreSQL

  C->>L: HTTPS, Bearer ID token, Idempotency-Key, JSON body
  L->>L: request ID, in-flight cap, address rate limit, 30 s deadline, 1 MiB body cap
  L->>A: canonical path, matched route
  A->>V: discovery available, then Verify (no database, no transaction)
  V-->>A: issuer, subject, auth_time
  A->>Ten: AuthenticateIdentity(slug, issuer, subject)
  Ten->>DB: slug lookup, then the identity in the workspace's read transaction
  Ten-->>A: Actor (human)
  A->>A: principal rate limit, then step-up: kind human, auth_time within COHIVELA_STEP_UP_MAX_AGE
  A->>H: actor
  H->>H: path {n}, Idempotency-Key, strict body → DecideInput
  H->>Dec: Decide(ctx, actor, input)
  Dec->>DB: InTx(workspace): idempotency claim, UPDATE, INSERT, COMMIT
  Dec-->>H: DecideResult or error
  H-->>C: 200 cohivela.decision.decided.v1, or the status of the error kind
  L->>L: one log line: route pattern, actor, status, never the body
```

The same command in the CLI's remote mode, with a person's stored login and a login that is not recent (built; an agent or service token has no login or step-up). The rules are those of [§9.6](09-server-mode.md#96-clients).

```mermaid
sequenceDiagram
  autonumber
  participant CLI as adapter/cli
  participant L as adapter/login
  participant C as adapter/client
  participant S as cohivela serve
  participant I as OIDC provider
  actor P as Person

  CLI->>CLI: parse flags, choose remote mode, check the settings
  CLI->>L: credential for this server URL
  L->>L: read login.json, renew under the lock when exp is near
  L-->>CLI: ID token
  CLI->>CLI: generate the idempotency key, print it on stderr
  CLI->>C: decide(subject, revision, document, key)
  C->>S: POST …/revisions/{n}/decision
  S-->>C: 401 rule=recent_login_required
  C-->>CLI: unauthenticated, that rule
  CLI->>L: step-up login (only on a terminal)
  L->>I: discovery document
  L->>P: authorization URL on stderr (prompt=login, max_age=0)
  P->>I: logs in, in the browser
  I-->>L: redirect to 127.0.0.1 with code and state
  L->>I: code and PKCE verifier
  I-->>L: ID token
  L->>L: verify, nonce, same account, auth_time, then store
  L-->>CLI: ID token
  CLI->>C: the same request, the same key
  C->>S: POST …/revisions/{n}/decision
  S-->>C: 200 cohivela.decision.decided.v1
  C-->>CLI: document and its bytes
  CLI->>CLI: text from the document, or the bytes with --json
```

## 8.9 LLD 4 — Transaction map

| Operation | Isolation | Locks taken | Tables written | Idempotency key |
|---|---|---|---|---|
| `workspace create` | READ COMMITTED | — | `workspaces`, `principals`, `identities` (only when the first human is linked to an identity) | no (the unique slug is the guard; no workspace or principal exists yet to scope a key) |
| `principal add` | READ COMMITTED | — | `principals` | yes |
| `task create` | READ COMMITTED | — | `tasks`, `task_transitions` (creation row, revision 1) | yes |
| `task move` | READ COMMITTED | row: `tasks` (conditional UPDATE) | `tasks`, `task_transitions` | no (expected revision) |
| `task subject add` | READ COMMITTED | — | `task_subjects` | yes |
| `decision propose` | READ COMMITTED | row: `decision_records` | `decision_records`, `decision_revisions`, `decision_alternatives`, `revision_references`, `reproposal_matches` | yes |
| `principal disable` | READ COMMITTED | `FOR NO KEY UPDATE`: the workspace's active humans, in ID order (the last active human stays; an actor disabled while waiting may not act) | `principal_disablements`, `principals (disabled_at)` | yes |
| `identity link`, `token issue` | READ COMMITTED | `FOR SHARE`: the target principal, so a concurrent disable waits | `identities`; `tokens` | yes |
| `token revoke` | READ COMMITTED | — | `token_revocations` (`ON CONFLICT DO NOTHING`) | no (naturally idempotent) |
| authenticate a token or identity | `InUnscopedReadTx` for the slug, then REPEATABLE READ, READ ONLY | — | — | no |
| `decision accept / reject` | READ COMMITTED | row: `decision_records`; deferred FK at commit | `decision_records`, `human_decisions` | yes |
| `dependency declare` | READ COMMITTED | — | `dependencies` (upsert), `decision_dependencies` | yes |
| `dependency record` | READ COMMITTED | row: `dependencies` | `dependencies`, `dependency_versions` | yes |
| `validation record` | READ COMMITTED | `FOR SHARE`: `decision_records`, `dependencies` | `validation_observations`, `validation_checks` | yes |
| `revalidation scan` | READ ONLY snapshot to list records, then REPEATABLE READ per record (retried on `40001`) | `FOR SHARE`: `decision_records` row; `FOR UPDATE`: the record's open `revalidation_items` | `revalidation_items`, `revalidation_item_transitions` | no (naturally idempotent) |
| `brief`, `show`, `list` | REPEATABLE READ, READ ONLY | — | — | no |
| `migrate up` | One transaction per migration (goose) | session advisory lock (goose's fixed ID) for the whole run | the migrated tables, `goose_db_version` | no (applied versions are skipped) |

Every write transaction also writes `idempotency_keys` when it takes a key. No transaction makes a network call.

## 8.10 LLD 5 — Error flow

```mermaid
flowchart LR
  sql["PostgreSQL error<br/>SQLSTATE + constraint name"] --> store["module store.go<br/>map by constraint name"]
  store -- "known constraint" --> kind["errs.Error{Kind, Op, Detail}"]
  store -- "unknown" --> fb["platform/postgres fallback<br/>23505→conflict · 23503/23514→invalid<br/>conn→unavailable"] --> kind
  sql -- "40001 / 40P01 (cause kept)" --> retry["InTx re-runs fn<br/>at most 3 attempts, then unavailable"]
  rule["pure rule violation"] --> kind
  authz["RequireKind failed"] --> kind
  kind --> svc["service wraps with op: %w"]
  svc --> cli["CLI: stderr 'cohivela: code: message'<br/>exit 1–6"]
  svc --> http["HTTP: status + JSON error"]
  http -. "remote mode" .-> client["client: error document of the table of §9.6,<br/>anything else is unavailable"]
  client -.-> cli
  client -.-> mcp["MCP: tool result isError + body (not built)"]
```

A deferred foreign key (the accepted-pointer binding) fails at `COMMIT`, outside any `store.go`; it can only fire because of a bug, so the fallback mapping (`invalid`) is acceptable there.

`Detail` holds identifiers and conflicting values only (for example `latest_revision=4`), never titles, reasons or other content.

## 8.11 LLD 6 — State machines

| Machine | Defined in |
|---|---|
| Revision status (proposed → accepted / rejected / bypassed → superseded) | [Domain model §3.2](03-domain-model.md#32-decision-records-and-revisions) |
| Validity (derived, seven states) | [Domain model §3.4](03-domain-model.md#34-validity-and-revalidation) |
| Revalidation item (open → resolved / obsolete) | [Domain model §3.4](03-domain-model.md#34-validity-and-revalidation) |
| Task (backlog → … → done, blocked, cancelled) | [Domain model §3.5](03-domain-model.md#35-tasks) |

They are drawn once, next to the rules that define them, so a diagram can never disagree with its rule.
