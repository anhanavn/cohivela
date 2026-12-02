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
	// actorSet is true when COHIVELA_ACTOR is not empty or --as was on the command
	// line, whatever its value: an empty --as is given, and it replaces the
	// variable's actor with none, which remote mode and whoami refuse all the same.
	actorSet bool
}

// splitGlobals removes the global flags from args. --workspace and --as
// default to COHIVELA_WORKSPACE and COHIVELA_ACTOR.
func splitGlobals(args []string, cfg config.Config) (globals, []string, error) {
	g := globals{workspace: cfg.Workspace, actor: cfg.Actor, actorSet: cfg.Actor != ""}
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
			g.actorSet = true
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
// COHIVELA_SERVER_URL chooses the backend (09 §9.6): the commands run against the
// server through the remote backend when it is set, and against the database through
// the local backend otherwise, which opens the services on first use and which Run
// closes.
type cmd struct {
	ctx            context.Context
	cfg            config.Config
	g              globals
	stdout, stderr io.Writer
	be             backend
	local          *localBackend
	remote         *remoteBackend
	login          *loginEnv // what the commands that use a stored login take from outside
}

// remoteMode reports whether COHIVELA_SERVER_URL is set: whatever its value, and
// whatever else is set, such as a database URL, which is then never opened.
func (c *cmd) remoteMode() bool { return c.cfg.ServerURL != "" }

// backend is the backend the command calls.
func (c *cmd) backend() backend {
	switch {
	case c.be != nil:
		return c.be
	case c.remoteMode():
		return c.remoteBackend()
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

// remoteBackend is the backend of the remote mode. It checks the settings and
// connects when the command first needs it.
func (c *cmd) remoteBackend() *remoteBackend {
	if c.remote == nil {
		c.remote = &remoteBackend{cfg: c.cfg, workspace: c.g.workspace, env: c.env()}
	}
	return c.remote
}

// env is what the commands that use a stored login take from outside. A test that
// builds a cmd by hand gets the defaults.
func (c *cmd) env() *loginEnv {
	if c.login == nil {
		c.login = &loginEnv{stderr: c.stderr}
	}
	return c.login
}

// The commands that work on the database, or are the server: a usage error when
// COHIVELA_SERVER_URL is set. The commands that exist only in remote mode act for
// no principal of their own: whoami asks the server who the credential names, and
// login and logout work on the stored login, whoever is the actor. The value is
// what the usage error says they do.
var (
	localOnly  = map[string]bool{"workspace create": true, "migrate": true, "doctor": true, "serve": true}
	noActorCmd = map[string]string{
		"whoami": "names the principal of the credential",
		"login":  "acts for no principal of a workspace",
		"logout": "acts for no principal of a workspace",
	}
)

// gate makes the two checks of 09 §9.6 that follow the global flags and come
// before the command's own flags, so before anything is sent, opened or listened
// on: a local-only command with COHIVELA_SERVER_URL set, whatever its value and
// whatever else is configured, and then the actor rule, --as and COHIVELA_ACTOR
// in remote mode and always for whoami, login and logout: --as whatever its value,
// even empty, and a non-empty COHIVELA_ACTOR. Both are usage errors, and no error
// shows a value.
func (c *cmd) gate(name string) error {
	if c.remoteMode() && localOnly[name] {
		return usageError("%s works on the database and has no remote mode: unset %s to use it", name, config.EnvServerURL)
	}
	if !c.g.actorSet {
		return nil
	}
	if what, ok := noActorCmd[name]; ok {
		return usageError("%s %s: it takes no --as and no %s", name, what, config.EnvActor)
	}
	if c.remoteMode() {
		return usageError("--as and %s are for local mode: with %s set the credential names the actor", config.EnvActor, config.EnvServerURL)
	}
	return nil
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
