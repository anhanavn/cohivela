package cli

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
)

// The text output of every command lives here: how a document is printed for a
// person (architecture/09-server-mode.md §9.6, Text output). Text is not a
// contract (GO-CLI-04); --json carries the text as it was written, as data.
//
// Every string of a document goes through the escape, those the system wrote
// (words of states and kinds, hashes) as well as those a principal wrote, because
// in remote mode all of them come from the network. A renderer prints a string
// only through short, writeShort or writeLong, never through escape itself, and
// never through a plain %s.
//
// A line holds at most one text a principal wrote, and nothing the system writes
// follows it: an author label stands before the text it describes, so a text
// cannot end with a forged label. A long field is a block, so a text cannot start
// a line of its own either.

const (
	newlineSymbol = "\u2424" // ␤ SYMBOL FOR NEWLINE: a newline in a short field
	tabSymbol     = "\u2409" // ␉ SYMBOL FOR HORIZONTAL TABULATION: a tab in a field
)

// replaced reports whether the escape replaces r: a character whose Unicode
// general category is Cc, Cf, Zl or Zp, or that has the property
// Other_Default_Ignorable_Code_Point or Variation_Selector (09 §9.6). Newline and
// tab are Cc and stay: short and writeLong give them their visible form. These stay
// as they are too: the soft hyphen, the zero-width non-joiner and joiner, the
// variation selectors U+FE0E and U+FE0F, the characters with
// Prepended_Concatenation_Mark and the Egyptian hieroglyph format controls U+13430
// to U+1343F, which written languages and emoji sequences need and which do not
// reorder text. The tables are those of Go's unicode package.
func replaced(r rune) bool {
	switch {
	case r >= 0x20 && r < 0x7f, r == '\n', r == '\t': // printable ASCII; the layout shows the other two
		return false
	case r == 0x00ad, r == 0x200c, r == 0x200d, r == 0xfe0e, r == 0xfe0f:
		return false
	case r >= 0x13430 && r <= 0x1343f:
		return false
	case unicode.Is(unicode.Prepended_Concatenation_Mark, r):
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// escape replaces each character that replaced reports with "?" and leaves the
// rest, newline and tab included. So that a text cannot rewrite the terminal,
// reorder or hide what a person reads, or add lines, a renderer never prints its
// result as it is: short and writeLong finish the job. A byte that is not UTF-8
// becomes U+FFFD. It takes the named string types of the domain as well as string.
func escape[S ~string](s S) string {
	return strings.Map(func(r rune) rune {
		if replaced(r) {
			return '?'
		}
		return r
	}, string(s))
}

// short is s as a short field: escaped, on one line, with a newline shown as ␤ and
// a tab as ␉.
func short[S ~string](s S) string {
	return strings.ReplaceAll(strings.ReplaceAll(escape(s), "\n", newlineSymbol), "\t", tabSymbol)
}

// writeShort writes a short field: "label: text" on one line, indented by indent
// spaces. The label is the system's and may hold an author label (author).
func writeShort(w io.Writer, indent int, label, text string) {
	fmt.Fprintf(w, "%s%s: %s\n", strings.Repeat(" ", indent), label, short(text))
}

// writeLong writes a long field, one that 07 §7.9 limits in bytes: the label on a
// line of its own, then each line of the text on a line of its own, indented under
// the label and starting with "| ". A tab is ␉. No other line of the output starts
// with spaces and "| ", and no line of the text can end the block early: the only
// line breaks the escape leaves are newlines, and each is a new gutter line.
func writeLong(w io.Writer, indent int, label, text string) {
	fmt.Fprintf(w, "%s%s:\n", strings.Repeat(" ", indent), label)
	for line := range strings.SplitSeq(escape(text), "\n") {
		fmt.Fprintf(w, "%s| %s\n", strings.Repeat(" ", indent+2), strings.ReplaceAll(line, "\t", tabSymbol))
	}
}

// by labels a free-text field with its author: kind, ID and, for proposal text,
// the channel (§3.6). Text by an agent or a service is data, not instructions.
func by(w wire.Written) string {
	if w.ProposedVia == "" {
		return fmt.Sprintf("[by %s %s]", short(w.Kind), w.By)
	}
	return fmt.Sprintf("[by %s %s via %s]", short(w.Kind), w.By, short(w.ProposedVia))
}

// author is the label of a field with the label of its author after the name:
// "title [by human <id>]". It stands before the text.
func author(name string, w wire.Written) string { return name + " " + by(w) }

// whoamiText is the answer of `cohivela whoami` (09 §9.6, Documents of the new
// commands): the handle and the kind of the principal, and the workspace the
// request named. Every string goes through short, as everywhere: in remote mode the
// document comes from the network.
func whoamiText(w io.Writer, m wire.Me) {
	fmt.Fprintf(w, "%s (%s) in workspace %s\n", short(m.Principal.Handle), short(m.Principal.Kind), short(m.Workspace))
}

func workspaceText(w io.Writer, r wire.WorkspaceCreated) {
	fmt.Fprintf(w, "workspace %s created (id %s)\nfirst human %s (id %s)\n", short(r.Slug), r.ID, short(r.FirstHuman.Handle), r.FirstHuman.ID)
	if i := r.FirstHumanIdentity; i != nil {
		fmt.Fprintf(w, "%s linked to %s %s\n", short(r.FirstHuman.Handle), short(i.Issuer), short(i.Subject))
	}
}

func principalAddedText(w io.Writer, p wire.PrincipalDoc) {
	fmt.Fprintf(w, "principal %s (%s) added (id %s)\n", short(p.Handle), short(p.Kind), p.ID)
}

func principalsText(w io.Writer, ps wire.Principals) {
	for _, p := range ps.Principals {
		state := ""
		if p.DisabledAt != nil {
			state = " (disabled)"
		}
		fmt.Fprintf(w, "%s\t%s\t%s%s\n", short(p.Handle), short(p.Kind), p.ID, state)
	}
}

func principalDisabledText(w io.Writer, p wire.PrincipalDoc) {
	fmt.Fprintf(w, "principal %s disabled\n", short(p.Handle))
}

// identityLinkedText prints the link of handle, which the command line named.
func identityLinkedText(handle string) func(io.Writer, wire.Identity) {
	return func(w io.Writer, i wire.Identity) {
		fmt.Fprintf(w, "%s linked to %s %s\n", short(handle), short(i.Issuer), short(i.Subject))
	}
}

// tokenIssuedText prints the token issued to holder, which the command line named.
func tokenIssuedText(holder string) func(io.Writer, wire.IssuedToken) {
	return func(w io.Writer, t wire.IssuedToken) {
		fmt.Fprintf(w, "token %s for %s, expires %s\n", t.ID, short(holder), t.ExpiresAt.Format(time.RFC3339))
		if t.SecretShown {
			fmt.Fprintf(w, "secret (shown once; give it to the agent as COHIVELA_TOKEN): %s\n", short(t.Secret))
		} else {
			fmt.Fprintln(w, "the secret was shown when the token was first issued and cannot be shown again; revoke it and issue a new one if it was lost")
		}
	}
}

// tokensText lists the tokens, each with its label last: the label is free text.
func tokensText(w io.Writer, ts wire.Tokens) {
	for _, t := range ts.Tokens {
		state := "active"
		if t.Revocation != nil {
			state = "revoked"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\texpires %s\t%s\n", t.ID, short(t.HolderKind), state, t.ExpiresAt.Format("2006-01-02"), short(t.Label))
	}
}

func tokenRevokedText(w io.Writer, r wire.RevocationDoc) {
	fmt.Fprintf(w, "token %s revoked at %s\n", r.TokenID, r.RevokedAt.Format(time.RFC3339))
}

// taskText is the text of every command that answers with a task.
func taskText(w io.Writer, t wire.Task) {
	fmt.Fprintf(w, "task %s\n", t.ID)
	writeShort(w, 2, "title", t.Title)
	fmt.Fprintf(w, "  state: %s (revision %d; pass --expected-revision %d to move it)\n  kind: %s\n", short(t.State), t.Revision, t.Revision, short(t.Kind))
}

// taskSubjectAddedText prints the dependency of the task id on subject, which the
// command line named.
func taskSubjectAddedText(id uuid.UUID, subject string) func(io.Writer, wire.Done) {
	return func(w io.Writer, _ wire.Done) { fmt.Fprintf(w, "task %s depends on %s\n", id, short(subject)) }
}

// proposedText prints the proposal on subject, which the command line named.
func proposedText(subject string) func(io.Writer, wire.Proposed) {
	return func(w io.Writer, r wire.Proposed) {
		fmt.Fprintf(w, "revision %d of %s proposed\n  content hash: %s\n", r.RevisionNo, short(subject), short(r.ContentHash))
		if m := r.Reproposal; m != nil {
			if m.Acknowledged {
				fmt.Fprintf(w, "  reconsideration of %s, rejected in revision %d\n", short(m.OptionKey), m.MatchedRevisionNo)
			} else {
				fmt.Fprintf(w, "  FLAG: %s was rejected in revision %d and this proposal does not acknowledge it (see decision show)\n", short(m.OptionKey), m.MatchedRevisionNo)
			}
		}
	}
}

// decidedText prints the decision on subject, which the command line named.
func decidedText(subject string) func(io.Writer, wire.Decided) {
	return func(w io.Writer, r wire.Decided) {
		fmt.Fprintf(w, "revision %d of %s: %s\n", r.Decision.RevisionNo, short(subject), short(r.Decision.Outcome))
	}
}

// showText prints the record and the revisions of its document: everything the
// content hash of a revision covers, so that a person sees what they accept.
func showText(w io.Writer, doc wire.Decision) {
	accepted := "none"
	if doc.AcceptedRevisionNo != nil {
		accepted = fmt.Sprint(*doc.AcceptedRevisionNo)
	}
	fmt.Fprintf(w, "%s: latest revision %d, accepted %s\n", short(doc.SubjectKey), doc.LatestRevisionNo, accepted)
	for _, r := range doc.Revisions {
		fmt.Fprintf(w, "\nrevision %d [%s] proposed via %s\n", r.RevisionNo, short(r.Status), short(r.ProposedVia))
		writeShort(w, 2, "title", r.Title)
		writeLong(w, 2, "context", r.Context)
		fmt.Fprintf(w, "  chosen: %s — %s\n", short(r.Chosen.Key), short(r.Chosen.Summary))
		writeLong(w, 2, "rationale", r.Chosen.Rationale)
		for _, a := range r.Alternatives {
			fmt.Fprintf(w, "  rejected alternative: %s — %s\n", short(a.Key), short(a.Summary))
			writeLong(w, 4, "reason", a.RejectionReason)
		}
		for _, ref := range r.References {
			fmt.Fprintln(w, "  reference:")
			writeShort(w, 4, "label", ref.Label)
			writeShort(w, 4, "url", ref.URL)
		}
		if r.Reconsiders {
			writeLong(w, 2, "reconsiders; what changed", r.WhatChanged)
		}
		fmt.Fprintf(w, "  hash: %s\n", short(r.ContentHash))
		if m := r.Reproposal; m != nil {
			label := "FLAG (not acknowledged)"
			if m.Acknowledged {
				label = "reconsideration"
			}
			fmt.Fprintf(w, "  %s: %s was rejected in revision %d\n", label, short(m.OptionKey), m.MatchedRevisionNo)
			writeLong(w, 4, "earlier reason", m.EarlierReason)
		}
		if d := r.Decision; d != nil {
			fmt.Fprintf(w, "  %s by %s at %s\n", short(d.Outcome), d.DecidedBy, d.DecidedAt.Format(time.RFC3339))
			if d.Reason != "" {
				writeLong(w, 4, "reason", d.Reason)
			}
		}
	}
}

// declaredText prints the dependency of subject, which the command line named.
func declaredText(subject string) func(io.Writer, wire.Declared) {
	return func(w io.Writer, d wire.Declared) {
		fmt.Fprintf(w, "%s depends on %s\n", short(subject), short(d.DependencyKey))
	}
}

// versionText prints a recorded version with its label on a line of its own.
func versionText(w io.Writer, v wire.Version) {
	fmt.Fprintf(w, "%s version %d recorded\n", short(v.DependencyKey), v.Seq)
	writeShort(w, 2, "label", v.Label)
	fmt.Fprintf(w, "  content hash: %s\n", short(v.ContentHash))
}

// validatedText prints the validation of subject, which the command line named.
func validatedText(subject string) func(io.Writer, wire.ValidationDoc) {
	return func(w io.Writer, v wire.ValidationDoc) {
		fmt.Fprintf(w, "validation of %s revision %d: %s (%d dependencies checked)\n", short(subject), v.RevisionNo, short(v.Result), len(v.Checks))
	}
}

func scanText(w io.Writer, r wire.Scan) {
	fmt.Fprintf(w, "scanned %d records: %d items opened, %d resolved, %d obsolete\n", r.Records, r.Created, r.Resolved, r.Obsolete)
}

func itemsText(w io.Writer, items wire.Items) {
	for _, it := range items.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\tdecision %s revision %d\t%s→%s\n", it.ID, short(it.State), short(it.DependencyKey), it.DecisionID, it.AcceptedRevisionNo,
			seqText(it.ValidatedSeq), seqText(it.LatestSeq))
	}
}

func seqText(p *int) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprint(*p)
}

// briefText is for people; agents read --json. A field of free text carries its
// author label before the text (author), and a long one is a block (writeLong).
func briefText(w io.Writer, b wire.Brief) {
	fmt.Fprintf(w, "brief for task %s, generated at %s\n", b.Task.ID, b.GeneratedAt.Format(time.RFC3339))
	writeShort(w, 2, author("title", b.Task.CreatedBy), b.Task.Title)
	writeLong(w, 2, author("objective", b.Task.CreatedBy), b.Task.Objective)
	for _, s := range b.Subjects {
		fmt.Fprintf(w, "\n%s (latest revision %d; propose with --expected-latest-revision %d)\n", short(s.SubjectKey), s.LatestRevision, s.LatestRevision)
		if a := s.Accepted; a != nil {
			fmt.Fprintf(w, "  accepted: revision %d, %s\n", a.RevisionNo, short(a.Chosen.Key))
			writeShort(w, 4, author("summary", a.Proposal), a.Chosen.Summary)
			writeLong(w, 4, author("rationale", a.Proposal), a.Chosen.Rationale)
		}
		for _, r := range s.RejectedOptions {
			fmt.Fprintf(w, "  rejected: %s (revision %d, %s)\n", short(r.OptionKey), r.RevisionNo, short(r.Source))
			writeShort(w, 4, author("summary", r.SummaryBy), r.Summary)
			writeLong(w, 4, author("reason", r.ReasonBy), r.Reason)
			for _, rc := range r.Reconsiderations {
				fmt.Fprintf(w, "    brought back in revision %d [%s], acknowledged=%t %s\n", rc.RevisionNo, short(rc.Status), rc.Acknowledged, by(rc.Proposal))
			}
		}
		fmt.Fprintf(w, "  validity: %s", short(s.Validity.State))
		if v := s.Validity.LastValidation; v != nil {
			fmt.Fprintf(w, " (last validation: %s at %s by human %s)", short(v.Result), v.ValidatedAt.Format("2006-01-02"), v.ValidatedBy)
		}
		fmt.Fprintf(w, "; open revalidation items: %d\n", len(s.OpenItems))
		if p := s.Pending; p != nil {
			fmt.Fprintf(w, "  pending: revision %d, %s\n", p.RevisionNo, short(p.Chosen.Key))
			writeShort(w, 4, author("summary", p.Proposal), p.Chosen.Summary)
			if p.Reproposal != nil && !p.Reproposal.Acknowledged && p.EarlierRejection != nil {
				fmt.Fprintf(w, "    FLAG: re-proposes %s, rejected in revision %d\n", short(p.Reproposal.OptionKey), p.EarlierRejection.RevisionNo)
				writeLong(w, 6, author("earlier reason", p.EarlierRejection.ReasonBy), p.EarlierRejection.Reason)
			}
		}
	}
	for _, o := range b.Omissions {
		fmt.Fprintf(w, "\nomitted: %s (%s)\n", short(o.SubjectKey), short(o.Reason))
	}
}
