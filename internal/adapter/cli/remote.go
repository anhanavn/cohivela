package cli

import (
	"context"
	"math"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// remoteBackend runs a command against the server over HTTP: the remote mode of
// 09 §9.6, chosen by COHIVELA_SERVER_URL. It holds no service and opens no
// database; it hands each request document, which the command has already mapped
// from its flags, to adapter/client, and returns what the server answered with its
// bytes, so that --json writes them unchanged.
//
// The only credential of this version is COHIVELA_TOKEN. A stored login, and with
// it the person's commands, come with `cohivela login`, which is not built: without
// the token a command answers as a person who is not logged in.
//
// The settings are checked when the first request is made (connect), after the
// command has checked its own flags and before anything is sent, in the order 09
// §9.6 gives: the server URL, the token when it is set, the workspace, then the
// credential.
type remoteBackend struct {
	cfg       config.Config
	workspace string // --workspace, or COHIVELA_WORKSPACE
	api       *client.Client
}

var _ backend = (*remoteBackend)(nil)

// settingError is an invalid or missing setting: the variable and the rule it
// breaks, never its value, which may hold a credential (07 §7.7).
func settingError(variable, rule string) error {
	return errs.E(errs.Invalid, "cli.settings", map[string]string{"variable": variable, "rule": rule}, nil)
}

// noStoredLogin is the answer of remote mode without COHIVELA_TOKEN: the person is
// not logged in (09 §9.6, Stored login). No login file exists in this version of
// the CLI and none is read, so nothing is sent. The operation is the one the stored
// login's own errors have (Login errors).
func noStoredLogin() error {
	return errs.E(errs.Unauthenticated, "login.Load", map[string]string{"rule": "not_logged_in"}, nil)
}

// connect checks the settings of the remote mode and builds the client, once. It
// sends nothing. The checks run in this order, and the first failure is the one
// reported: COHIVELA_SERVER_URL (https, or http on a loopback IP literal, no user
// information, path, query or fragment), COHIVELA_TOKEN when it is set (it must
// parse as a chv_ token, and when it fails there is no fall back to a stored
// login), --workspace, and then a credential at all.
func (b *remoteBackend) connect() (*client.Client, error) {
	if b.api != nil {
		return b.api, nil
	}
	if _, err := client.NormalizeServerURL(b.cfg.ServerURL); err != nil { // its own error names a field, not our variable, and is dropped
		return nil, settingError(config.EnvServerURL, "malformed")
	}
	if b.cfg.Token != "" {
		if _, _, ok := tenancy.ParseToken(b.cfg.Token); !ok {
			return nil, settingError(config.EnvToken, "malformed")
		}
	}
	if err := requireWorkspace(b.workspace); err != nil {
		return nil, err
	}
	if b.cfg.Token == "" {
		return nil, noStoredLogin()
	}
	api, err := client.New(client.Config{ServerURL: b.cfg.ServerURL, Workspace: b.workspace, Credential: b.cfg.Token})
	if err != nil {
		return nil, err // every setting was checked above, so this is not reachable
	}
	b.api = api
	return api, nil
}

// call runs one request of the client once the settings hold, and returns its
// document with the server's bytes. The idempotency key of a write is asked for
// inside f, so after the settings have been checked and a failure there has
// reported no key.
func call[T any](b *remoteBackend, f func(*client.Client) (client.Document[T], error)) (document[T], error) {
	api, err := b.connect()
	if err != nil {
		return document[T]{}, err
	}
	d, err := f(api)
	if err != nil {
		return document[T]{}, err
	}
	return document[T]{Doc: d.Doc, Raw: d.Raw}, nil
}

func (b *remoteBackend) whoami(ctx context.Context) (document[wire.Me], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Me], error) { return c.Me(ctx) })
}

func (b *remoteBackend) addPrincipal(ctx context.Context, key keyFunc, in wire.AddPrincipalRequest) (document[wire.PrincipalDoc], error) {
	return call(b, func(c *client.Client) (client.Document[wire.PrincipalDoc], error) {
		return c.AddPrincipal(ctx, key(), in)
	})
}

func (b *remoteBackend) listPrincipals(ctx context.Context) (document[wire.Principals], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Principals], error) { return c.ListPrincipals(ctx) })
}

func (b *remoteBackend) disablePrincipal(ctx context.Context, handle string, key keyFunc, in wire.DisablePrincipalRequest) (document[wire.PrincipalDoc], error) {
	return call(b, func(c *client.Client) (client.Document[wire.PrincipalDoc], error) {
		return c.DisablePrincipal(ctx, handle, key(), in)
	})
}

func (b *remoteBackend) linkIdentity(ctx context.Context, handle string, key keyFunc, in wire.LinkIdentityRequest) (document[wire.Identity], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Identity], error) {
		return c.LinkIdentity(ctx, handle, key(), in)
	})
}

func (b *remoteBackend) issueToken(ctx context.Context, key keyFunc, in wire.IssueTokenRequest) (document[wire.IssuedToken], error) {
	return call(b, func(c *client.Client) (client.Document[wire.IssuedToken], error) { return c.IssueToken(ctx, key(), in) })
}

func (b *remoteBackend) listTokens(ctx context.Context) (document[wire.Tokens], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Tokens], error) { return c.ListTokens(ctx) })
}

func (b *remoteBackend) revokeToken(ctx context.Context, id uuid.UUID) (document[wire.RevocationDoc], error) {
	return call(b, func(c *client.Client) (client.Document[wire.RevocationDoc], error) { return c.RevokeToken(ctx, id) })
}

func (b *remoteBackend) createTask(ctx context.Context, key keyFunc, in wire.CreateTaskRequest) (document[wire.Task], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Task], error) { return c.CreateTask(ctx, key(), in) })
}

func (b *remoteBackend) getTask(ctx context.Context, id uuid.UUID) (document[wire.Task], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Task], error) { return c.GetTask(ctx, id) })
}

func (b *remoteBackend) transitionTask(ctx context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (document[wire.Task], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Task], error) { return c.TransitionTask(ctx, id, in) })
}

func (b *remoteBackend) addTaskSubject(ctx context.Context, id uuid.UUID, key keyFunc, in wire.AddTaskSubjectRequest) (document[wire.Done], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Done], error) {
		return c.AddTaskSubject(ctx, id, key(), in)
	})
}

func (b *remoteBackend) getBrief(ctx context.Context, id uuid.UUID) (document[wire.Brief], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Brief], error) { return c.GetBrief(ctx, id) })
}

func (b *remoteBackend) proposeRevision(ctx context.Context, subject string, key keyFunc, in wire.ProposeRevisionRequest) (document[wire.Proposed], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Proposed], error) {
		return c.ProposeRevision(ctx, subject, key(), in)
	})
}

// showDecision sends ?revision_no only for 1 to 2,147,483,647, the numbers the
// server accepts, and nothing for 0, which is the whole record, as in local mode.
// For any other number it reads the whole record and chooses with
// wire.OnlyRevision, so that the answer is the not_found with
// rule=no_such_revision of local mode and not the server's invalid for a number it
// cannot take (09 §9.6, Requests). The record is read first, so a subject that does
// not exist, or a credential that may not read it, answers before the number does.
func (b *remoteBackend) showDecision(ctx context.Context, subject string, revisionNo int) (document[wire.Decision], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Decision], error) {
		if revisionNo == 0 || (revisionNo >= 1 && revisionNo <= math.MaxInt32) {
			return c.ShowDecision(ctx, subject, revisionNo)
		}
		whole, err := c.ShowDecision(ctx, subject, 0)
		if err != nil {
			return client.Document[wire.Decision]{}, err
		}
		only, err := wire.OnlyRevision("cli.decision", whole.Doc, revisionNo)
		// No bytes: they are the whole record's, and --json encodes the document.
		return client.Document[wire.Decision]{Doc: only}, err
	})
}

func (b *remoteBackend) decideRevision(ctx context.Context, subject string, revisionNo int, key keyFunc, in wire.DecideRevisionRequest) (document[wire.Decided], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Decided], error) {
		return c.DecideRevision(ctx, subject, revisionNo, key(), in)
	})
}

func (b *remoteBackend) declareDependency(ctx context.Context, subject string, key keyFunc, in wire.DeclareDependencyRequest) (document[wire.Declared], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Declared], error) {
		return c.DeclareDependency(ctx, subject, key(), in)
	})
}

func (b *remoteBackend) recordVersion(ctx context.Context, dependencyKey string, key keyFunc, in wire.RecordVersionRequest) (document[wire.Version], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Version], error) {
		return c.RecordVersion(ctx, dependencyKey, key(), in)
	})
}

func (b *remoteBackend) recordValidation(ctx context.Context, subject string, key keyFunc, in wire.ValidateRequest) (document[wire.ValidationDoc], error) {
	return call(b, func(c *client.Client) (client.Document[wire.ValidationDoc], error) {
		return c.RecordValidation(ctx, subject, key(), in)
	})
}

func (b *remoteBackend) scanRevalidation(ctx context.Context) (document[wire.Scan], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Scan], error) { return c.ScanRevalidation(ctx) })
}

// listRevalidationItems sends no ?state for an empty state, which is every state, as
// in local mode: the client leaves it out (09 §9.4).
func (b *remoteBackend) listRevalidationItems(ctx context.Context, state string) (document[wire.Items], error) {
	return call(b, func(c *client.Client) (client.Document[wire.Items], error) {
		return c.ListRevalidationItems(ctx, state)
	})
}
