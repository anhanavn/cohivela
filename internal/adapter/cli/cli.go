// Package cli is the command-line adapter: it parses commands, calls
// internal/app, formats results on stdout and reports errors on stderr with
// the exit codes of architecture/06-interfaces.md §6.1.
//
// It never touches the database directly and never prints a configuration
// value, because connection URLs contain credentials.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/adapter/wire"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Exit codes (architecture/06-interfaces.md §6.1). Scripts rely on these
// values, so a released code never changes meaning.
const (
	ExitOK              = 0 // success
	ExitFailure         = 1 // unavailable or an unexpected error
	ExitUsage           = 2 // usage or configuration error, including invalid
	ExitConflict        = 3 // revision_conflict, idempotency_conflict, conflict
	ExitForbidden       = 4 // forbidden
	ExitNotFound        = 5 // not_found
	ExitUnauthenticated = 6 // unauthenticated (server mode)
)

// Usage is the help text printed for -h and for usage errors.
const Usage = `usage: cohivela [--workspace <slug>] [--as <handle>] [--json] [--idempotency-key <key>] <command>
global flags may appear anywhere; --workspace and --as default to COHIVELA_WORKSPACE and COHIVELA_ACTOR
(--as is local trust only: who runs the CLI is not verified)

operator:
	doctor				check that Cohivela can reach its database
	migrate up | status		apply or list database migrations (owner role)
	serve				run the HTTP API (server mode; settings in COHIVELA_HTTP_*, COHIVELA_TLS_*, COHIVELA_OIDC_*, COHIVELA_STEP_UP_MAX_AGE)
setup:
	workspace create <slug> --name --first-human <handle> [--first-human-name]
		[--first-human-issuer <url> --first-human-subject <sub>]
	principal add <handle> --kind human|agent|service [--name]
	principal list
	principal disable <handle> --reason
	identity link <handle> --issuer <url> --subject <sub>
	token issue <agent-or-service-handle> --label [--expires-in 90d]
	token list
	token revoke <token-id>
tasks:
	task create --title --objective --owner <handle> [--kind] [--assignee <handle>]
	task show <task-id>
	task move <task-id> <state> --expected-revision <n> [--reason]
	task subject add <task-id> <subject-key>
decisions:
	decision propose <subject> --title --context --choose key:summary --rationale
		--expected-latest-revision <n> [--alt key:summary:reason]... [--ref label=url]...
		[--owner <handle>] [--reconsider --what-changed]
	decision show <subject> [--revision <n>]
	decision accept <subject> --revision <n> --hash <hex> [--reason]
	decision reject <subject> --revision <n> --hash <hex> --reason
validity:
	dependency declare <subject> <dependency-key>
	dependency record <dependency-key> --label (--hash <hex> | --content-file <path>) [--observed-at] [--source]
	validation record <subject> --revision <n> --hash <hex> --result supported|uncertain|unsupported
		--checked <dependency>=<seq>... --rationale
	revalidation scan
	revalidation list [--state open|resolved|obsolete]
	brief <task-id>
`

// doctorTimeout bounds the whole doctor check so an unreachable host never hangs the CLI.
const doctorTimeout = 5 * time.Second

// errUsage marks a command line that cannot be run; it prints with the code "usage".
var errUsage = errors.New("usage")

// commands maps "noun verb" (or a single word) to its handler.
var commands = map[string]func(*cmd, []string) error{
	"workspace create":   workspaceCreate,
	"principal add":      principalAdd,
	"principal list":     principalList,
	"principal disable":  principalDisable,
	"identity link":      identityLink,
	"token issue":        tokenIssue,
	"token list":         tokenList,
	"token revoke":       tokenRevoke,
	"task create":        taskCreate,
	"task show":          taskShow,
	"task move":          taskMove,
	"task subject":       taskSubject,
	"decision propose":   decisionPropose,
	"decision show":      decisionShow,
	"decision accept":    decisionDecide(outcomeAccept),
	"decision reject":    decisionDecide(outcomeReject),
	"dependency declare": dependencyDeclare,
	"dependency record":  dependencyRecord,
	"validation record":  validationRecord,
	"revalidation scan":  revalidationScan,
	"revalidation list":  revalidationList,
}

func taskSubject(c *cmd, args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return usageError("unknown task subject command; want: task subject add")
	}
	return taskSubjectAdd(c, args[1:])
}

// Run executes one command and returns the process exit code. It writes only
// to stdout and stderr, so tests drive it without a process.
func Run(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	return run(ctx, cfg, args, stdout, stderr, nil)
}

// run is Run with the backend of the commands that a test replaces; nil is the
// local backend, which works on the database.
func run(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer, be backend) int {
	g, args, err := splitGlobals(args, cfg)
	if err != nil {
		return report(stdout, stderr, g.json, err)
	}
	if len(args) == 0 {
		if g.json {
			return report(stdout, stderr, true, usageError("no command"))
		}
		fmt.Fprint(stderr, Usage)
		return ExitUsage
	}
	c := &cmd{ctx: ctx, cfg: cfg, g: g, stdout: stdout, stderr: stderr, be: be}
	defer c.close()
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, Usage)
		return ExitOK
	case "doctor":
		err = doctor(ctx, cfg, args[1:], stdout)
	case "migrate":
		err = migrate(ctx, cfg, args[1:], stdout)
	case "serve":
		err = serve(ctx, cfg, args[1:], stderr)
	case "brief":
		err = briefGet(c, args[1:])
	default:
		handler, ok := commands[strings.Join(args[:min(2, len(args))], " ")]
		if !ok {
			err = usageError("unknown command %q", strings.Join(args[:min(2, len(args))], " "))
			break
		}
		err = handler(c, args[2:])
	}
	if err != nil {
		return report(stdout, stderr, g.json, err)
	}
	return ExitOK
}

func doctor(ctx context.Context, cfg config.Config, args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return usageError("doctor takes no arguments")
	}
	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	version, err := app.Doctor(ctx, cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "postgres: ok (server_version=%s)\n", version)
	return nil
}

func migrate(ctx context.Context, cfg config.Config, args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return usageError("migrate needs exactly one of: up, status")
	}
	switch args[0] {
	case "up":
		applied, err := app.MigrateUp(ctx, cfg)
		if err != nil {
			return err
		}
		if len(applied) == 0 {
			fmt.Fprintln(stdout, "schema is up to date")
		}
		for _, m := range applied {
			fmt.Fprintf(stdout, "applied %s\n", m.Name)
		}
		return nil
	case "status":
		all, err := app.MigrateStatus(ctx, cfg)
		if err != nil {
			return err
		}
		for _, m := range all {
			if m.AppliedAt == nil {
				fmt.Fprintf(stdout, "pending  %s\n", m.Name)
				continue
			}
			fmt.Fprintf(stdout, "applied  %s  %s\n", m.Name, m.AppliedAt.Format(time.RFC3339))
		}
		return nil
	default:
		return usageError("unknown migrate command %q", args[0])
	}
}

func usageError(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errUsage}, a...)...)
}

// report prints err as "cohivela: <code>: <message>" on stderr and, with
// --json, also as a cohivela.error.v1 document on stdout, and returns its exit
// code. For an errs.Error the message is built from Op and Detail only, never
// from the cause chain, which may hold database text (GO-ERR-06).
func report(stdout, stderr io.Writer, asJSON bool, err error) int {
	var doc wire.Error
	code := ExitFailure
	var e *errs.Error
	switch {
	case errors.Is(err, errUsage):
		fmt.Fprintf(stderr, "cohivela: %s\n\n%s", err, Usage)
		doc, code = wire.NewError("usage", err.Error(), nil), ExitUsage
	case errors.As(err, &e):
		fmt.Fprintf(stderr, "cohivela: %s: %s\n", e.Kind, e.Message())
		doc, code = wire.FromErr(e), exitCode(e.Kind)
	default:
		fmt.Fprintln(stderr, "cohivela: internal: unexpected error")
		doc = wire.NewError("internal", "unexpected error", nil)
	}
	if asJSON {
		_ = json.NewEncoder(stdout).Encode(doc) // stdout is the caller's; a failed write leaves the exit code as the signal
	}
	return code
}

// exitCode is the single mapping from error kind to exit code (GO-CLI-02).
func exitCode(k errs.Kind) int {
	switch k {
	case errs.Invalid:
		return ExitUsage
	case errs.RevisionConflict, errs.IdempotencyConflict, errs.Conflict:
		return ExitConflict
	case errs.Forbidden:
		return ExitForbidden
	case errs.NotFound:
		return ExitNotFound
	case errs.Unauthenticated:
		return ExitUnauthenticated
	default: // errs.Unavailable and any unknown kind
		return ExitFailure
	}
}
