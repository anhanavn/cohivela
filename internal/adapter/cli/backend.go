package cli

import (
	"context"
	"encoding/json"
	"io"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// document is the answer of a backend: the decoded document, and the bytes the
// server sent when a server did. Raw is empty when the document was built from a
// service's result. With --json the command writes Raw when there is some, so that
// a field this CLI does not know passes through, and encodes Doc otherwise
// (09 §9.6).
type document[T any] struct {
	Doc T
	Raw []byte
}

// keyFunc gives the idempotency key of a write: --idempotency-key, or a fresh
// one that it reports on stderr (cmd.key). A backend calls it at the point where
// it first needs the key, after it has resolved what can fail before, so that a
// command that fails there has not reported a key that was never used.
type keyFunc func() string

// backend is what a command calls after it has mapped its flags and arguments to
// the request document of its route (09 §9.4, §9.6, ADR-0019): one method per
// route, with the arguments of the path, the key when the route takes one, and
// the request document. The CLI maps flags once, for every backend; a backend does
// not see a flag. localBackend calls the services; the backend of the remote mode
// calls adapter/client, whose methods these mirror.
type backend interface {
	// whoami is GET /me. Local mode has no server to ask: its backend answers with
	// the missing COHIVELA_SERVER_URL (09 §9.6).
	whoami(ctx context.Context) (document[wire.Me], error)

	addPrincipal(ctx context.Context, key keyFunc, in wire.AddPrincipalRequest) (document[wire.PrincipalDoc], error)
	listPrincipals(ctx context.Context) (document[wire.Principals], error)
	disablePrincipal(ctx context.Context, handle string, key keyFunc, in wire.DisablePrincipalRequest) (document[wire.PrincipalDoc], error)
	linkIdentity(ctx context.Context, handle string, key keyFunc, in wire.LinkIdentityRequest) (document[wire.Identity], error)
	issueToken(ctx context.Context, key keyFunc, in wire.IssueTokenRequest) (document[wire.IssuedToken], error)
	listTokens(ctx context.Context) (document[wire.Tokens], error)
	revokeToken(ctx context.Context, id uuid.UUID) (document[wire.RevocationDoc], error)

	createTask(ctx context.Context, key keyFunc, in wire.CreateTaskRequest) (document[wire.Task], error)
	getTask(ctx context.Context, id uuid.UUID) (document[wire.Task], error)
	transitionTask(ctx context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (document[wire.Task], error)
	addTaskSubject(ctx context.Context, id uuid.UUID, key keyFunc, in wire.AddTaskSubjectRequest) (document[wire.Done], error)
	getBrief(ctx context.Context, id uuid.UUID) (document[wire.Brief], error)

	proposeRevision(ctx context.Context, subject string, key keyFunc, in wire.ProposeRevisionRequest) (document[wire.Proposed], error)
	// showDecision reads a record. A revisionNo other than 0 chooses that revision
	// of the history, and a record without it is not_found, as wire.OnlyRevision says.
	showDecision(ctx context.Context, subject string, revisionNo int) (document[wire.Decision], error)
	decideRevision(ctx context.Context, subject string, revisionNo int, key keyFunc, in wire.DecideRevisionRequest) (document[wire.Decided], error)

	declareDependency(ctx context.Context, subject string, key keyFunc, in wire.DeclareDependencyRequest) (document[wire.Declared], error)
	recordVersion(ctx context.Context, dependencyKey string, key keyFunc, in wire.RecordVersionRequest) (document[wire.Version], error)
	recordValidation(ctx context.Context, subject string, key keyFunc, in wire.ValidateRequest) (document[wire.ValidationDoc], error)
	scanRevalidation(ctx context.Context) (document[wire.Scan], error)
	listRevalidationItems(ctx context.Context, state string) (document[wire.Items], error)
}

// requireWorkspace refuses an empty --workspace in both modes, before anything is
// opened or sent: the same error, so that the two cannot differ (09 §9.6, Mode and
// settings). It is the first check of the local backend and the third of the
// remote one, after the server URL and the token.
func requireWorkspace(slug string) error {
	if slug == "" {
		return errs.E(errs.Invalid, "cli.actor", map[string]string{"flag": "--workspace", "variable": config.EnvWorkspace, "rule": "required"}, nil)
	}
	return nil
}

// emit writes the result of a command: with --json the server's bytes, or else the
// document as one JSON value; the text of the command otherwise. A command prints
// nothing else on stdout (GO-CLI-01).
func emit[T any](c *cmd, d document[T], text func(w io.Writer, doc T)) error {
	if c.g.json {
		if len(d.Raw) > 0 {
			_, err := c.stdout.Write(d.Raw)
			return err
		}
		enc := json.NewEncoder(c.stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(d.Doc)
	}
	text(c.stdout, d.Doc)
	return nil
}
