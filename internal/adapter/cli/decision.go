package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// The outcomes of `decision accept` and `decision reject`, as the request document
// of the route names them (09 §9.4).
const (
	outcomeAccept = "accept"
	outcomeReject = "reject"
)

// parseOption reads --choose key:summary.
func parseOption(v string) (wire.Option, error) {
	key, summary, ok := strings.Cut(v, ":")
	if !ok {
		return wire.Option{}, errs.InvalidField("cli.decision", "choose", "key_colon_summary")
	}
	return wire.Option{Key: key, Summary: summary}, nil
}

// parseAlternative reads --alt key:summary:reason; the summary cannot contain ':'.
func parseAlternative(v string) (wire.Alternative, error) {
	parts := strings.SplitN(v, ":", 3)
	if len(parts) != 3 {
		return wire.Alternative{}, errs.InvalidField("cli.decision", "alt", "key_colon_summary_colon_reason")
	}
	return wire.Alternative{Key: parts[0], Summary: parts[1], RejectionReason: parts[2]}, nil
}

// parseReference reads --ref label=url.
func parseReference(v string) (wire.Reference, error) {
	label, url, ok := strings.Cut(v, "=")
	if !ok {
		return wire.Reference{}, errs.InvalidField("cli.decision", "ref", "label_equals_url")
	}
	return wire.Reference{Label: label, URL: url}, nil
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
	in := wire.ProposeRevisionRequest{Title: *title, Context: *context, Owner: *owner, Reconsiders: *reconsider, WhatChanged: *whatChanged}
	n, err := parseInt("cli.decision", "expected_latest_revision", *expected)
	if err != nil {
		return err
	}
	in.ExpectedLatestRevision = &n
	chosen, err := parseOption(*choose)
	if err != nil {
		return err
	}
	chosen.Rationale = *rationale
	in.Chosen = &chosen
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
	d, err := c.backend().proposeRevision(c.ctx, pos[0], c.key, in)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, r wire.Proposed) {
		fmt.Fprintf(w, "revision %d of %s proposed\n  content hash: %s\n", r.RevisionNo, escape(pos[0]), r.ContentHash)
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
	// With --revision the backend returns the record with only that revision of its
	// history, as the HTTP API's ?revision_no=n does; the reasons of its flags are
	// those of the whole history.
	d, err := c.backend().showDecision(c.ctx, pos[0], *only)
	if err != nil {
		return err
	}
	return emit(c, d, showText)
}

// showText prints the record and the revisions of its document. Every field a
// principal wrote goes through escape (09 §9.6).
func showText(w io.Writer, doc wire.Decision) {
	accepted := "none"
	if doc.AcceptedRevisionNo != nil {
		accepted = fmt.Sprint(*doc.AcceptedRevisionNo)
	}
	fmt.Fprintf(w, "%s: latest revision %d, accepted %s\n", escape(doc.SubjectKey), doc.LatestRevisionNo, accepted)
	for _, r := range doc.Revisions {
		fmt.Fprintf(w, "\nrevision %d [%s] proposed via %s\n  title: %s\n  chosen: %s — %s\n  hash: %s\n",
			r.RevisionNo, r.Status, r.ProposedVia, escape(r.Title), escape(r.Chosen.Key), escape(r.Chosen.Summary), r.ContentHash)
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
			fmt.Fprintf(w, "  %s: %s was rejected in revision %d; earlier reason: %s\n", label, escape(m.OptionKey), m.MatchedRevisionNo, escape(m.EarlierReason))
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

func decisionDecide(outcome string) func(c *cmd, args []string) error {
	return func(c *cmd, args []string) error {
		name := "decision " + outcome
		f := newFlags(name)
		revision := f.String("revision", "", "the revision you reviewed")
		hash := f.String("hash", "", "its content hash, as decision show printed it")
		reason := f.String("reason", "", "reason (required to reject)")
		pos, err := f.parse(args, 1)
		if err != nil {
			return err
		}
		need := map[string]string{"revision": *revision, "hash": *hash}
		if outcome == outcomeReject {
			need["reason"] = *reason
		}
		if err := required(name, need); err != nil {
			return err
		}
		in := wire.DecideRevisionRequest{Outcome: outcome, Reason: *reason}
		n, err := parseInt("cli.decision", "revision", *revision)
		if err != nil {
			return err
		}
		h, err := parseHash("cli.decision", "hash", *hash)
		if err != nil {
			return err
		}
		in.ContentHash = wire.Hex(h)
		d, err := c.backend().decideRevision(c.ctx, pos[0], n, c.key, in)
		if err != nil {
			return err
		}
		return emit(c, d, func(w io.Writer, r wire.Decided) {
			fmt.Fprintf(w, "revision %d of %s: %s\n", r.Decision.RevisionNo, escape(pos[0]), r.Decision.Outcome)
		})
	}
}
