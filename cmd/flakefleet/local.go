package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/stats"
)

// If this many runs in a row give no result, the setup is probably broken and
// carrying on would only repeat the same message.
const maxUselessRunsInARow = 3

func runLocal(ctx context.Context, docker runner.Docker, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("flakefleet run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	image := flags.String("image", "", "Docker image that contains the test suite (required)")
	runs := flags.Int("runs", 100, "how many times to run the suite")
	report := flags.String("report", "/tmp/report.xml", "JUnit XML report inside the container, or a folder of reports")
	timeout := flags.Duration("timeout", 10*time.Minute, "time limit for one run")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: flakefleet run -image IMAGE [options] [-- COMMAND...]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitClean
		}
		return exitError
	}
	if *image == "" || *runs < 1 || *timeout <= 0 {
		fmt.Fprintln(stderr, "flakefleet: -image is required, and -runs and -timeout must be positive")
		return exitError
	}

	imageID, err := runner.ResolveImage(ctx, docker, *image)
	if err != nil {
		fmt.Fprintln(stderr, "flakefleet:", err)
		return exitError
	}
	cfg := runner.Config{Image: imageID, Command: flags.Args(), Report: *report, Timeout: *timeout}

	tally := stats.Tally{}
	outcomes := map[runner.Outcome]int{}
	started := time.Now()
	uselessInARow := 0
	for i := 1; i <= *runs; i++ {
		result, err := runner.Run(ctx, docker, cfg)
		if err != nil {
			fmt.Fprintf(stderr, "stopped during run %d of %d\n", i, *runs)
			break
		}
		outcomes[result.Outcome]++
		if result.Outcome == runner.Completed {
			tally.Add(result.Cases)
		} else {
			fmt.Fprintf(stderr, "run %d: %s: %s\n", i, result.Outcome, result.Detail)
		}

		if result.Outcome == runner.Completed || result.Outcome == runner.TimedOut {
			uselessInARow = 0
		} else if uselessInARow++; uselessInARow == maxUselessRunsInARow {
			fmt.Fprintf(stderr, "stopping after %d runs in a row without a result\n", uselessInARow)
			break
		}
	}

	fmt.Fprintf(stdout, "%d of %d runs completed, %d timed out, %d without a result, %d system errors, in %s\n",
		outcomes[runner.Completed], *runs, outcomes[runner.TimedOut], outcomes[runner.NoResult], outcomes[runner.SystemError],
		time.Since(started).Round(100*time.Millisecond))
	failed := printTests(stdout, tally.Tests())

	switch {
	case outcomes[runner.Completed]+outcomes[runner.TimedOut] < *runs:
		return exitError
	case failed || outcomes[runner.TimedOut] > 0:
		return exitFailures
	default:
		return exitClean
	}
}

// printTests writes the results table and reports whether any test failed.
func printTests(out io.Writer, tests []stats.Test) (failed bool) {
	if len(tests) == 0 {
		return false
	}
	fmt.Fprintln(out)
	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "TEST\tFAILED\tRATE\t95% RANGE\tVERDICT")
	for _, t := range tests {
		failed = failed || t.Failed > 0
		if t.Runs() == 0 {
			fmt.Fprintf(w, "%s\t-\t-\t-\t%s\n", t.Name, t.Verdict())
			continue
		}
		low, high := stats.Wilson(t.Failed, t.Runs())
		fmt.Fprintf(w, "%s\t%d/%d\t%.1f%%\t%.1f%% to %.1f%%\t%s\n",
			t.Name, t.Failed, t.Runs(), 100*t.Rate(), 100*low, 100*high, t.Verdict())
	}
	w.Flush()
	return failed
}
