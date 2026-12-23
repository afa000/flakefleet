// Package worker runs jobs and saves their results.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
)

// maxAttempts is how often a run may hit a system error before it is left as a
// dead letter for a person to look at.
const maxAttempts = 5

// backoff is how long to wait after a failed attempt: up to 5 seconds after the
// first, then 10, 20 and 40. Waiting longer each time gives a real problem time
// to clear.
//
// The random half is called jitter. Runs often fail together, and without it
// they would all come back together too.
func backoff(attempt int) time.Duration {
	longest := 5 * time.Second << attempt
	return longest/2 + rand.N(longest/2)
}

type Worker struct {
	Name    string
	Store   *store.Store
	Execute func(context.Context, runner.Config) (runner.Result, error)
	// CheckDocker reports whether Docker itself is working.
	CheckDocker func(context.Context) error
	Log         *slog.Logger

	beforeSave, afterSave func() // tests use these to stop at an exact moment
}

// Handle does one job. Returning nil means the job can be acknowledged, so it
// must happen only after the result, or the failed attempt and its retry, is
// safely in the database. Returning an error leaves the job unacknowledged, and
// RabbitMQ delivers it again.
//
// A crash can therefore repeat a job but never lose one. Repeats are harmless
// because a run accepts only one result, and an attempt only one failure.
func (w *Worker) Handle(ctx context.Context, job store.Job) error {
	log := w.Log.With("campaign", job.Campaign, "run", job.Run, "attempt", job.Attempt)

	campaign, needed, err := w.Store.Load(ctx, job)
	if errors.Is(err, store.ErrNotFound) {
		log.Warn("skipping a job that is not in the database")
		return nil
	} else if err != nil {
		return err
	}
	if !needed {
		log.Info("already dealt with, not running it again")
		return nil
	}

	result, err := w.Execute(ctx, runner.Config{
		Image: campaign.Image, Command: campaign.Command, Report: campaign.Report, Timeout: campaign.Timeout,
	})
	if err != nil {
		return err
	}
	if result.Outcome == runner.SystemError || result.Outcome == runner.NoResult {
		// If Docker is down here, the job is not to blame. Counting the attempt
		// would let one broken worker use up the whole campaign.
		if err := w.CheckDocker(ctx); err != nil {
			return fmt.Errorf("Docker is not available: %w", err)
		}
	}

	if w.beforeSave != nil {
		w.beforeSave()
	}
	var saved bool
	var wait time.Duration
	giveUp := job.Attempt+1 >= maxAttempts
	if !giveUp {
		wait = backoff(job.Attempt)
	}
	if result.Outcome == runner.SystemError {
		saved, err = w.Store.SaveFailure(ctx, job, w.Name, result.Detail, wait, giveUp)
	} else {
		saved, err = w.Store.SaveResult(ctx, job, w.Name, result)
	}
	if err != nil {
		return err
	}
	if w.afterSave != nil {
		w.afterSave()
	}
	switch {
	case !saved:
		log.Info("another worker saved this first, result ignored")
	case result.Outcome != runner.SystemError:
		log.Info("saved", "outcome", result.Outcome, "detail", result.Detail)
	case giveUp:
		log.Error("giving up on this run", "detail", result.Detail)
	default:
		log.Warn("will try again", "wait", wait.Round(time.Second), "detail", result.Detail)
	}
	return nil
}
