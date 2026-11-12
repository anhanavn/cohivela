// Package cli is the command-line adapter: it parses commands, calls
// internal/app, formats results on stdout and reports errors on stderr with
// the exit codes of architecture/06-interfaces.md §6.1.
//
// It never touches the database directly and never prints a configuration
// value, because connection URLs contain credentials.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/errs"
)

// Exit codes (architecture/06-interfaces.md §6.1). Scripts rely on these
// values, so a released code never changes meaning.
const (
	ExitOK        = 0 // success
	ExitFailure   = 1 // unavailable or an unexpected error
	ExitUsage     = 2 // usage or configuration error, including invalid
	ExitConflict  = 3 // revision_conflict, idempotency_conflict, conflict
	ExitForbidden = 4 // forbidden
	ExitNotFound  = 5 // not_found
)

// Usage is the help text printed for -h and for usage errors.
const Usage = `usage: cohivela <command>
commands:
	doctor		check that Cohivela can reach its database
	migrate up	apply pending database migrations (owner role)
	migrate status	list migrations and whether each is applied
`

// doctorTimeout bounds the whole doctor check so an unreachable host never hangs the CLI.
const doctorTimeout = 5 * time.Second

// errUsage marks a command line that cannot be run; it prints with the code "usage".
var errUsage = errors.New("usage")

// Run executes one command and returns the process exit code. It writes only
// to stdout and stderr, so tests drive it without a process.
func Run(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, Usage)
		return ExitUsage
	}
	var err error
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, Usage)
		return ExitOK
	case "doctor":
		err = doctor(ctx, cfg, args[1:], stdout)
	case "migrate":
		err = migrate(ctx, cfg, args[1:], stdout)
	default:
		err = usageError("unknown command %q", args[0])
	}
	if err != nil {
		return report(stderr, err)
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

// report prints err as "cohivela: <code>: <message>" and returns its exit
// code. For an errs.Error the message is built from Op and Detail only, never
// from the cause chain, which may hold database text (GO-ERR-06).
func report(stderr io.Writer, err error) int {
	if errors.Is(err, errUsage) {
		fmt.Fprintf(stderr, "cohivela: %s\n\n%s", err, Usage)
		return ExitUsage
	}
	var e *errs.Error
	if !errors.As(err, &e) {
		fmt.Fprintln(stderr, "cohivela: internal: unexpected error")
		return ExitFailure
	}
	fmt.Fprintf(stderr, "cohivela: %s: %s\n", e.Kind, message(e))
	return exitCode(e.Kind)
}

// message renders "op (key=value ...)" with keys in sorted order.
func message(e *errs.Error) string {
	if len(e.Detail) == 0 {
		return e.Op
	}
	keys := make([]string, 0, len(e.Detail))
	for k := range e.Detail {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, len(keys))
	for i, k := range keys {
		pairs[i] = k + "=" + e.Detail[k]
	}
	return e.Op + " (" + strings.Join(pairs, " ") + ")"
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
	default: // errs.Unavailable and any unknown kind
		return ExitFailure
	}
}
