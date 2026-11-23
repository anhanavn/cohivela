package cli

import (
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/task"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

func workspaceCreate(c *cmd, args []string) error {
	f := newFlags("workspace create")
	name := f.String("name", "", "workspace name")
	first := f.String("first-human", "", "handle of the first human")
	display := f.String("first-human-name", "", "display name of the first human")
	issuer := f.String("first-human-issuer", "", "OIDC issuer of the first human; must equal "+config.EnvOIDCIssuer)
	subject := f.String("first-human-subject", "", "sub claim of the first human")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("workspace create", map[string]string{"name": *name, "first-human": *first}); err != nil {
		return err
	}
	if err := checkFirstHumanIdentity(c.cfg, *issuer, *subject); err != nil {
		return err
	}
	s, err := c.services()
	if err != nil {
		return err
	}
	r, err := s.Tenancy.CreateWorkspace(c.ctx, tenancy.CreateWorkspaceInput{Slug: pos[0], Name: *name, FirstHumanHandle: *first,
		FirstHumanDisplayName: *display, FirstHumanIssuer: *issuer, FirstHumanSubject: *subject})
	if err != nil {
		return err
	}
	return c.print(wire.NewWorkspaceCreated(r), func(w io.Writer) {
		fmt.Fprintf(w, "workspace %s created (id %s)\nfirst human %s (id %s)\n", escape(r.Workspace.Slug), r.Workspace.ID, escape(r.FirstHuman.Handle), r.FirstHuman.ID)
		if i := r.FirstHumanIdentity; i != nil {
			fmt.Fprintf(w, "%s linked to %s %s\n", escape(r.FirstHuman.Handle), escape(i.Issuer), escape(i.Subject))
		}
	})
}

// checkFirstHumanIdentity refuses, before any database work, an issuer given
// without a subject or the reverse, and an issuer other than the configured
// one: only that issuer's tokens are accepted by `serve`, so an identity of
// another would never log in (09 §9.3). Values are never echoed.
func checkFirstHumanIdentity(cfg config.Config, issuer, subject string) error {
	if (issuer == "") != (subject == "") {
		return usageError("workspace create needs --first-human-issuer and --first-human-subject together")
	}
	// An unset variable never equals a given issuer, so it is a mismatch too.
	if issuer != "" && issuer != cfg.OIDCIssuer {
		return errs.E(errs.Invalid, "cli.workspace", map[string]string{
			"flag": "--first-human-issuer", "variable": config.EnvOIDCIssuer, "rule": "issuer_mismatch"}, nil)
	}
	return nil
}

func principalAdd(c *cmd, args []string) error {
	f := newFlags("principal add")
	kind := f.String("kind", "", "human, agent or service")
	display := f.String("name", "", "display name")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("principal add", map[string]string{"kind": *kind}); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	key := c.key()
	p, err := s.Tenancy.AddPrincipal(c.ctx, actor, tenancy.AddPrincipalInput{Handle: pos[0], DisplayName: *display, Kind: tenancy.Kind(*kind), IdempotencyKey: key})
	if err != nil {
		return err
	}
	return c.print(wire.NewPrincipal(p, key), func(w io.Writer) { fmt.Fprintf(w, "principal %s (%s) added (id %s)\n", escape(p.Handle), p.Kind, p.ID) })
}

func principalList(c *cmd, args []string) error {
	if _, err := newFlags("principal list").parse(args, 0); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	ps, err := s.Tenancy.ListPrincipals(c.ctx, actor)
	if err != nil {
		return err
	}
	return c.print(wire.NewPrincipals(ps), func(w io.Writer) {
		for _, p := range ps {
			state := ""
			if p.DisabledAt != nil {
				state = " (disabled)"
			}
			fmt.Fprintf(w, "%s\t%s\t%s%s\n", escape(p.Handle), p.Kind, p.ID, state)
		}
	})
}

func parseID(op, field, s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, errs.InvalidField(op, field, "uuid")
	}
	return id, nil
}

func printTask(c *cmd, t task.Task, key string) error {
	return c.print(wire.NewTask(t, key), func(w io.Writer) {
		fmt.Fprintf(w, "task %s\n  title: %s\n  state: %s (revision %d; pass --expected-revision %d to move it)\n  kind: %s\n",
			t.ID, escape(t.Title), t.State, t.Revision, t.Revision, t.Kind)
	})
}

func taskCreate(c *cmd, args []string) error {
	f := newFlags("task create")
	title := f.String("title", "", "title")
	objective := f.String("objective", "", "objective")
	kind := f.String("kind", string(task.KindEngineering), "engineering, research, operations or other")
	owner := f.String("owner", "", "owner handle (a human)")
	assignee := f.String("assignee", "", "assignee handle")
	if _, err := f.parse(args, 0); err != nil {
		return err
	}
	if err := required("task create", map[string]string{"title": *title, "objective": *objective, "owner": *owner}); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	ownerID, err := c.principalID(s, actor, *owner)
	if err != nil {
		return err
	}
	in := task.CreateInput{Title: *title, Objective: *objective, Kind: task.Kind(*kind), OwnerID: ownerID}
	if *assignee != "" {
		id, err := c.principalID(s, actor, *assignee)
		if err != nil {
			return err
		}
		in.AssigneeID = &id
	}
	in.IdempotencyKey = c.key()
	t, err := s.Tasks.Create(c.ctx, actor, in)
	if err != nil {
		return err
	}
	return printTask(c, t, in.IdempotencyKey)
}

func taskShow(c *cmd, args []string) error {
	pos, err := newFlags("task show").parse(args, 1)
	if err != nil {
		return err
	}
	id, err := parseID("cli.task", "task_id", pos[0])
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	t, err := s.Tasks.Get(c.ctx, actor, id)
	if err != nil {
		return err
	}
	return printTask(c, t, "")
}

func taskMove(c *cmd, args []string) error {
	f := newFlags("task move")
	expected := f.String("expected-revision", "", "the revision task show printed")
	reason := f.String("reason", "", "reason (required for some moves)")
	pos, err := f.parse(args, 2)
	if err != nil {
		return err
	}
	if err := required("task move", map[string]string{"expected-revision": *expected}); err != nil {
		return err
	}
	id, err := parseID("cli.task", "task_id", pos[0])
	if err != nil {
		return err
	}
	rev, err := parseInt("cli.task", "expected_revision", *expected)
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	t, err := s.Tasks.Transition(c.ctx, actor, task.TransitionInput{TaskID: id, To: task.State(pos[1]), ExpectedRevision: int64(rev), Reason: *reason})
	if err != nil {
		return err
	}
	return printTask(c, t, "")
}

func taskSubjectAdd(c *cmd, args []string) error {
	pos, err := newFlags("task subject add").parse(args, 2)
	if err != nil {
		return err
	}
	id, err := parseID("cli.task", "task_id", pos[0])
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	key := c.key()
	if err := s.Tasks.AddSubject(c.ctx, actor, task.AddSubjectInput{TaskID: id, SubjectKey: pos[1], IdempotencyKey: key}); err != nil {
		return err
	}
	return c.print(wire.NewDone(key), func(w io.Writer) { fmt.Fprintf(w, "task %s depends on %s\n", id, escape(pos[1])) })
}
