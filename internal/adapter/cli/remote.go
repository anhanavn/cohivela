package cli

import (
	"context"
	"errors"
	"math"
	"net/http"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/client"
	"github.com/anhanavn/cohivela/internal/adapter/login"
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
// The credential is COHIVELA_TOKEN, an agent's or a service's, when it is set, and
// then no login file is read, whatever fails. Without it the credential is the
// person's stored login, renewed when it is about to expire (login.Credential). A
// person's request that the server refuses as too old for a step-up operation is
// sent once more after a new login, when a person is at the terminal (stepUp).
//
// The settings are checked when the first request is made (connect), after the
// command has checked its own flags and before anything is sent, in the order 09
// §9.6 gives: the server URL, the token when it is set, the workspace, then the
// credential: the port of the login, and the stored login.
type remoteBackend struct {
	cfg       config.Config
	workspace string // --workspace, or COHIVELA_WORKSPACE
	env       *loginEnv
	api       *client.Client

	// What a step-up needs of the stored login the credential came from.
	key        login.Key // the full key of the stored login the credential came from
	port       int       // COHIVELA_LOGIN_PORT
	credential string    // the ID token the command sent: the account it acts for
	steppedUp  bool      // the command has had its one step-up
}

var _ backend = (*remoteBackend)(nil)

// settingError is an invalid or missing setting: the variable and the rule it
// breaks, never its value, which may hold a credential (07 §7.7).
func settingError(variable, rule string) error {
	return errs.E(errs.Invalid, "cli.settings", map[string]string{"variable": variable, "rule": rule}, nil)
}

// connect checks the settings of the remote mode and builds the client, once. It
// sends nothing. The checks run in this order, and the first failure is the one
// reported: COHIVELA_SERVER_URL (https, or http on a loopback IP literal, no user
// information, path, query or fragment), COHIVELA_TOKEN when it is set (it must
// parse as a chv_ token, and when it fails there is no fall back to a stored
// login), --workspace, and then the credential: without a token, COHIVELA_LOGIN_PORT
// and the stored login.
func (b *remoteBackend) connect(ctx context.Context) (*client.Client, error) {
	if b.api != nil {
		return b.api, nil
	}
	base, err := client.NormalizeServerURL(b.cfg.ServerURL)
	if err != nil { // its own error names a field, not our variable, and is dropped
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
	credential := b.cfg.Token
	if credential == "" {
		if credential, err = b.storedLogin(ctx, base); err != nil {
			return nil, err
		}
		b.credential = credential
	}
	return b.newClient(credential)
}

// storedLogin is the credential of a person: the ID token of the stored login for
// this server and for the issuer and client ID of the settings that are set (09
// §9.6, Stored login), renewed first when it is about to expire. A login that is
// missing, or is for another server, issuer or client ID, is not_logged_in and
// nothing is sent.
func (b *remoteBackend) storedLogin(ctx context.Context, base string) (string, error) {
	port, err := parseLoginPort(b.cfg.LoginPort)
	if err != nil {
		return "", err
	}
	store, err := b.env.open()
	if err != nil {
		return "", err
	}
	b.port = port
	// The key of the settings holds only what is set; the key of the login that
	// is used names all three, and it is what a step-up must find again.
	settings := login.Key{ServerURL: base, Issuer: b.cfg.OIDCIssuer, ClientID: b.cfg.OIDCClientID}
	credential, used, err := login.Credential(ctx, store, settings, b.env.session())
	if err != nil {
		return "", err
	}
	b.key = used
	return credential, nil
}

// newClient builds the client of this command for a credential and keeps it.
func (b *remoteBackend) newClient(credential string) (*client.Client, error) {
	api, err := client.New(client.Config{ServerURL: b.cfg.ServerURL, Workspace: b.workspace, Credential: credential})
	if err != nil {
		return nil, err // every setting was checked above, so this is not reachable
	}
	b.api = api
	return api, nil
}

// The server's refusal of a step-up operation to a person whose login is too old
// (09 §9.4, §9.3).
const ruleRecentLoginRequired = "recent_login_required"

// refusedAsTooOld reports whether err is the 401 with rule=recent_login_required
// that a person's login can answer, and has not answered yet in this command. An
// agent or service has no login: it never gets this answer, and the CLI would not
// act on it.
func (b *remoteBackend) refusedAsTooOld(err error) bool {
	if b.cfg.Token != "" || b.steppedUp {
		return false
	}
	se, ok := errors.AsType[*client.ServerError](err)
	return ok && se.Status == http.StatusUnauthorized && se.Body.Code == string(errs.Unauthenticated) &&
		se.Body.Details["rule"] == ruleRecentLoginRequired
}

// stepUp answers a refusal as too old (09 §9.6, Step-up in the CLI): when a person is
// at the terminal it names the command on stderr, logs the person in again with
// prompt=login and max_age=0, which stores the new login, and returns a client
// that carries the new ID token. Otherwise the command ends with the server's own
// refusal, which scripts and agents get at once. At most once per command, and
// nothing of it is printed on stdout.
func (b *remoteBackend) stepUp(ctx context.Context, refusal error) (*client.Client, error) {
	b.steppedUp = true
	if !b.env.interactive() {
		return nil, refusal
	}
	store, err := b.env.open() // the credential has opened it already
	if err != nil {
		return nil, err
	}
	b.env.stepUpNotice()
	token, err := login.StepUp(ctx, store, b.key, b.credential, b.port, login.StepUpDeps{
		Clock: b.env.clock(), Transport: b.env.deps.IssuerTransport, Prompt: b.env.stderr,
	})
	if err != nil {
		return nil, err
	}
	b.credential = token
	return b.newClient(token)
}

// call runs one request of the client once the settings hold, and returns its
// document with the server's bytes. The idempotency key of a write is asked for
// inside f, so after the settings have been checked and a failure there has
// reported no key.
//
// A person's request that is refused as too old is sent once more after a
// step-up, by the same f, so with the key the first request carried: the command
// made its key once, and nothing is written before the step-up check, so the
// effect is one.
func call[T any](ctx context.Context, b *remoteBackend, f func(*client.Client) (client.Document[T], error)) (document[T], error) {
	api, err := b.connect(ctx)
	if err != nil {
		return document[T]{}, err
	}
	d, err := f(api)
	if err != nil && b.refusedAsTooOld(err) {
		if api, err = b.stepUp(ctx, err); err != nil {
			return document[T]{}, err
		}
		d, err = f(api)
	}
	if err != nil {
		return document[T]{}, err
	}
	return document[T]{Doc: d.Doc, Raw: d.Raw}, nil
}

func (b *remoteBackend) whoami(ctx context.Context) (document[wire.Me], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Me], error) { return c.Me(ctx) })
}

func (b *remoteBackend) addPrincipal(ctx context.Context, key keyFunc, in wire.AddPrincipalRequest) (document[wire.PrincipalDoc], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.PrincipalDoc], error) {
		return c.AddPrincipal(ctx, key(), in)
	})
}

func (b *remoteBackend) listPrincipals(ctx context.Context) (document[wire.Principals], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Principals], error) { return c.ListPrincipals(ctx) })
}

func (b *remoteBackend) disablePrincipal(ctx context.Context, handle string, key keyFunc, in wire.DisablePrincipalRequest) (document[wire.PrincipalDoc], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.PrincipalDoc], error) {
		return c.DisablePrincipal(ctx, handle, key(), in)
	})
}

func (b *remoteBackend) linkIdentity(ctx context.Context, handle string, key keyFunc, in wire.LinkIdentityRequest) (document[wire.Identity], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Identity], error) {
		return c.LinkIdentity(ctx, handle, key(), in)
	})
}

func (b *remoteBackend) issueToken(ctx context.Context, key keyFunc, in wire.IssueTokenRequest) (document[wire.IssuedToken], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.IssuedToken], error) { return c.IssueToken(ctx, key(), in) })
}

func (b *remoteBackend) listTokens(ctx context.Context) (document[wire.Tokens], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Tokens], error) { return c.ListTokens(ctx) })
}

func (b *remoteBackend) revokeToken(ctx context.Context, id uuid.UUID) (document[wire.RevocationDoc], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.RevocationDoc], error) { return c.RevokeToken(ctx, id) })
}

func (b *remoteBackend) createTask(ctx context.Context, key keyFunc, in wire.CreateTaskRequest) (document[wire.Task], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Task], error) { return c.CreateTask(ctx, key(), in) })
}

func (b *remoteBackend) getTask(ctx context.Context, id uuid.UUID) (document[wire.Task], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Task], error) { return c.GetTask(ctx, id) })
}

func (b *remoteBackend) transitionTask(ctx context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (document[wire.Task], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Task], error) { return c.TransitionTask(ctx, id, in) })
}

func (b *remoteBackend) addTaskSubject(ctx context.Context, id uuid.UUID, key keyFunc, in wire.AddTaskSubjectRequest) (document[wire.Done], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Done], error) {
		return c.AddTaskSubject(ctx, id, key(), in)
	})
}

func (b *remoteBackend) getBrief(ctx context.Context, id uuid.UUID) (document[wire.Brief], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Brief], error) { return c.GetBrief(ctx, id) })
}

func (b *remoteBackend) proposeRevision(ctx context.Context, subject string, key keyFunc, in wire.ProposeRevisionRequest) (document[wire.Proposed], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Proposed], error) {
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
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Decision], error) {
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
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Decided], error) {
		return c.DecideRevision(ctx, subject, revisionNo, key(), in)
	})
}

func (b *remoteBackend) declareDependency(ctx context.Context, subject string, key keyFunc, in wire.DeclareDependencyRequest) (document[wire.Declared], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Declared], error) {
		return c.DeclareDependency(ctx, subject, key(), in)
	})
}

func (b *remoteBackend) recordVersion(ctx context.Context, dependencyKey string, key keyFunc, in wire.RecordVersionRequest) (document[wire.Version], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Version], error) {
		return c.RecordVersion(ctx, dependencyKey, key(), in)
	})
}

func (b *remoteBackend) recordValidation(ctx context.Context, subject string, key keyFunc, in wire.ValidateRequest) (document[wire.ValidationDoc], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.ValidationDoc], error) {
		return c.RecordValidation(ctx, subject, key(), in)
	})
}

func (b *remoteBackend) scanRevalidation(ctx context.Context) (document[wire.Scan], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Scan], error) { return c.ScanRevalidation(ctx) })
}

// listRevalidationItems sends no ?state for an empty state, which is every state, as
// in local mode: the client leaves it out (09 §9.4).
func (b *remoteBackend) listRevalidationItems(ctx context.Context, state string) (document[wire.Items], error) {
	return call(ctx, b, func(c *client.Client) (client.Document[wire.Items], error) {
		return c.ListRevalidationItems(ctx, state)
	})
}
