// Command cohivela is the command-line entry point for Cohivela.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/anhanavn/cohivela/internal/platform/postgres"
)

// Exit codes. Scripts and operators rely on these values, so they never change meaning.
const (
	exitOK      = 0 // success
	exitFailure = 1 // runtime failure, e.g. the database is unreachable
	exitUsage   = 2 // usage or configuration error, e.g. unknown command or missing setting
)

const usage = `usage: cohivela <command>
commands:
	doctor	check that Cohivela can reach its database
`

// envDatabaseURL names the environment variable that holds the database connection URL.
const envDatabaseURL = "COHIVELA_DATABASE_URL"

// doctorTimeout bounds the whole doctor check so an unreachable host never hangs the CLI.
const doctorTimeout = 5 * time.Second

func main() {
	// Ctrl-C or SIGTERM cancels ctx, so in-flight work stops and deferred cleanup runs.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes the CLI and returns the process exit code.
// Its dependencies are parameters so tests can drive it without a real process or environment.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}

	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return exitOK
	case "doctor":
		return runDoctor(ctx, getenv, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "cohivela: unknown command %q\n\n", args[0])
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
}

// runDoctor checks that Cohivela can reach its database and reports the server version.
// It never prints the database URL, because the URL contains a password.
func runDoctor(ctx context.Context, getenv func(string) string, stdout, stderr io.Writer) int {
	dbURL := getenv(envDatabaseURL)
	if dbURL == "" {
		fmt.Fprintf(stderr, "cohivela: %s is not set\n", envDatabaseURL)
		fmt.Fprint(stderr, usage)
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()

	pool, err := postgres.Open(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(stderr, "cohivela: postgres: %v\n", err)
		if errors.Is(err, postgres.ErrInvalidConfig) {
			return exitUsage
		}
		return exitFailure
	}
	defer pool.Close()

	version, err := postgres.ServerVersion(ctx, pool)
	if err != nil {
		fmt.Fprintf(stderr, "cohivela: postgres: %v\n", err)
		return exitFailure
	}

	fmt.Fprintf(stdout, "postgres: ok (server_version=%s)\n", version)
	return exitOK
}
