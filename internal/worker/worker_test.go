package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afa000/flakefleet/internal/junit"
	"github.com/afa000/flakefleet/internal/queue"
	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
	"github.com/afa000/flakefleet/internal/testenv"
)

const holding = "worker is holding"

// TestMain lets this test program also act as the worker process that gets
// killed. The kill tests start a second copy of it with VICTIM_HOLD set.
func TestMain(m *testing.M) {
	if os.Getenv("VICTIM_HOLD") != "" {
		if err := victim(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

// victim takes one job, stops at the requested moment and waits to be killed.
func victim() error {
	ctx := context.Background()
	db, err := store.Open(ctx, os.Getenv("VICTIM_DB"))
	if err != nil {
		return err
	}
	q, err := queue.Open(os.Getenv("VICTIM_AMQP"), os.Getenv("VICTIM_QUEUE"))
	if err != nil {
		return err
	}
	w := newWorker(db, "victim", nil)
	hold := func() {
		fmt.Println(holding)
		time.Sleep(time.Hour)
	}
	switch os.Getenv("VICTIM_HOLD") {
	case "before save":
		w.beforeSave = hold
	case "after save":
		w.afterSave = hold
	case "after saving a failure":
		w.Execute = cannotRun
		w.afterSave = hold
	}
	return q.Consume(ctx, w.Handle)
}

// cannotRun acts like Docker refusing to start the suite.
func cannotRun(context.Context, runner.Config) (runner.Result, error) {
	return runner.Result{Outcome: runner.SystemError, Detail: "no such image"}, nil
}

// newWorker returns a worker whose suite always has one failing and one passing
// test, so any lost or repeated run shows up in the counts.
func newWorker(db *store.Store, name string, executed *atomic.Int32) *Worker {
	return &Worker{
		Name:  name,
		Store: db,
		Execute: func(context.Context, runner.Config) (runner.Result, error) {
			if executed != nil {
				executed.Add(1)
			}
			return runner.Result{Outcome: runner.Completed, Cases: []junit.Case{
				{Name: "bad", Status: junit.Failed}, {Name: "good", Status: junit.Passed},
			}}, nil
		},
		CheckDocker: func(context.Context) error { return nil },
		Log:         slog.New(slog.DiscardHandler),
	}
}

func TestCountsAreExactAfterAWorkerIsKilled(t *testing.T) {
	const runs = 20
	for _, c := range []struct {
		hold string
		// How many runs the surviving worker has to execute. A run that was
		// saved before the kill must not be executed again.
		executed int32
	}{
		{"before save", runs},
		{"after save", runs - 1},
	} {
		t.Run(c.hold, func(t *testing.T) {
			db, dbURL := testenv.Store(t)
			amqpURL, queueName := testenv.AMQP(t)
			q, err := queue.Open(amqpURL, queueName)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			id, err := db.CreateCampaign(t.Context(), store.Campaign{Image: "x", Report: "/r.xml", Timeout: time.Minute, Runs: runs})
			if err != nil {
				t.Fatal(err)
			}
			if sent, err := db.Dispatch(t.Context(), q.Publish); err != nil || sent != runs {
				t.Fatalf("sent %d jobs, err %v", sent, err)
			}

			killWorkerWhileHolding(t, "VICTIM_HOLD="+c.hold, "VICTIM_DB="+dbURL, "VICTIM_AMQP="+amqpURL, "VICTIM_QUEUE="+queueName)

			// A second worker handles everything that is left, including the job
			// the killed worker never acknowledged.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var executed atomic.Int32
			survivor := newWorker(db, "survivor", &executed)
			handled := 0
			err = q.Consume(ctx, func(ctx context.Context, job store.Job) error {
				err := survivor.Handle(ctx, job)
				if handled++; handled == runs {
					cancel()
				}
				return err
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the survivor handled %d of %d jobs: %v", handled, runs, err)
			}

			sum, err := db.Summary(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if sum.Completed != runs || len(sum.Tests) != 2 || sum.Tests[0].Failed != runs || sum.Tests[1].Passed != runs {
				t.Errorf("counts are wrong after the kill: %+v", sum)
			}
			if executed.Load() != c.executed {
				t.Errorf("the survivor executed %d runs, want %d", executed.Load(), c.executed)
			}
		})
	}
}

// killWorkerWhileHolding starts a worker process, waits until it stops at the
// chosen moment, then kills it without giving it a chance to clean up.
func killWorkerWhileHolding(t *testing.T, env ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0])
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	cmd.Process.Kill()
	cmd.Wait()
	if strings.TrimSpace(line) != holding {
		t.Fatalf("worker process said %q (%v), want %q", line, err, holding)
	}
}

// oneRun creates a campaign with a single run and returns its first job.
func oneRun(t *testing.T, db *store.Store) store.Job {
	t.Helper()
	id, err := db.CreateCampaign(t.Context(), store.Campaign{Image: "x", Report: "/r.xml", Timeout: time.Minute, Runs: 1})
	if err != nil {
		t.Fatal(err)
	}
	return store.Job{Campaign: id, Run: 1}
}

// A worker dies after saving a failed attempt and its retry, but before
// acknowledging. The job is delivered again, and must not be run early or
// schedule a second retry.
func TestRetryIsScheduledOnceAfterAWorkerIsKilled(t *testing.T) {
	db, dbURL := testenv.Store(t)
	amqpURL, queueName := testenv.AMQP(t)
	q, err := queue.Open(amqpURL, queueName)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	job := oneRun(t, db)
	if _, err := db.Dispatch(t.Context(), q.Publish); err != nil {
		t.Fatal(err)
	}
	killWorkerWhileHolding(t, "VICTIM_HOLD=after saving a failure", "VICTIM_DB="+dbURL, "VICTIM_AMQP="+amqpURL, "VICTIM_QUEUE="+queueName)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var executed atomic.Int32
	survivor := newWorker(db, "survivor", &executed)
	err = q.Consume(ctx, func(ctx context.Context, again store.Job) error {
		defer cancel()
		if again != job {
			t.Errorf("got %+v, want the unacknowledged %+v", again, job)
		}
		return survivor.Handle(ctx, again)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the job was not delivered again: %v", err)
	}
	sum, err := db.Summary(t.Context(), job.Campaign)
	if err != nil {
		t.Fatal(err)
	}
	if executed.Load() != 0 || sum.FailedAttempts != 1 || sum.Pending() != 1 {
		t.Errorf("executed %d times, summary %+v; want one failed attempt waiting for its retry", executed.Load(), sum)
	}
}

func TestARunThatAlwaysFailsBecomesADeadLetterAndCanBeReplayed(t *testing.T) {
	db, _ := testenv.Store(t)
	job := oneRun(t, db)
	w := newWorker(db, "w", nil)
	fixed := w.Execute
	w.Execute = cannotRun

	for ; job.Attempt < maxAttempts; job.Attempt++ {
		if dead, err := db.DeadLetters(t.Context(), job.Campaign); err != nil || len(dead) != 0 {
			t.Fatalf("given up after %d attempts, want %d (err %v)", job.Attempt, maxAttempts, err)
		}
		if err := w.Handle(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	dead, err := db.DeadLetters(t.Context(), job.Campaign)
	if err != nil || len(dead) != 1 || dead[0].Attempts != maxAttempts || dead[0].Detail != "no such image" {
		t.Fatalf("dead letters %+v, err %v; want one", dead, err)
	}

	// Replaying before the problem is fixed gives one more attempt each time. The
	// attempt number grows without limit, and that must not break anything.
	for range 40 {
		if n, err := db.Replay(t.Context(), job.Campaign); err != nil || n != 1 {
			t.Fatalf("replayed %d, err %v", n, err)
		}
		if err := w.Handle(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		job.Attempt++
	}

	// Someone repairs the problem and replays the run.
	w.Execute = fixed
	if n, err := db.Replay(t.Context(), job.Campaign); err != nil || n != 1 {
		t.Fatalf("replayed %d, err %v", n, err)
	}
	if err := w.Handle(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if sum, err := db.Summary(t.Context(), job.Campaign); err != nil || sum.Completed != 1 || sum.SystemErrors != 0 || sum.FailedAttempts != job.Attempt {
		t.Errorf("after the replay: %+v, err %v", sum, err)
	}
}

// A suite that crashed might crash only sometimes. A retry would hide that.
func TestASuiteWithoutAResultIsNotRetried(t *testing.T) {
	db, _ := testenv.Store(t)
	job := oneRun(t, db)
	w := newWorker(db, "w", nil)
	w.Execute = func(context.Context, runner.Config) (runner.Result, error) {
		return runner.Result{Outcome: runner.NoResult, Detail: "container ran out of memory"}, nil
	}
	if err := w.Handle(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if sum, err := db.Summary(t.Context(), job.Campaign); err != nil || sum.NoResult != 1 || sum.FailedAttempts != 0 {
		t.Errorf("got %+v, err %v; want it saved after one attempt", sum, err)
	}
}

func TestNothingIsSavedWhileDockerIsDown(t *testing.T) {
	db, _ := testenv.Store(t)
	job := oneRun(t, db)
	w := newWorker(db, "w", nil)
	w.CheckDocker = func(context.Context) error { return errors.New("daemon is down") }
	for _, outcome := range []runner.Outcome{runner.SystemError, runner.NoResult} {
		w.Execute = func(context.Context, runner.Config) (runner.Result, error) {
			return runner.Result{Outcome: outcome}, nil
		}
		if err := w.Handle(t.Context(), job); err == nil {
			t.Errorf("%s: the job must not be acknowledged", outcome)
		}
		if sum, err := db.Summary(t.Context(), job.Campaign); err != nil || sum.Pending() != 1 || sum.FailedAttempts != 0 {
			t.Errorf("%s: want nothing saved, got %+v, err %v", outcome, sum, err)
		}
	}
}

func TestBackoffGrowsAndVaries(t *testing.T) {
	for attempt, longest := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
		seen := map[time.Duration]bool{}
		for range 100 {
			wait := backoff(attempt)
			if wait < longest/2 || wait >= longest {
				t.Fatalf("attempt %d: waited %s, want from %s to %s", attempt, wait, longest/2, longest)
			}
			seen[wait] = true
		}
		if len(seen) < 2 {
			t.Errorf("attempt %d: the wait never varies", attempt)
		}
	}
}

func TestUnknownJobIsDropped(t *testing.T) {
	db, _ := testenv.Store(t)
	if err := newWorker(db, "w", nil).Handle(t.Context(), store.Job{Campaign: 99, Run: 1}); err != nil {
		t.Errorf("got %v, want nil so that the job is acknowledged", err)
	}
}
