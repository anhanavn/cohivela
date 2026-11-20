package cli

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/validity"
)

func dependencyDeclare(c *cmd, args []string) error {
	pos, err := newFlags("dependency declare").parse(args, 2)
	if err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	key := c.key()
	d, err := s.Validity.Declare(c.ctx, actor, validity.DeclareInput{SubjectKey: pos[0], DependencyKey: pos[1], IdempotencyKey: key})
	if err != nil {
		return err
	}
	return c.print(wire.NewDeclared(d, key), func(w io.Writer) { fmt.Fprintf(w, "%s depends on %s\n", escape(pos[0]), escape(pos[1])) })
}

func dependencyRecord(c *cmd, args []string) error {
	const op = "cli.dependency"
	f := newFlags("dependency record")
	label := f.String("label", "", "version label, e.g. v2")
	hash := f.String("hash", "", "SHA-256 of the artifact, hex")
	file := f.String("content-file", "", "a local file to hash instead of --hash (it is not uploaded)")
	observed := f.String("observed-at", "", "when the version was true, RFC 3339 (default: now)")
	source := f.String("source", "", "manual (default) or fixture")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("dependency record", map[string]string{"label": *label}); err != nil {
		return err
	}
	in := validity.RecordInput{DependencyKey: pos[0], Label: *label, Source: validity.Source(*source)}
	switch {
	case (*hash == "") == (*file == ""):
		return usageError("dependency record needs exactly one of --hash, --content-file")
	case *file != "":
		if in.ContentHash, err = hashFile(op, *file); err != nil {
			return err
		}
	default:
		if in.ContentHash, err = parseHash(op, "hash", *hash); err != nil {
			return err
		}
	}
	if *observed != "" {
		t, err := time.Parse(time.RFC3339Nano, *observed)
		if err != nil {
			return errs.InvalidField(op, "observed_at", "rfc3339")
		}
		in.ObservedAt = &t
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	in.IdempotencyKey = c.key()
	v, err := s.Validity.RecordVersion(c.ctx, actor, in)
	if err != nil {
		return err
	}
	return c.print(wire.NewVersion(v, in.IdempotencyKey), func(w io.Writer) {
		fmt.Fprintf(w, "%s version %d (%s) recorded\n  content hash: %s\n", escape(v.DependencyKey), v.Seq, escape(v.Label), wire.Hex(v.ContentHash))
	})
}

// hashFile streams a regular file through plain SHA-256, the value sha256sum
// prints (§7.5). FIFOs and devices are refused, so the command cannot hang
// or read without end. The path is the caller's own input; OS error text is
// not printed.
func hashFile(op, path string) ([32]byte, error) {
	bad := func(err error) ([32]byte, error) {
		return [32]byte{}, errs.E(errs.Invalid, op, map[string]string{"field": "content_file", "rule": "readable_regular_file"}, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return bad(err)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return bad(err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return bad(err)
	}
	return [32]byte(h.Sum(nil)), nil
}

func validationRecord(c *cmd, args []string) error {
	const op = "cli.validation"
	f := newFlags("validation record")
	revision := f.String("revision", "", "the accepted revision you checked")
	hash := f.String("hash", "", "its content hash")
	result := f.String("result", "", "supported, uncertain or unsupported")
	rationale := f.String("rationale", "", "why")
	var checked multi
	f.Var(&checked, "checked", "dependency=seq you checked (repeatable; every declared dependency)")
	pos, err := f.parse(args, 1)
	if err != nil {
		return err
	}
	if err := required("validation record", map[string]string{"revision": *revision, "hash": *hash, "result": *result, "rationale": *rationale}); err != nil {
		return err
	}
	in := validity.ValidateInput{SubjectKey: pos[0], Result: validity.Result(*result), Rationale: *rationale}
	if in.RevisionNo, err = parseInt(op, "revision", *revision); err != nil {
		return err
	}
	if in.ContentHash, err = parseHash(op, "hash", *hash); err != nil {
		return err
	}
	for _, v := range checked {
		i := strings.LastIndex(v, "=")
		if i < 0 {
			return errs.InvalidField(op, "checked", "dependency_equals_seq")
		}
		seq, err := parseInt(op, "checked", v[i+1:])
		if err != nil {
			return err
		}
		in.Checked = append(in.Checked, validity.CheckedVersion{DependencyKey: v[:i], Seq: seq})
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	in.IdempotencyKey = c.key()
	v, err := s.Validity.Validate(c.ctx, actor, in)
	if err != nil {
		return err
	}
	return c.print(wire.NewValidation(v, in.IdempotencyKey), func(w io.Writer) {
		fmt.Fprintf(w, "validation of %s revision %d: %s (%d dependencies checked)\n", escape(pos[0]), v.RevisionNo, v.Result, len(v.Checks))
	})
}

func revalidationScan(c *cmd, args []string) error {
	if _, err := newFlags("revalidation scan").parse(args, 0); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	r, err := s.Validity.Scan(c.ctx, actor)
	if err != nil {
		return err
	}
	return c.print(wire.NewScan(r), func(w io.Writer) {
		fmt.Fprintf(w, "scanned %d records: %d items opened, %d resolved, %d obsolete\n", r.Records, r.Created, r.Resolved, r.Obsolete)
	})
}

func revalidationList(c *cmd, args []string) error {
	f := newFlags("revalidation list")
	state := f.String("state", "", "open, resolved or obsolete (default: all)")
	if _, err := f.parse(args, 0); err != nil {
		return err
	}
	s, actor, err := c.actor()
	if err != nil {
		return err
	}
	items, err := s.Validity.ListItems(c.ctx, actor, validity.ItemFilter{State: validity.ItemState(*state)})
	if err != nil {
		return err
	}
	return c.print(wire.NewItems(items), func(w io.Writer) {
		for _, it := range items {
			fmt.Fprintf(w, "%s\t%s\t%s\tdecision %s revision %d\t%s→%s\n", it.ID, it.State, escape(it.DependencyKey), it.DecisionID, it.AcceptedRevisionNo,
				seqText(it.ValidatedSeq), seqText(it.LatestSeq))
		}
	})
}

func seqText(p *int) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprint(*p)
}
