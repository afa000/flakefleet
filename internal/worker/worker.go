// Package worker runs jobs and saves their results.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
)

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
// must happen only after the result is safely in the database. Returning an error
// leaves the job unacknowledged, and RabbitMQ delivers it again.
//
// A crash can therefore repeat a job but never lose one. Repeats are harmless
// because a run accepts only one result.
func (w *Worker) Handle(ctx context.Context, job store.Job) error {
	log := w.Log.With("campaign", job.Campaign, "run", job.Run)

	campaign, done, err := w.Store.Load(ctx, job)
	if errors.Is(err, store.ErrNotFound) {
		log.Warn("skipping a job that is not in the database")
		return nil
	} else if err != nil {
		return err
	}
	if done {
		log.Info("already saved, not running it again")
		return nil
	}

	result, err := w.Execute(ctx, runner.Config{
		Image: campaign.Image, Command: campaign.Command, Report: campaign.Report, Timeout: campaign.Timeout,
	})
	if err != nil {
		return err
	}
	if result.Outcome == runner.SystemError {
		// If Docker is down here, the job deserves another try. Saving the error
		// would let one broken worker use up the whole campaign.
		if err := w.CheckDocker(ctx); err != nil {
			return fmt.Errorf("Docker is not available: %w", err)
		}
	}

	if w.beforeSave != nil {
		w.beforeSave()
	}
	saved, err := w.Store.SaveResult(ctx, job, w.Name, result)
	if err != nil {
		return err
	}
	if w.afterSave != nil {
		w.afterSave()
	}
	if !saved {
		log.Info("another worker saved this run first, result ignored")
		return nil
	}
	log.Info("saved", "outcome", result.Outcome, "detail", result.Detail)
	return nil
}
