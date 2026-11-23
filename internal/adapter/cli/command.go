package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/tenancy"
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

// cmd is one command invocation: its context, settings, output streams and
// the services, opened on first use and closed by Run.
type cmd struct {
	ctx            context.Context
	cfg            config.Config
	g              globals
	stdout, stderr io.Writer
	svc            *app.Services
}

func (c *cmd) services() (*app.Services, error) {
	if c.svc == nil {
		s, err := app.New(c.ctx, c.cfg)
		if err != nil {
			return nil, err
		}
		c.svc = s
	}
	return c.svc, nil
}

// actor resolves --workspace and --as. Local trust only: who runs the CLI is
// not verified (architecture/07-cross-cutting.md §7.1).
func (c *cmd) actor() (*app.Services, tenancy.Actor, error) {
	const op = "cli.actor"
	if c.g.workspace == "" {
		return nil, tenancy.Actor{}, errs.E(errs.Invalid, op, map[string]string{"flag": "--workspace", "variable": config.EnvWorkspace, "rule": "required"}, nil)
	}
	if c.g.actor == "" {
		return nil, tenancy.Actor{}, errs.E(errs.Invalid, op, map[string]string{"flag": "--as", "variable": config.EnvActor, "rule": "required"}, nil)
	}
	s, err := c.services()
	if err != nil {
		return nil, tenancy.Actor{}, err
	}
	a, err := s.Tenancy.ResolveActor(c.ctx, c.g.workspace, c.g.actor)
	if err != nil {
		return nil, tenancy.Actor{}, err
	}
	return s, a, nil
}

// principalID resolves a handle given in a flag to a principal ID (§6.1).
func (c *cmd) principalID(s *app.Services, actor tenancy.Actor, handle string) (uuid.UUID, error) {
	p, err := s.Tenancy.PrincipalByHandle(c.ctx, actor, handle)
	if err != nil {
		return uuid.Nil, err
	}
	return p.ID, nil
}

// key returns --idempotency-key or a fresh one. A generated key is reported
// on stderr before the call, in both modes, so a retry after any failure can
// repeat it; with --json it is also in the result (GO-CLI-01).
func (c *cmd) key() string {
	if c.g.key != "" {
		return c.g.key
	}
	c.g.key = uuid.NewString()
	fmt.Fprintf(c.stderr, "idempotency key: %s\n", c.g.key)
	return c.g.key
}

// print writes the result: doc as one JSON document with --json, text otherwise.
func (c *cmd) print(doc any, text func(w io.Writer)) error {
	if c.g.json {
		enc := json.NewEncoder(c.stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(doc)
	}
	text(c.stdout)
	return nil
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
