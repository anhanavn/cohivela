# Glossary

Each term is defined once here and used with exactly this meaning in code, documentation and user interfaces.

| Term | Definition |
|---|---|
| **Accepted** | Status of the one revision of a decision record that a human accepted and that has not been superseded |
| **Actor** | The principal performing the current operation, resolved by the adapter and passed explicitly to the service |
| **Adapter** | A thin layer that turns a transport (CLI, MCP, HTTP) into service calls and domain errors into transport errors |
| **Alternative** | An option considered and rejected in a revision, with a required rejection reason |
| **Brief** | The read model an agent or person reads before working on a task: accepted decisions, rejected alternatives, validity, pending proposals and omissions |
| **Bypassed** | Status of a proposed revision that was never decided before a newer revision was proposed |
| **Change fingerprint** | Hash identifying one specific dependency change relative to one validation; deduplicates revalidation items |
| **Chosen option** | The option a revision proposes, with its rationale |
| **Content hash** | Domain-tagged SHA-256 of a revision's content; what a human decision binds to |
| **Decision record** | One question in a workspace, identified by a subject key, with a linear history of revisions |
| **Declared dependency** | An explicit link from a decision record to a dependency key it relies on |
| **Dependency key** | Opaque, stable name of something a decision relies on, such as `contract:reserve-ip-api` |
| **Dependency version** | An append-only recorded fact that a dependency had a given content hash at a given time. Recorded, never detected |
| **Discovery** | In server mode, the server's first successful read, kept for the life of the process, of the OIDC issuer's `/.well-known/openid-configuration` document, which gives its key set and signing algorithms; ID tokens cannot be verified before it has succeeded ([§9.3](09-server-mode.md#93-identities-and-credentials)) |
| **Expected revision** | The revision a write was based on. A mismatch fails with `revision_conflict` instead of overwriting |
| **Human decision** | `accept` or `reject` of one exact revision and content hash, by a human, final |
| **ID token** | In server mode, the signed OIDC token that proves a person's login. The server verifies it against the configured issuer and reads `sub` (who) and `auth_time` (when they last logged in) from it ([§9.3](09-server-mode.md#93-identities-and-credentials)) |
| **Idempotency key** | A caller-chosen key that makes retrying a create safe: same key and request return the original result |
| **Identity** | In server mode, the link from an OIDC issuer and subject to one human principal of one workspace ([§9.3](09-server-mode.md#93-identities-and-credentials)) |
| **Lifecycle** | Whether a decision record is `active` or `archived` (archiving arrives after M1); independent of revision status and validity |
| **Local mode** | The CLI with a database URL and `--as`; verifies no one; for development, demos and single-user use |
| **Login** | In server mode, a person's sign-in at the organization's OIDC provider, which gives the CLI an ID token. `cohivela login` runs the authorization code flow with PKCE as a public client on a loopback redirect, never contacts the Cohivela server, and stores the result as the stored login ([§9.6](09-server-mode.md#login)) |
| **Module** | A Go package under `internal/` that owns specific tables and exposes an application service |
| **Not acknowledged** | Flag on a revision that chooses a previously rejected option without declaring a reconsideration |
| **Omission** | An explicit statement in a brief that something expected is missing, e.g. a subject with no decision record |
| **Option key** | Normalized identifier of an option, used to recognize the same option across revisions |
| **Principal** | A human, agent or service that can act in a workspace. Per workspace |
| **Proposed** | Status of the latest revision of a record while no human has decided it |
| **Reconsideration** | A revision that deliberately brings back a rejected option and states what changed |
| **Rejected** | Status of a revision a human rejected. Also: an option is *rejected* when its most recent verdict is a rejection — as an alternative of an accepted revision, or as the choice of a rejected revision |
| **Remote mode** | The CLI as a client of a server, chosen by `COHIVELA_SERVER_URL`; its credential is an agent's or service's token in `COHIVELA_TOKEN` or, without it, a person's stored login ([§9.6](09-server-mode.md#96-clients)) |
| **Request document** | The strict JSON body of an HTTP API request; its fields use the names of the response documents, with handles where the CLI takes handles ([§9.4](09-server-mode.md#94-requests-and-errors), [ADR-0018](decisions/0018-http-request-documents-use-response-field-names.md)) |
| **Revalidation item** | A routed work item telling a decision's owner that a dependency it was validated against has changed |
| **Revision** | One immutable proposed answer within a decision record, numbered from 1 |
| **Scan** | The idempotent command that derives validity for all decisions and creates or closes revalidation items |
| **Server mode** | Running `cohivela serve`, which holds the database credentials and authenticates every request ([§9](09-server-mode.md)) |
| **Step-up** | The rule that the operations in bold in the authority matrix (03 §3.7) need a recent interactive login in server mode: the person's ID token must carry an `auth_time` no older than `COHIVELA_STEP_UP_MAX_AGE` ([§9.3](09-server-mode.md#93-identities-and-credentials)). When the server refuses a request as too old, `cohivela` at a terminal logs the person in again and sends the request once more ([§9.6](09-server-mode.md#step-up-in-the-cli)) |
| **Stored login** | In remote mode, the one file in which a person's CLI keeps the tokens of their last login, bound to one server URL, issuer and client ID, renewed when it is about to expire and removed by `cohivela logout` ([§9.6](09-server-mode.md#stored-login)) |
| **Subject key** | Stable, unique-per-workspace identifier of a decision record's question |
| **Superseded** | Status of a previously accepted revision after a later revision was accepted |
| **Task** | A unit of work that declares the decision subjects it depends on. Not an issue-tracker replacement |
| **Token** | In server mode, a secret a person issues to an agent or service principal; expires and can be revoked ([§9.3](09-server-mode.md#93-identities-and-credentials)) |
| **Validation** | An immutable human observation that an accepted revision is supported, uncertain or unsupported against exact dependency versions |
| **Validity** | Derived state of a decision's accepted revision relative to its dependencies: `not_applicable`, `not_tracked`, `unknown`, `current`, `needs_revalidation`, `uncertain`, `invalidated` |
| **Workspace** | The tenant boundary. Nothing links across workspaces |
