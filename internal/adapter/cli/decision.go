package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/decision"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// parseOption reads --choose key:summary.
func parseOption(v string) (decision.Option, error) {
	key, summary, ok := strings.Cut(v, ":")
	if !ok {
		return decision.Option{}, errs.InvalidField("cli.decision", "choose", "key_colon_summary")
	}
	return decision.Option{Key: decision.OptionKey(key), Summary: summary}, nil
}

// parseAlternative reads --alt key:summary:reason; the summary cannot contain ':'.
func parseAlternative(v string) (decision.Alternative, error) {
	parts := strings.SplitN(v, ":", 3)
	if len(parts) != 3 {
		return decision.Alternative{}, errs.InvalidField("cli.decision", "alt", "key_colon_summary_colon_reason")
	}
	return decision.Alternative{Key: decision.OptionKey(parts[0]), Summary: parts[1], RejectionReason: parts[2]}, nil
}

// parseReference reads --ref label=url.
func parseReference(v string) (decision.Reference, error) {
	label, url, ok := strings.Cut(v, "=")
	if !ok {
		return decision.Reference{}, errs.InvalidField("cli.decision", "ref", "label_equals_url")
	}
	return decision.Reference{Label: label, URL: url}, nil
}

func decisionPropose(c *cmd, args []string) error {
	f := newFlags("decision propose")
	title := f.String("title", "", "title")
	context := f.String("context", "", "the question and its constraints")
	choose := f.String("choose", "", "chosen option as key:summary")
	rationale := f.String("rationale", "", "why the chosen option")
	expected := f.String("expected-latest-revision", "", "latest revision you read (0 for a new subject)")
	owner := f.String("owner", "", "owner handle, for the first proposal")
	reconsider := f.Bool("reconsider", false, "the chosen option was rejected before and is brought back deliberately")
	whatChanged := f.String("what-changed", "", "what changed since the rejection (with --reconsider)")
	var alts, refs multi
	f.Var(&alts, "alt", "rejected alternative as key:summary:reason (repeatable)")
	f.Var(&refs, "ref", "reference as label=url (repeatable; never fetched)")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("decision propose", map[string]string{"title": *title, "context": *context, "choose": *choose,
		"rationale": *rationale, "expected-latest-revision": *expected}); err != nil {
		return err
	}
	in := decision.ProposeInput{SubjectKey: pos[0], Title: *title, Context: *context, Reconsiders: *reconsider, WhatChanged: *whatChanged}
	if in.ExpectedLatestRevision, err = parseInt("cli.decision", "expected_latest_revision", *expected); err != nil {
		return err
	}
	if in.Chosen, err = parseOption(*choose); err != nil {
		return err
	}
	in.Chosen.Rationale = *rationale
	for _, a := range alts {
		alt, err := parseAlternative(a)
		if err != nil {
			return err
		}
		in.Alternatives = append(in.Alternatives, alt)
	}
	for _, r := range refs {
		ref, err := parseReference(r)
		if err != nil {
			return err
		}
		in.References = append(in.References, ref)
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	if *owner != "" {
		id, err := c.principalID(s, actor, *owner)
		if err != nil {
			return err
		}
		in.OwnerID = &id
	}
	in.IdempotencyKey = c.key()
	r, err := s.Decisions.Propose(c.ctx, actor, in)
	if err != nil {
		return err
	}
	return c.print(wire.NewProposed(r, in.IdempotencyKey), func(w io.Writer) {
		fmt.Fprintf(w, "revision %d of %s proposed\n  content hash: %s\n", r.RevisionNo, escape(in.SubjectKey), wire.Hex(r.ContentHash))
		if m := r.Reproposal; m != nil {
			if m.Acknowledged {
				fmt.Fprintf(w, "  reconsideration of %s, rejected in revision %d\n", escape(m.OptionKey), m.MatchedRevisionNo)
			} else {
				fmt.Fprintf(w, "  FLAG: %s was rejected in revision %d and this proposal does not acknowledge it (see decision show)\n", escape(m.OptionKey), m.MatchedRevisionNo)
			}
		}
	})
}

func decisionShow(c *cmd, args []string) error {
	f := newFlags("decision show")
	only := f.Int("revision", 0, "show only this revision")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	v, err := s.Decisions.Show(c.ctx, actor, pos[0])
	if err != nil {
		return err
	}
	if *only != 0 {
		// The same choice of one revision as the HTTP API's ?revision_no=n; the
		// document is built from the whole history, so earlier reasons resolve.
		doc, err := wire.OnlyRevision("cli.decision", wire.NewDecision(v), *only)
		if err != nil {
			return err
		}
		return c.print(doc, func(w io.Writer) { showText(w, v, *only) })
	}
	return c.print(wire.NewDecision(v), func(w io.Writer) { showText(w, v, 0) })
}

// showText prints the record and its revisions, or only revision only when it is
// not 0 (a revision that OnlyRevision found). Every field a principal wrote goes
// through escape (09 §9.6).
func showText(w io.Writer, v decision.View, only int) {
	accepted := "none"
	if v.Record.AcceptedRevisionNo != nil {
		accepted = fmt.Sprint(*v.Record.AcceptedRevisionNo)
	}
	fmt.Fprintf(w, "%s: latest revision %d, accepted %s\n", escape(v.Record.SubjectKey), v.Record.LatestRevisionNo, accepted)
	for _, r := range v.Revisions {
		if only != 0 && r.RevisionNo != only {
			continue
		}
		fmt.Fprintf(w, "\nrevision %d [%s] proposed via %s\n  title: %s\n  chosen: %s — %s\n  hash: %s\n",
			r.RevisionNo, r.Status, r.ProposedVia, escape(r.Title), escape(r.Chosen.Key), escape(r.Chosen.Summary), wire.Hex(r.ContentHash))
		for _, a := range r.Alternatives {
			fmt.Fprintf(w, "  rejected alternative: %s — %s (reason: %s)\n", escape(a.Key), escape(a.Summary), escape(a.RejectionReason))
		}
		if r.Reconsiders {
			fmt.Fprintf(w, "  reconsiders; what changed: %s\n", escape(r.WhatChanged))
		}
		if m := r.Reproposal; m != nil {
			label := "FLAG (not acknowledged)"
			if m.Acknowledged {
				label = "reconsideration"
			}
			fmt.Fprintf(w, "  %s: %s was rejected in revision %d; earlier reason: %s\n", label, escape(m.OptionKey), m.MatchedRevisionNo, escape(wire.EarlierReason(v, m)))
		}
		if d := r.Decision; d != nil {
			fmt.Fprintf(w, "  %s by %s at %s", d.Outcome, d.DecidedBy, d.DecidedAt.Format("2006-01-02T15:04:05Z07:00"))
			if d.Reason != "" {
				fmt.Fprintf(w, " (reason: %s)", escape(d.Reason))
			}
			fmt.Fprintln(w)
		}
	}
}

func decisionDecide(outcome decision.Outcome) func(c *cmd, args []string) error {
	return func(c *cmd, args []string) error {
		name := "decision " + string(outcome)
		f := newFlags(name)
		revision := f.String("revision", "", "the revision you reviewed")
		hash := f.String("hash", "", "its content hash, as decision show printed it")
		reason := f.String("reason", "", "reason (required to reject)")
		pos, err := f.parse(args, 1)
		if err != nil {
			return err
		}
		need := map[string]string{"revision": *revision, "hash": *hash}
		if outcome == decision.OutcomeReject {
			need["reason"] = *reason
		}
		if err := required(name, need); err != nil {
			return err
		}
		in := decision.DecideInput{SubjectKey: pos[0], Outcome: outcome, Reason: *reason}
		if in.RevisionNo, err = parseInt("cli.decision", "revision", *revision); err != nil {
			return err
		}
		if in.ContentHash, err = parseHash("cli.decision", "hash", *hash); err != nil {
			return err
		}
		s, actor, err := c.actor()
		if err != nil {
			return err
		}
		in.IdempotencyKey = c.key()
		r, err := s.Decisions.Decide(c.ctx, actor, in)
		if err != nil {
			return err
		}
		return c.print(wire.NewDecided(r, in.IdempotencyKey), func(w io.Writer) {
			fmt.Fprintf(w, "revision %d of %s: %s\n", r.Decision.RevisionNo, escape(in.SubjectKey), r.Decision.Outcome)
		})
	}
}
