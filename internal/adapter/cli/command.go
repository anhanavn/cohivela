package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// globals are the flags every command accepts, anywhere on the line
// (architecture/06-interfaces.md §6.1).
type globals struct {
	workspace, actor, key string
	json                  bool
}

// splitGlobals removes the global flags from args. --workspace and --as
// default to COHIVELA_WORKSPACE and COHIVELA_ACTOR.
func splitGlobals(args []string, cfg config.Config) (globals, []string, error) {
	g := globals{workspace: cfg.Workspace, actor: cfg.Actor}
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") {
			rest = append(rest, a)
			continue
		}
		var target *string
		switch name {
		case "json":
			if hasValue {
				return g, nil, usageError("--json takes no value")
			}
			g.json = true
			continue
		case "workspace":
			target = &g.workspace
		case "as":
			target = &g.actor
		case "idempotency-key":
			target = &g.key
		default:
			rest = append(rest, a)
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return g, nil, usageError("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		*target = value
	}
	return g, rest, nil
}

// cmd is one command invocation: its context, settings and output streams, and the
// backend it calls. be is set only by a test that replaces the backend; without it
// the commands run against the database through the local backend, which opens the
// services on first use and which Run closes.
type cmd struct {
	ctx            context.Context
	cfg            config.Config
	g              globals
	stdout, stderr io.Writer
	be             backend
	local          *localBackend
}

// backend is the backend the command calls.
func (c *cmd) backend() backend {
	if c.be != nil {
		return c.be
	}
	return c.localBackend()
}

// localBackend is the backend of the local mode, for the commands that have no
// other (workspace create).
func (c *cmd) localBackend() *localBackend {
	if c.local == nil {
		c.local = &localBackend{cfg: c.cfg, workspace: c.g.workspace, actor: c.g.actor}
	}
	return c.local
}

// close releases what the command opened.
func (c *cmd) close() {
	if c.local != nil {
		c.local.close()
	}
}

// key returns --idempotency-key or a fresh one. A generated key is reported
// on stderr before the call, in both modes, so a retry after any failure can
// repeat it; with --json it is also in the result (GO-CLI-01). A command hands
// this method to its backend as a keyFunc, so the key is made where the backend
// first needs it. A key made for the caller is not an ID of a record, and
// GO-TIME-01 exempts it.
func (c *cmd) key() string {
	if c.g.key != "" {
		return c.g.key
	}
	c.g.key = uuid.NewString()
	fmt.Fprintf(c.stderr, "idempotency key: %s\n", c.g.key)
	return c.g.key
}

// escape replaces the characters of s that act on a terminal or hide what a
// reader sees with "?": the C0 controls except newline and tab, DEL, the C1
// controls, and the Unicode format controls that reorder or hide text: U+061C
// (Arabic letter mark), U+200B (zero-width space), U+200E and U+200F (direction
// marks), U+202A to U+202E (embeddings and overrides), U+2060 to U+2064 (word
// joiner and invisible operators), U+2066 to U+2069 (isolates), U+206A to U+206F
// (deprecated format controls) and U+FEFF. U+200C and U+200D, the zero-width
// non-joiner and joiner, stay: emoji sequences and Persian and Indic text need
// them and they do not reorder text; so does U+00AD, the soft hyphen. Every field a
// principal wrote goes through it in the text output, so that text from an agent
// cannot rewrite the terminal or reorder what a person reads with these controls
// (09 §9.6); --json carries the text unchanged, as data. A newline or a tab in a
// field is printed as it is, and so is every character not listed (09 §9.10). It
// takes the named string types of the domain as well as string.
func escape[S ~string](s S) string {
	return strings.Map(func(r rune) rune {
		if isHidden(r) {
			return '?'
		}
		return r
	}, string(s))
}

// isHidden reports whether escape replaces r.
func isHidden(r rune) bool {
	switch {
	case r < 0x20:
		return r != '\n' && r != '\t'
	case r >= 0x7f && r < 0xa0: // DEL and C1
		return true
	case r == 0x061c, r == 0x200b, r == 0x200e, r == 0x200f, r == 0xfeff:
		return true
	default:
		return r >= 0x202a && r <= 0x202e || r >= 0x2060 && r <= 0x2064 || r >= 0x2066 && r <= 0x206f
	}
}

// flags is a flag set whose parse errors are usage errors and print nothing.
type flags struct{ *flag.FlagSet }

func newFlags(name string) flags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return flags{fs}
}

// parse accepts flags and positional arguments in any order and returns the
// positionals, checking that there are exactly n of them.
func (f flags) parse(args []string, n int) ([]string, error) {
	var pos []string
	for {
		if err := f.Parse(args); err != nil {
			return nil, usageError("%s: %v", f.Name(), err)
		}
		if f.NArg() == 0 {
			break
		}
		pos = append(pos, f.Arg(0))
		args = f.Args()[1:]
	}
	if len(pos) != n {
		return nil, usageError("%s takes %d argument(s), got %d", f.Name(), n, len(pos))
	}
	return pos, nil
}

// required reports the first named flag left empty as a usage error.
func required(cmdName string, vals map[string]string) error {
	for _, name := range sortedKeys(vals) {
		if vals[name] == "" {
			return usageError("%s needs --%s", cmdName, name)
		}
	}
	return nil
}

// multi is a repeatable string flag.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// parseHash reads a lowercase or uppercase hex SHA-256 with the parser the HTTP
// adapter shares (adapter/wire), so that the two cannot differ (09 §9.4).
func parseHash(op, field, s string) ([32]byte, error) { return wire.ParseHash(op, field, s) }

// parseInt reads a decimal flag value given as text.
func parseInt(op, field, s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, errs.InvalidField(op, field, "integer")
	}
	return n, nil
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }
