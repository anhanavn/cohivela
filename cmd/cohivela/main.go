// Command cohivela is the command-line entry point for Cohivela.
//
// It only wires the process to the CLI adapter: signals, environment, standard
// streams and the exit code. Commands live in internal/adapter/cli.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/anhanavn/cohivela/internal/adapter/cli"
	"github.com/anhanavn/cohivela/internal/platform/config"
)

func main() {
	// Ctrl-C or SIGTERM cancels ctx, so in-flight work stops and deferred cleanup runs.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes the CLI and returns the process exit code. Its dependencies are
// parameters so tests can drive it without a real process or environment.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return cli.Run(ctx, config.Load(getenv), args, stdout, stderr)
}
