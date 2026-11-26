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
)

func dependencyDeclare(c *cmd, args []string) error {
	pos, err := newFlags("dependency declare").parse(args, 2)
	if err != nil {
		return err
	}
	d, err := c.backend().declareDependency(c.ctx, pos[0], c.key, wire.DeclareDependencyRequest{DependencyKey: pos[1]})
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, _ wire.Declared) {
		fmt.Fprintf(w, "%s depends on %s\n", escape(pos[0]), escape(pos[1]))
	})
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
	in := wire.RecordVersionRequest{Label: *label, Source: *source}
	var h [32]byte
	switch {
	case (*hash == "") == (*file == ""):
		return usageError("dependency record needs exactly one of --hash, --content-file")
	case *file != "":
		if h, err = hashFile(op, *file); err != nil {
			return err
		}
	default:
		if h, err = parseHash(op, "hash", *hash); err != nil {
			return err
		}
	}
	in.ContentHash = wire.Hex(h)
	if *observed != "" {
		// Checked here, before anything is resolved or sent; the backend takes the text.
		if _, err := time.Parse(time.RFC3339Nano, *observed); err != nil {
			return errs.InvalidField(op, "observed_at", "rfc3339")
		}
		in.ObservedAt = observed
	}
	d, err := c.backend().recordVersion(c.ctx, pos[0], c.key, in)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, v wire.Version) {
		fmt.Fprintf(w, "%s version %d (%s) recorded\n  content hash: %s\n", escape(v.DependencyKey), v.Seq, escape(v.Label), v.ContentHash)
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
	in := wire.ValidateRequest{Result: *result, Rationale: *rationale}
	n, err := parseInt(op, "revision", *revision)
	if err != nil {
		return err
	}
	in.RevisionNo = &n
	h, err := parseHash(op, "hash", *hash)
	if err != nil {
		return err
	}
	in.ContentHash = wire.Hex(h)
	for _, v := range checked {
		i := strings.LastIndex(v, "=")
		if i < 0 {
			return errs.InvalidField(op, "checked", "dependency_equals_seq")
		}
		seq, err := parseInt(op, "checked", v[i+1:])
		if err != nil {
			return err
		}
		in.Checks = append(in.Checks, wire.CheckRequest{DependencyKey: v[:i], Seq: &seq})
	}
	d, err := c.backend().recordValidation(c.ctx, pos[0], c.key, in)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, v wire.ValidationDoc) {
		fmt.Fprintf(w, "validation of %s revision %d: %s (%d dependencies checked)\n", escape(pos[0]), v.RevisionNo, v.Result, len(v.Checks))
	})
}

func revalidationScan(c *cmd, args []string) error {
	if _, err := newFlags("revalidation scan").parse(args, 0); err != nil {
		return err
	}
	d, err := c.backend().scanRevalidation(c.ctx)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, r wire.Scan) {
		fmt.Fprintf(w, "scanned %d records: %d items opened, %d resolved, %d obsolete\n", r.Records, r.Created, r.Resolved, r.Obsolete)
	})
}

func revalidationList(c *cmd, args []string) error {
	f := newFlags("revalidation list")
	state := f.String("state", "", "open, resolved or obsolete (default: all)")
	if _, err := f.parse(args, 0); err != nil {
		return err
	}
	d, err := c.backend().listRevalidationItems(c.ctx, *state)
	if err != nil {
		return err
	}
	return emit(c, d, func(w io.Writer, items wire.Items) {
		for _, it := range items.Items {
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
