package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// One method per route of 09 §9.4, in the order of its table. A method takes the
// arguments of the path, then the Idempotency-Key when the route takes one, then
// the request document. The names of the arguments are the response fields §9.4
// gives the path parameters, which are also the field of an error the client finds
// before it sends: subject_key, dependency_key and handle. The ID of a task or a
// token is a uuid.UUID, which is written in the one canonical form the server
// accepts. A key is what the caller chose or the CLI generated; the client never
// makes one.

// Me is GET /me: the authenticated principal of the workspace.
func (c *Client) Me(ctx context.Context) (Document[wire.Me], error) {
	return send[wire.Me](ctx, c, call{op: "client.Me", method: http.MethodGet,
		path: []segment{lit("me")}, schema: "cohivela.me.v1"})
}

// ListPrincipals is GET /principals.
func (c *Client) ListPrincipals(ctx context.Context) (Document[wire.Principals], error) {
	return send[wire.Principals](ctx, c, call{op: "client.ListPrincipals", method: http.MethodGet,
		path: []segment{lit("principals")}, schema: "cohivela.principals.v1"})
}

// AddPrincipal is POST /principals.
func (c *Client) AddPrincipal(ctx context.Context, key string, in wire.AddPrincipalRequest) (Document[wire.PrincipalDoc], error) {
	return send[wire.PrincipalDoc](ctx, c, call{op: "client.AddPrincipal", method: http.MethodPost,
		path: []segment{lit("principals")}, keyed: true, key: key, body: in, schema: "cohivela.principal.v1"})
}

// DisablePrincipal is POST /principals/{handle}/disable.
func (c *Client) DisablePrincipal(ctx context.Context, handle, key string, in wire.DisablePrincipalRequest) (Document[wire.PrincipalDoc], error) {
	return send[wire.PrincipalDoc](ctx, c, call{op: "client.DisablePrincipal", method: http.MethodPost,
		path:  []segment{lit("principals"), arg("handle", handle), lit("disable")},
		keyed: true, key: key, body: in, schema: "cohivela.principal.v1"})
}

// LinkIdentity is POST /principals/{handle}/identities.
func (c *Client) LinkIdentity(ctx context.Context, handle, key string, in wire.LinkIdentityRequest) (Document[wire.Identity], error) {
	return send[wire.Identity](ctx, c, call{op: "client.LinkIdentity", method: http.MethodPost,
		path:  []segment{lit("principals"), arg("handle", handle), lit("identities")},
		keyed: true, key: key, body: in, schema: "cohivela.identity.v1"})
}

// ListTokens is GET /tokens. The answer never holds a secret.
func (c *Client) ListTokens(ctx context.Context) (Document[wire.Tokens], error) {
	return send[wire.Tokens](ctx, c, call{op: "client.ListTokens", method: http.MethodGet,
		path: []segment{lit("tokens")}, schema: "cohivela.tokens.v1"})
}

// IssueToken is POST /tokens. The secret is in the answer the first time only.
func (c *Client) IssueToken(ctx context.Context, key string, in wire.IssueTokenRequest) (Document[wire.IssuedToken], error) {
	return send[wire.IssuedToken](ctx, c, call{op: "client.IssueToken", method: http.MethodPost,
		path: []segment{lit("tokens")}, keyed: true, key: key, body: in, schema: "cohivela.token.v1"})
}

// RevokeToken is POST /tokens/{id}/revoke. It takes no key and no document: it is
// naturally idempotent.
func (c *Client) RevokeToken(ctx context.Context, id uuid.UUID) (Document[wire.RevocationDoc], error) {
	return send[wire.RevocationDoc](ctx, c, call{op: "client.RevokeToken", method: http.MethodPost,
		path: []segment{lit("tokens"), lit(id.String()), lit("revoke")}, schema: "cohivela.token.revocation.v1"})
}

// CreateTask is POST /tasks.
func (c *Client) CreateTask(ctx context.Context, key string, in wire.CreateTaskRequest) (Document[wire.Task], error) {
	return send[wire.Task](ctx, c, call{op: "client.CreateTask", method: http.MethodPost,
		path: []segment{lit("tasks")}, keyed: true, key: key, body: in, schema: "cohivela.task.v1"})
}

// GetTask is GET /tasks/{id}.
func (c *Client) GetTask(ctx context.Context, id uuid.UUID) (Document[wire.Task], error) {
	return send[wire.Task](ctx, c, call{op: "client.GetTask", method: http.MethodGet,
		path: []segment{lit("tasks"), lit(id.String())}, schema: "cohivela.task.v1"})
}

// TransitionTask is POST /tasks/{id}/transitions. It takes no key: the expected
// revision in the document guards it.
func (c *Client) TransitionTask(ctx context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (Document[wire.Task], error) {
	return send[wire.Task](ctx, c, call{op: "client.TransitionTask", method: http.MethodPost,
		path: []segment{lit("tasks"), lit(id.String()), lit("transitions")}, body: in, schema: "cohivela.task.v1"})
}

// AddTaskSubject is POST /tasks/{id}/subjects.
func (c *Client) AddTaskSubject(ctx context.Context, id uuid.UUID, key string, in wire.AddTaskSubjectRequest) (Document[wire.Done], error) {
	return send[wire.Done](ctx, c, call{op: "client.AddTaskSubject", method: http.MethodPost,
		path:  []segment{lit("tasks"), lit(id.String()), lit("subjects")},
		keyed: true, key: key, body: in, schema: "cohivela.done.v1"})
}

// GetBrief is GET /tasks/{id}/brief.
func (c *Client) GetBrief(ctx context.Context, id uuid.UUID) (Document[wire.Brief], error) {
	return send[wire.Brief](ctx, c, call{op: "client.GetBrief", method: http.MethodGet,
		path: []segment{lit("tasks"), lit(id.String()), lit("brief")}, schema: "cohivela.brief.v1"})
}

// ProposeRevision is POST /decisions/{subject}/revisions.
func (c *Client) ProposeRevision(ctx context.Context, subject, key string, in wire.ProposeRevisionRequest) (Document[wire.Proposed], error) {
	return send[wire.Proposed](ctx, c, call{op: "client.ProposeRevision", method: http.MethodPost,
		path:  []segment{lit("decisions"), arg("subject_key", subject), lit("revisions")},
		keyed: true, key: key, body: in, schema: "cohivela.decision.proposed.v1"})
}

// ShowDecision is GET /decisions/{subject}. A revisionNo of 0 reads the whole
// record. Any other value is sent as given in ?revision_no, and the server judges
// it: the CLI sends only 1 to 2,147,483,647 and reads the whole record for the
// rest (09 §9.6).
func (c *Client) ShowDecision(ctx context.Context, subject string, revisionNo int) (Document[wire.Decision], error) {
	var query url.Values
	if revisionNo != 0 {
		query = url.Values{"revision_no": {strconv.Itoa(revisionNo)}}
	}
	return send[wire.Decision](ctx, c, call{op: "client.ShowDecision", method: http.MethodGet,
		path:  []segment{lit("decisions"), arg("subject_key", subject)},
		query: query, schema: "cohivela.decision.v1"})
}

// DecideRevision is POST /decisions/{subject}/revisions/{n}/decision. The number
// is written as it is, so a negative one reaches the server, which refuses it
// (rule integer, 09 §9.6).
func (c *Client) DecideRevision(ctx context.Context, subject string, revisionNo int, key string, in wire.DecideRevisionRequest) (Document[wire.Decided], error) {
	return send[wire.Decided](ctx, c, call{op: "client.DecideRevision", method: http.MethodPost,
		path:  []segment{lit("decisions"), arg("subject_key", subject), lit("revisions"), lit(strconv.Itoa(revisionNo)), lit("decision")},
		keyed: true, key: key, body: in, schema: "cohivela.decision.decided.v1"})
}

// DeclareDependency is POST /decisions/{subject}/dependencies.
func (c *Client) DeclareDependency(ctx context.Context, subject, key string, in wire.DeclareDependencyRequest) (Document[wire.Declared], error) {
	return send[wire.Declared](ctx, c, call{op: "client.DeclareDependency", method: http.MethodPost,
		path:  []segment{lit("decisions"), arg("subject_key", subject), lit("dependencies")},
		keyed: true, key: key, body: in, schema: "cohivela.dependency.declared.v1"})
}

// RecordVersion is POST /dependencies/{key}/versions; dependencyKey is the key of
// the dependency and key the idempotency key.
func (c *Client) RecordVersion(ctx context.Context, dependencyKey, key string, in wire.RecordVersionRequest) (Document[wire.Version], error) {
	return send[wire.Version](ctx, c, call{op: "client.RecordVersion", method: http.MethodPost,
		path:  []segment{lit("dependencies"), arg("dependency_key", dependencyKey), lit("versions")},
		keyed: true, key: key, body: in, schema: "cohivela.dependency.version.v1"})
}

// RecordValidation is POST /decisions/{subject}/validations.
func (c *Client) RecordValidation(ctx context.Context, subject, key string, in wire.ValidateRequest) (Document[wire.ValidationDoc], error) {
	return send[wire.ValidationDoc](ctx, c, call{op: "client.RecordValidation", method: http.MethodPost,
		path:  []segment{lit("decisions"), arg("subject_key", subject), lit("validations")},
		keyed: true, key: key, body: in, schema: "cohivela.validation.v1"})
}

// ScanRevalidation is POST /revalidation/scan. It takes no key and no document: it
// is naturally idempotent.
func (c *Client) ScanRevalidation(ctx context.Context) (Document[wire.Scan], error) {
	return send[wire.Scan](ctx, c, call{op: "client.ScanRevalidation", method: http.MethodPost,
		path: []segment{lit("revalidation"), lit("scan")}, schema: "cohivela.revalidation.scan.v1"})
}

// ListRevalidationItems is GET /revalidation/items. An empty state sends no
// ?state, which is every state; the server refuses an empty one (09 §9.4).
func (c *Client) ListRevalidationItems(ctx context.Context, state string) (Document[wire.Items], error) {
	const op = "client.ListRevalidationItems"
	var query url.Values
	if state != "" {
		if !utf8.ValidString(state) {
			return Document[wire.Items]{}, errs.InvalidField(op, "state", ruleUTF8)
		}
		query = url.Values{"state": {state}}
	}
	return send[wire.Items](ctx, c, call{op: op, method: http.MethodGet,
		path: []segment{lit("revalidation"), lit("items")}, query: query, schema: "cohivela.revalidation.items.v1"})
}
