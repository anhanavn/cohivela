package cli

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
	"github.com/anhanavn/cohivela/internal/validity"
)

// localBackend runs a command against the database through the services: the
// local mode. It is the only file of the command line that names a service type.
// It resolves --workspace and --as to an actor, and the handles of a request to
// principal IDs, the way the HTTP adapter does for a request, and builds the
// response document from the service's result. Raw stays empty.
//
// The services are opened on first use and closed by close.
type localBackend struct {
	cfg       config.Config
	workspace string // --workspace, or COHIVELA_WORKSPACE
	actor     string // --as, or COHIVELA_ACTOR; local trust only (07 §7.1)
	svc       *app.Services
}

var _ backend = (*localBackend)(nil)

// close releases the database pool, if the services were opened.
func (b *localBackend) close() {
	if b.svc != nil {
		b.svc.Close()
	}
}

func (b *localBackend) services(ctx context.Context) (*app.Services, error) {
	if b.svc == nil {
		s, err := app.New(ctx, b.cfg)
		if err != nil {
			return nil, err
		}
		b.svc = s
	}
	return b.svc, nil
}

// resolve checks --workspace and --as and resolves them to the actor of the
// command. Local trust only: who runs the CLI is not verified
// (architecture/07-cross-cutting.md §7.1).
func (b *localBackend) resolve(ctx context.Context) (*app.Services, tenancy.Actor, error) {
	if err := requireWorkspace(b.workspace); err != nil {
		return nil, tenancy.Actor{}, err
	}
	if b.actor == "" {
		return nil, tenancy.Actor{}, errs.E(errs.Invalid, "cli.actor", map[string]string{"flag": "--as", "variable": config.EnvActor, "rule": "required"}, nil)
	}
	s, err := b.services(ctx)
	if err != nil {
		return nil, tenancy.Actor{}, err
	}
	a, err := s.Tenancy.ResolveActor(ctx, b.workspace, b.actor)
	if err != nil {
		return nil, tenancy.Actor{}, err
	}
	return s, a, nil
}

// principalID resolves a handle given in a request to a principal ID (§6.1).
func (b *localBackend) principalID(ctx context.Context, s *app.Services, actor tenancy.Actor, handle string) (uuid.UUID, error) {
	p, err := s.Tenancy.PrincipalByHandle(ctx, actor, handle)
	if err != nil {
		return uuid.Nil, err
	}
	return p.ID, nil
}

// whoami has no local mode: it asks a server who the credential is. Local mode is
// chosen only while COHIVELA_SERVER_URL is unset, so the answer is that variable
// missing (09 §9.6); the second error is for a caller that built this backend with
// a server URL, which no command does.
func (b *localBackend) whoami(context.Context) (document[wire.Me], error) {
	if err := b.cfg.RequireServerURL(); err != nil {
		return document[wire.Me]{}, err
	}
	return document[wire.Me]{}, errs.E(errs.Unavailable, "cli.whoami", map[string]string{"rule": "no_local_mode"}, nil)
}

// missingField is the error of a request document that lacks a field that a pointer
// makes optional to the type. The commands always set them; a caller that does not
// gets this and not a panic.
func missingField(op, field string) error { return errs.InvalidField(op, field, "required") }

// workspaceSpec is what `workspace create` asks for. The command has no remote
// mode, so it has no request document.
type workspaceSpec struct {
	slug, name                          string
	firstHuman, firstHumanName          string
	firstHumanIssuer, firstHumanSubject string
}

// createWorkspace is `workspace create`: it opens the services, which need only the
// database URL, and takes no actor, since no principal exists yet.
func (b *localBackend) createWorkspace(ctx context.Context, w workspaceSpec) (wire.WorkspaceCreated, error) {
	s, err := b.services(ctx)
	if err != nil {
		return wire.WorkspaceCreated{}, err
	}
	r, err := s.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{Slug: w.slug, Name: w.name, FirstHumanHandle: w.firstHuman,
		FirstHumanDisplayName: w.firstHumanName, FirstHumanIssuer: w.firstHumanIssuer, FirstHumanSubject: w.firstHumanSubject})
	if err != nil {
		return wire.WorkspaceCreated{}, err
	}
	return wire.NewWorkspaceCreated(r), nil
}

func (b *localBackend) addPrincipal(ctx context.Context, key keyFunc, in wire.AddPrincipalRequest) (document[wire.PrincipalDoc], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.PrincipalDoc]{}, err
	}
	k := key()
	p, err := s.Tenancy.AddPrincipal(ctx, actor, tenancy.AddPrincipalInput{Handle: in.Handle, DisplayName: in.DisplayName, Kind: tenancy.Kind(in.Kind), IdempotencyKey: k})
	if err != nil {
		return document[wire.PrincipalDoc]{}, err
	}
	return document[wire.PrincipalDoc]{Doc: wire.NewPrincipal(p, k)}, nil
}

func (b *localBackend) listPrincipals(ctx context.Context) (document[wire.Principals], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Principals]{}, err
	}
	ps, err := s.Tenancy.ListPrincipals(ctx, actor)
	if err != nil {
		return document[wire.Principals]{}, err
	}
	return document[wire.Principals]{Doc: wire.NewPrincipals(ps)}, nil
}

func (b *localBackend) disablePrincipal(ctx context.Context, handle string, key keyFunc, in wire.DisablePrincipalRequest) (document[wire.PrincipalDoc], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.PrincipalDoc]{}, err
	}
	id, err := b.principalID(ctx, s, actor, handle)
	if err != nil {
		return document[wire.PrincipalDoc]{}, err
	}
	k := key()
	p, err := s.Tenancy.DisablePrincipal(ctx, actor, tenancy.DisablePrincipalInput{PrincipalID: id, Reason: in.Reason, IdempotencyKey: k})
	if err != nil {
		return document[wire.PrincipalDoc]{}, err
	}
	return document[wire.PrincipalDoc]{Doc: wire.NewPrincipal(p, k)}, nil
}

func (b *localBackend) linkIdentity(ctx context.Context, handle string, key keyFunc, in wire.LinkIdentityRequest) (document[wire.Identity], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Identity]{}, err
	}
	id, err := b.principalID(ctx, s, actor, handle)
	if err != nil {
		return document[wire.Identity]{}, err
	}
	k := key()
	i, err := s.Tenancy.LinkIdentity(ctx, actor, tenancy.LinkIdentityInput{PrincipalID: id, Issuer: in.Issuer, Subject: in.Subject, IdempotencyKey: k})
	if err != nil {
		return document[wire.Identity]{}, err
	}
	return document[wire.Identity]{Doc: wire.NewIdentity(i, k)}, nil
}

func (b *localBackend) issueToken(ctx context.Context, key keyFunc, in wire.IssueTokenRequest) (document[wire.IssuedToken], error) {
	tin := tenancy.IssueTokenInput{Label: in.Label}
	if in.ExpiresIn != nil {
		d, err := wire.ParseLifetime("cli.token", *in.ExpiresIn)
		if err != nil {
			return document[wire.IssuedToken]{}, err
		}
		tin.ExpiresIn = d
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.IssuedToken]{}, err
	}
	if tin.PrincipalID, err = b.principalID(ctx, s, actor, in.Holder); err != nil {
		return document[wire.IssuedToken]{}, err
	}
	tin.IdempotencyKey = key()
	t, err := s.Tenancy.IssueToken(ctx, actor, tin)
	if err != nil {
		return document[wire.IssuedToken]{}, err
	}
	return document[wire.IssuedToken]{Doc: wire.NewIssuedToken(t, tin.IdempotencyKey)}, nil
}

func (b *localBackend) listTokens(ctx context.Context) (document[wire.Tokens], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Tokens]{}, err
	}
	ts, err := s.Tenancy.ListTokens(ctx, actor)
	if err != nil {
		return document[wire.Tokens]{}, err
	}
	return document[wire.Tokens]{Doc: wire.NewTokens(ts)}, nil
}

func (b *localBackend) revokeToken(ctx context.Context, id uuid.UUID) (document[wire.RevocationDoc], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.RevocationDoc]{}, err
	}
	r, err := s.Tenancy.RevokeToken(ctx, actor, id)
	if err != nil {
		return document[wire.RevocationDoc]{}, err
	}
	return document[wire.RevocationDoc]{Doc: wire.NewRevocation(r)}, nil
}

func (b *localBackend) createTask(ctx context.Context, key keyFunc, in wire.CreateTaskRequest) (document[wire.Task], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Task]{}, err
	}
	ownerID, err := b.principalID(ctx, s, actor, in.Owner)
	if err != nil {
		return document[wire.Task]{}, err
	}
	// A kind that is absent is the default; one that is given is the service's to check.
	tin := task.CreateInput{Title: in.Title, Objective: in.Objective, Kind: task.KindEngineering, OwnerID: ownerID}
	if in.Kind != nil {
		tin.Kind = task.Kind(*in.Kind)
	}
	if in.Assignee != "" {
		id, err := b.principalID(ctx, s, actor, in.Assignee)
		if err != nil {
			return document[wire.Task]{}, err
		}
		tin.AssigneeID = &id
	}
	tin.IdempotencyKey = key()
	t, err := s.Tasks.Create(ctx, actor, tin)
	if err != nil {
		return document[wire.Task]{}, err
	}
	return document[wire.Task]{Doc: wire.NewTask(t, tin.IdempotencyKey)}, nil
}

func (b *localBackend) getTask(ctx context.Context, id uuid.UUID) (document[wire.Task], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Task]{}, err
	}
	t, err := s.Tasks.Get(ctx, actor, id)
	if err != nil {
		return document[wire.Task]{}, err
	}
	return document[wire.Task]{Doc: wire.NewTask(t, "")}, nil
}

func (b *localBackend) transitionTask(ctx context.Context, id uuid.UUID, in wire.TransitionTaskRequest) (document[wire.Task], error) {
	if in.ExpectedRevision == nil {
		return document[wire.Task]{}, missingField("cli.task", "expected_revision")
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Task]{}, err
	}
	t, err := s.Tasks.Transition(ctx, actor, task.TransitionInput{TaskID: id, To: task.State(in.State), ExpectedRevision: *in.ExpectedRevision, Reason: in.Reason})
	if err != nil {
		return document[wire.Task]{}, err
	}
	return document[wire.Task]{Doc: wire.NewTask(t, "")}, nil
}

func (b *localBackend) addTaskSubject(ctx context.Context, id uuid.UUID, key keyFunc, in wire.AddTaskSubjectRequest) (document[wire.Done], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Done]{}, err
	}
	k := key()
	if err := s.Tasks.AddSubject(ctx, actor, task.AddSubjectInput{TaskID: id, SubjectKey: in.SubjectKey, IdempotencyKey: k}); err != nil {
		return document[wire.Done]{}, err
	}
	return document[wire.Done]{Doc: wire.NewDone(k)}, nil
}

func (b *localBackend) getBrief(ctx context.Context, id uuid.UUID) (document[wire.Brief], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Brief]{}, err
	}
	br, err := s.Briefs.Get(ctx, actor, id)
	if err != nil {
		return document[wire.Brief]{}, err
	}
	return document[wire.Brief]{Doc: wire.NewBrief(br)}, nil
}

func (b *localBackend) proposeRevision(ctx context.Context, subject string, key keyFunc, in wire.ProposeRevisionRequest) (document[wire.Proposed], error) {
	const op = "cli.decision"
	if in.ExpectedLatestRevision == nil {
		return document[wire.Proposed]{}, missingField(op, "expected_latest_revision")
	}
	if in.Chosen == nil {
		return document[wire.Proposed]{}, missingField(op, "chosen")
	}
	pin := decision.ProposeInput{SubjectKey: subject, Title: in.Title, Context: in.Context, Reconsiders: in.Reconsiders, WhatChanged: in.WhatChanged,
		ExpectedLatestRevision: *in.ExpectedLatestRevision,
		Chosen:                 decision.Option{Key: decision.OptionKey(in.Chosen.Key), Summary: in.Chosen.Summary, Rationale: in.Chosen.Rationale}}
	for _, a := range in.Alternatives {
		pin.Alternatives = append(pin.Alternatives, decision.Alternative{Key: decision.OptionKey(a.Key), Summary: a.Summary, RejectionReason: a.RejectionReason})
	}
	for _, r := range in.References {
		pin.References = append(pin.References, decision.Reference{Label: r.Label, URL: r.URL})
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Proposed]{}, err
	}
	if in.Owner != "" {
		id, err := b.principalID(ctx, s, actor, in.Owner)
		if err != nil {
			return document[wire.Proposed]{}, err
		}
		pin.OwnerID = &id
	}
	pin.IdempotencyKey = key()
	r, err := s.Decisions.Propose(ctx, actor, pin)
	if err != nil {
		return document[wire.Proposed]{}, err
	}
	return document[wire.Proposed]{Doc: wire.NewProposed(r, pin.IdempotencyKey)}, nil
}

func (b *localBackend) showDecision(ctx context.Context, subject string, revisionNo int) (document[wire.Decision], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Decision]{}, err
	}
	v, err := s.Decisions.Show(ctx, actor, subject)
	if err != nil {
		return document[wire.Decision]{}, err
	}
	doc := wire.NewDecision(v) // built from the whole history, so earlier reasons resolve
	if revisionNo != 0 {
		// The same choice of one revision as the HTTP API's ?revision_no=n.
		if doc, err = wire.OnlyRevision("cli.decision", doc, revisionNo); err != nil {
			return document[wire.Decision]{}, err
		}
	}
	return document[wire.Decision]{Doc: doc}, nil
}

func (b *localBackend) decideRevision(ctx context.Context, subject string, revisionNo int, key keyFunc, in wire.DecideRevisionRequest) (document[wire.Decided], error) {
	hash, err := wire.ParseHash("cli.decision", "content_hash", in.ContentHash)
	if err != nil {
		return document[wire.Decided]{}, err
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Decided]{}, err
	}
	din := decision.DecideInput{SubjectKey: subject, RevisionNo: revisionNo, ContentHash: hash, Outcome: decision.Outcome(in.Outcome), Reason: in.Reason}
	din.IdempotencyKey = key()
	r, err := s.Decisions.Decide(ctx, actor, din)
	if err != nil {
		return document[wire.Decided]{}, err
	}
	return document[wire.Decided]{Doc: wire.NewDecided(r, din.IdempotencyKey)}, nil
}

func (b *localBackend) declareDependency(ctx context.Context, subject string, key keyFunc, in wire.DeclareDependencyRequest) (document[wire.Declared], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Declared]{}, err
	}
	k := key()
	d, err := s.Validity.Declare(ctx, actor, validity.DeclareInput{SubjectKey: subject, DependencyKey: in.DependencyKey, IdempotencyKey: k})
	if err != nil {
		return document[wire.Declared]{}, err
	}
	return document[wire.Declared]{Doc: wire.NewDeclared(d, k)}, nil
}

func (b *localBackend) recordVersion(ctx context.Context, dependencyKey string, key keyFunc, in wire.RecordVersionRequest) (document[wire.Version], error) {
	const op = "cli.dependency"
	hash, err := wire.ParseHash(op, "content_hash", in.ContentHash)
	if err != nil {
		return document[wire.Version]{}, err
	}
	rin := validity.RecordInput{DependencyKey: dependencyKey, Label: in.Label, ContentHash: hash, Source: validity.Source(in.Source)}
	// A time that is absent stays nil, and the service takes it from its clock.
	if in.ObservedAt != nil {
		t, err := time.Parse(time.RFC3339Nano, *in.ObservedAt)
		if err != nil {
			return document[wire.Version]{}, errs.InvalidField(op, "observed_at", "rfc3339")
		}
		rin.ObservedAt = &t
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Version]{}, err
	}
	rin.IdempotencyKey = key()
	v, err := s.Validity.RecordVersion(ctx, actor, rin)
	if err != nil {
		return document[wire.Version]{}, err
	}
	return document[wire.Version]{Doc: wire.NewVersion(v, rin.IdempotencyKey)}, nil
}

func (b *localBackend) recordValidation(ctx context.Context, subject string, key keyFunc, in wire.ValidateRequest) (document[wire.ValidationDoc], error) {
	const op = "cli.validation"
	if in.RevisionNo == nil {
		return document[wire.ValidationDoc]{}, missingField(op, "revision_no")
	}
	hash, err := wire.ParseHash(op, "content_hash", in.ContentHash)
	if err != nil {
		return document[wire.ValidationDoc]{}, err
	}
	vin := validity.ValidateInput{SubjectKey: subject, RevisionNo: *in.RevisionNo, ContentHash: hash, Result: validity.Result(in.Result), Rationale: in.Rationale}
	for _, c := range in.Checks {
		if c.Seq == nil {
			return document[wire.ValidationDoc]{}, missingField(op, "checks.seq")
		}
		vin.Checked = append(vin.Checked, validity.CheckedVersion{DependencyKey: c.DependencyKey, Seq: *c.Seq})
	}
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.ValidationDoc]{}, err
	}
	vin.IdempotencyKey = key()
	v, err := s.Validity.Validate(ctx, actor, vin)
	if err != nil {
		return document[wire.ValidationDoc]{}, err
	}
	return document[wire.ValidationDoc]{Doc: wire.NewValidation(v, vin.IdempotencyKey)}, nil
}

func (b *localBackend) scanRevalidation(ctx context.Context) (document[wire.Scan], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Scan]{}, err
	}
	r, err := s.Validity.Scan(ctx, actor)
	if err != nil {
		return document[wire.Scan]{}, err
	}
	return document[wire.Scan]{Doc: wire.NewScan(r)}, nil
}

func (b *localBackend) listRevalidationItems(ctx context.Context, state string) (document[wire.Items], error) {
	s, actor, err := b.resolve(ctx)
	if err != nil {
		return document[wire.Items]{}, err
	}
	items, err := s.Validity.ListItems(ctx, actor, validity.ItemFilter{State: validity.ItemState(state)})
	if err != nil {
		return document[wire.Items]{}, err
	}
	return document[wire.Items]{Doc: wire.NewItems(items)}, nil
}
