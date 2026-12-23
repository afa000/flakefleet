package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/afa000/flakefleet/internal/queue"
)

// bench times the same campaign with different numbers of worker processes.
type bench struct {
	url     string
	queue   *queue.Queue
	image   string
	command []string
	runs    int
}

func runBench(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("flakefleet bench", flag.ContinueOnError)
	url := flags.String("api", "http://127.0.0.1:8090", "address of a running flakefleet api")
	image := flags.String("image", "flakefleet-sample", "Docker image that contains the test suite")
	runs := flags.Int("runs", 40, "runs in each campaign")
	rounds := flags.Int("rounds", 3, "how often to time each number of workers")
	workers := flags.String("workers", "1,2,4", "numbers of workers to compare")
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: flakefleet bench [options] [-- COMMAND...]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitClean
	} else if err != nil {
		return exitError
	}
	counts, err := parseCounts(*workers)
	if err != nil {
		return fail(err)
	}
	if *runs < 1 || *rounds < 1 {
		return fail(errors.New("-runs and -rounds must be positive"))
	}

	q, err := queue.Open(amqpURL(), queueName)
	if err != nil {
		return fail(err)
	}
	defer q.Close()
	if waiting, others, err := q.Status(); err != nil {
		return fail(err)
	} else if waiting > 0 || others > 0 {
		return fail(fmt.Errorf("%d jobs are waiting and %d workers are running; they would spoil the times", waiting, others))
	}

	b := bench{*url, q, *image, flags.Args(), *runs}
	times := map[int][]time.Duration{}
	for round := range *rounds {
		// Every other round goes backwards. If the computer slowly gets faster or
		// slower, that then affects all worker counts alike.
		order := slices.Clone(counts)
		if round%2 == 1 {
			slices.Reverse(order)
		}
		for _, n := range order {
			took, err := b.time(ctx, n)
			if err != nil {
				return fail(err)
			}
			times[n] = append(times[n], took)
			fmt.Fprintf(os.Stderr, "round %d, %d workers: %s\n", round+1, n, took.Round(100*time.Millisecond))
		}
	}
	printBench(os.Stdout, counts, times)
	return exitClean
}

func parseCounts(list string) (counts []int, err error) {
	for text := range strings.SplitSeq(list, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("-workers: %q is not a positive number", text)
		}
		counts = append(counts, n)
	}
	slices.Sort(counts)
	return slices.Compact(counts), nil
}

// time starts n workers, then measures from submitting a campaign until its last
// result is saved. Starting the workers is not part of the time.
func (b bench) time(ctx context.Context, n int) (time.Duration, error) {
	program, err := os.Executable()
	if err != nil {
		return 0, err
	}
	stopping, stop := context.WithCancel(ctx) // stop kills the workers
	var started []*exec.Cmd
	defer func() {
		stop()
		for _, cmd := range started {
			cmd.Wait()
		}
		b.waitForWorkers(ctx, 0)
	}()
	for i := range n {
		cmd := exec.CommandContext(stopping, program, "worker", "-name", fmt.Sprintf("bench-%d", i+1), "-metrics", fmt.Sprintf("127.0.0.1:%d", 9101+i))
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		started = append(started, cmd)
	}
	if err := b.waitForWorkers(ctx, n); err != nil {
		return 0, err
	}

	begin := time.Now()
	body, err := json.Marshal(map[string]any{"image": b.image, "command": b.command, "runs": b.runs})
	if err != nil {
		return 0, err
	}
	var campaign struct{ ID, Pending, Completed int }
	if err := b.call(ctx, "POST", "/campaigns", body, &campaign); err != nil {
		return 0, err
	}
	path := fmt.Sprintf("/campaigns/%d", campaign.ID)
	for campaign.Pending = b.runs; campaign.Pending > 0; {
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return 0, err
		}
		if err := b.call(ctx, "GET", path, nil, &campaign); err != nil {
			return 0, err
		}
	}
	took := time.Since(begin)
	if campaign.Completed != b.runs {
		return 0, fmt.Errorf("only %d of %d runs completed, see %s%s", campaign.Completed, b.runs, b.url, path)
	}
	return took, sleep(ctx, 500*time.Millisecond) // lets the last job be acknowledged
}

func (b bench) waitForWorkers(ctx context.Context, want int) error {
	for range 100 {
		if _, workers, err := b.queue.Status(); err != nil || workers == want {
			return err
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("there were not %d workers after 20 seconds", want)
}

func (b bench) call(ctx context.Context, method, path string, body []byte, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, b.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(message))
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

// printBench compares every number of workers with the smallest one.
func printBench(out io.Writer, counts []int, times map[int][]time.Duration) {
	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "WORKERS\tMEDIAN\tFASTEST\tSLOWEST\tSPEEDUP\tOF IDEAL")
	base := median(times[counts[0]])
	for _, n := range counts {
		speedup := base.Seconds() / median(times[n]).Seconds()
		ideal := float64(n) / float64(counts[0])
		fmt.Fprintf(w, "%d\t%.1fs\t%.1fs\t%.1fs\t%.2fx\t%.0f%%\n", n,
			median(times[n]).Seconds(), slices.Min(times[n]).Seconds(), slices.Max(times[n]).Seconds(), speedup, 100*speedup/ideal)
	}
	w.Flush()
}

// median is the middle value. Unlike the average, one odd round barely moves it.
func median(times []time.Duration) time.Duration {
	sorted := slices.Sorted(slices.Values(times))
	middle := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return (sorted[middle-1] + sorted[middle]) / 2
	}
	return sorted[middle]
}
