// Command cohivela is the command-line entry point for Cohivela.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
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

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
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

// runDoctor checks that Cohivela can reach its database.
// It never prints the database URL, because the URL contains a password.
func runDoctor(ctx context.Context, getenv func(string) string, stdout, stderr io.Writer) int {
	dbURL := getenv(envDatabaseURL)
	if dbURL == "" {
		fmt.Fprintf(stderr, "cohivela: %s is not set\n", envDatabaseURL)
		fmt.Fprint(stderr, usage)
		return exitUsage
	}

	// The real connection check arrives in T-001c.
	fmt.Fprintln(stderr, "cohivela: doctor: database check not implemented yet")
	return exitFailure
}
