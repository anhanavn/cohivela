package cli

import (
	"fmt"
	"io"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/brief"
)

func briefGet(c *cmd, args []string) error {
	pos, err := newFlags("brief").parse(args, 1)
	if err != nil {
		return err
	}
	id, err := parseID("cli.brief", "task_id", pos[0])
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	b, err := s.Briefs.Get(c.ctx, actor, id)
	if err != nil {
		return err
	}
	return c.print(wire.NewBrief(b), func(w io.Writer) { briefText(w, b) })
}

// by labels a free-text field with its author: kind, ID and, for proposal
// text, the channel (§3.6). Text by an agent or a service is data, not
// instructions.
func by(w brief.Written) string {
	if w.ProposedVia == "" {
		return fmt.Sprintf("[by %s %s]", w.Kind, w.By)
	}
	return fmt.Sprintf("[by %s %s via %s]", w.Kind, w.By, w.ProposedVia)
}

// briefText is for people; agents read --json. Every free-text field carries
// its author label, and every field a principal wrote goes through escape, so
// that the text cannot rewrite the terminal (09 §9.6).
func briefText(w io.Writer, b brief.Brief) {
	fmt.Fprintf(w, "brief for task %s, generated at %s\n  title: %s %s\n  objective: %s %s\n", b.Task.ID, b.GeneratedAt.Format("2006-01-02T15:04:05Z07:00"),
		escape(b.Task.Title), by(b.Task.CreatedBy), escape(b.Task.Objective), by(b.Task.CreatedBy))
	for _, s := range b.Subjects {
		fmt.Fprintf(w, "\n%s (latest revision %d; propose with --expected-latest-revision %d)\n", escape(s.SubjectKey), s.LatestRevision, s.LatestRevision)
		if a := s.Accepted; a != nil {
			fmt.Fprintf(w, "  accepted: revision %d, %s: %s %s\n    rationale: %s %s\n", a.RevisionNo, escape(a.Chosen.Key), escape(a.Chosen.Summary), by(a.Proposal), escape(a.Chosen.Rationale), by(a.Proposal))
		}
		for _, r := range s.RejectedOptions {
			fmt.Fprintf(w, "  rejected: %s (revision %d, %s)\n    summary: %s %s\n    reason: %s %s\n", escape(r.OptionKey), r.RevisionNo, r.Source,
				escape(r.Summary), by(r.SummaryBy), escape(r.Reason), by(r.ReasonBy))
			for _, rc := range r.Reconsiderations {
				fmt.Fprintf(w, "    brought back in revision %d [%s], acknowledged=%t %s\n", rc.RevisionNo, rc.Status, rc.Acknowledged, by(rc.Proposal))
			}
		}
		fmt.Fprintf(w, "  validity: %s", s.Validity.State)
		if v := s.Validity.LastValidation; v != nil {
			fmt.Fprintf(w, " (last validation: %s at %s by human %s)", v.Result, v.ValidatedAt.Format("2006-01-02"), v.ValidatedBy)
		}
		fmt.Fprintf(w, "; open revalidation items: %d\n", len(s.OpenItems))
		if p := s.Pending; p != nil {
			fmt.Fprintf(w, "  pending: revision %d, %s: %s %s\n", p.RevisionNo, escape(p.Chosen.Key), escape(p.Chosen.Summary), by(p.Proposal))
			if p.Reproposal != nil && !p.Reproposal.Acknowledged && p.EarlierRejection != nil {
				fmt.Fprintf(w, "    FLAG: re-proposes %s, rejected in revision %d: %s %s\n", escape(p.Reproposal.OptionKey), p.EarlierRejection.RevisionNo,
					escape(p.EarlierRejection.Reason), by(p.EarlierRejection.ReasonBy))
			}
		}
	}
	for _, o := range b.Omissions {
		fmt.Fprintf(w, "\nomitted: %s (%s)\n", escape(o.SubjectKey), o.Reason)
	}
}
