// Command flakefleet runs a test suite many times and reports which tests fail
// only some of the time.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/afa000/flakefleet/internal/runner"
)

const (
	exitClean    = 0 // every run completed and no test failed
	exitFailures = 1 // a test failed or the suite timed out at least once
	exitError    = 2 // wrong usage, or a system problem spoiled some runs
)

const usage = `usage: flakefleet COMMAND [options]

commands:
  run      repeat a suite on this computer and print the results
  api      accept campaigns over HTTP and queue their runs
  worker   take queued runs and save their results
  bench    measure how long a campaign takes with 1, 2 and 4 workers

Use "flakefleet COMMAND -h" to see a command's options.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := dispatch(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func dispatch(ctx context.Context, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "run":
			return runLocal(ctx, runner.CLI, args[1:], os.Stdout, os.Stderr)
		case "api":
			return runAPI(ctx, args[1:])
		case "worker":
			return runWorker(ctx, args[1:])
		case "bench":
			return runBench(ctx, args[1:])
		}
	}
	fmt.Fprintln(os.Stderr, usage)
	return exitError
}
