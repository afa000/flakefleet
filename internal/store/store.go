// Package store keeps campaigns, runs and results in PostgreSQL. It is the
// source of truth: RabbitMQ only says which work to try next.
package store

import (
	"context"
	_ "embed"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/afa000/flakefleet/internal/junit"
	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/stats"
)

//go:embed schema.sql
var schema string

var ErrNotFound = errors.New("campaign or run not found")

// Campaign is one request to run a suite many times.
type Campaign struct {
	ID      int64
	Image   string
	Command []string
	Report  string
	Timeout time.Duration
	Runs    int
}

// Job names one attempt at one run of one campaign. It is the message sent to
// workers. Campaign and Run are the key that stops a run from being counted
// twice. Attempt starts at 0 and stops one failure from being counted twice.
type Job struct {
	Campaign int64 `json:"campaign"`
	Run      int   `json:"run"`
	Attempt  int   `json:"attempt"`
}

// Summary is the current state of a campaign.
type Summary struct {
	Campaign
	Completed, TimedOut, NoResult, SystemErrors int
	FailedAttempts                              int // includes the ones that a retry fixed
	Tests                                       []stats.Test
}

// Pending is the number of runs without a saved result.
func (s Summary) Pending() int {
	return s.Runs - s.Completed - s.TimedOut - s.NoResult - s.SystemErrors
}

// DeadLetter is a run that failed every attempt and waits for a person.
type DeadLetter struct {
	Run      int
	Attempts int
	Worker   string // the last one to try
	Detail   string // what went wrong the last time
}

type Store struct{ db *pgxpool.Pool }

func Open(ctx context.Context, url string) (*Store, error) {
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() { s.db.Close() }

// Migrate creates any missing tables.
func (s *Store) Migrate(ctx context.Context) error {
	_, err := s.db.Exec(ctx, schema)
	return err
}

// CreateCampaign saves the campaign, its runs and the jobs to send in one
// transaction. Either all of them exist afterwards or none do, so a crash cannot
// leave a campaign whose jobs were never queued.
func (s *Store) CreateCampaign(ctx context.Context, c Campaign) (id int64, err error) {
	if c.Command == nil {
		c.Command = []string{}
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO campaigns (image, command, report, timeout_seconds, runs)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			c.Image, c.Command, c.Report, int(c.Timeout.Seconds()), c.Runs).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO runs (campaign_id, number)
			SELECT $1, generate_series(1, $2::int)`, id, c.Runs); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO outbox (campaign_id, run_number)
			SELECT campaign_id, number FROM runs WHERE campaign_id = $1 ORDER BY number`, id)
		return err
	})
	return id, err
}

// Dispatch takes up to 100 jobs that are due from the outbox, passes them to
// publish and removes them only if publish succeeds. A crash in between sends the same jobs
// again later, which is safe because SaveResult ignores repeats.
//
// SKIP LOCKED lets several dispatchers work at once without taking the same rows.
func (s *Store) Dispatch(ctx context.Context, publish func(context.Context, []Job) error) (sent int, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, campaign_id, run_number, attempt FROM outbox
			WHERE send_after <= now()
			ORDER BY id LIMIT 100 FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return err
		}
		var ids []int64
		var jobs []Job
		var id int64
		var job Job
		if _, err := pgx.ForEachRow(rows, []any{&id, &job.Campaign, &job.Run, &job.Attempt}, func() error {
			ids, jobs = append(ids, id), append(jobs, job)
			return nil
		}); err != nil || len(jobs) == 0 {
			return err
		}
		if err := publish(ctx, jobs); err != nil {
			return err
		}
		sent = len(jobs)
		_, err = tx.Exec(ctx, `DELETE FROM outbox WHERE id = ANY($1)`, ids)
		return err
	})
	return sent, err
}

// Load returns the campaign a job belongs to, and whether the job is still
// needed. It is not if the run is finished or this attempt already failed.
func (s *Store) Load(ctx context.Context, job Job) (c Campaign, needed bool, err error) {
	var seconds int
	err = s.db.QueryRow(ctx, `
		SELECT c.id, c.image, c.command, c.report, c.timeout_seconds, c.runs,
			r.outcome IS NULL AND r.attempts = $3
		FROM campaigns c JOIN runs r ON r.campaign_id = c.id
		WHERE c.id = $1 AND r.number = $2`, job.Campaign, job.Run, job.Attempt).
		Scan(&c.ID, &c.Image, &c.Command, &c.Report, &seconds, &c.Runs, &needed)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	c.Timeout = time.Duration(seconds) * time.Second
	return c, needed, err
}

// SaveResult records the result of one run, once. It returns false, and changes
// nothing, if that run already has a result.
//
// If two workers save the same run together, the UPDATE makes the second wait for
// the first. It then finds that outcome is no longer NULL and matches no row.
func (s *Store) SaveResult(ctx context.Context, job Job, worker string, r runner.Result) (saved bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs SET outcome = $3, detail = $4, worker = $5, finished_at = now()
			WHERE campaign_id = $1 AND number = $2 AND outcome IS NULL`,
			job.Campaign, job.Run, string(r.Outcome), cleanText(r.Detail), worker)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		tests, statuses := make([]string, len(r.Cases)), make([]string, len(r.Cases))
		for i, c := range r.Cases {
			tests[i], statuses[i] = c.Name, string(c.Status)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO results (campaign_id, run_number, test, status)
			SELECT $1, $2, * FROM unnest($3::text[], $4::text[])`,
			job.Campaign, job.Run, tests, statuses); err != nil {
			return err
		}
		saved = true
		return nil
	})
	return saved && err == nil, err
}

// SaveFailure records that one attempt could not run the suite. It then either
// schedules the next attempt after wait or, if giveUp is set, finishes the run as
// a dead letter. Like SaveResult it works once: it returns false, and changes
// nothing, if this attempt was already recorded or the run is finished.
//
// The failure and the next job are saved in one transaction, so a crash can
// neither lose the retry nor schedule it twice.
func (s *Store) SaveFailure(ctx context.Context, job Job, worker, detail string, wait time.Duration, giveUp bool) (saved bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE runs SET attempts = attempts + 1, detail = $4, worker = $5
			WHERE campaign_id = $1 AND number = $2 AND attempts = $3 AND outcome IS NULL`,
			job.Campaign, job.Run, job.Attempt, cleanText(detail), worker)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if giveUp {
			_, err = tx.Exec(ctx, `
				UPDATE runs SET outcome = $3, finished_at = now()
				WHERE campaign_id = $1 AND number = $2`,
				job.Campaign, job.Run, string(runner.SystemError))
		} else {
			_, err = tx.Exec(ctx, `
				INSERT INTO outbox (campaign_id, run_number, attempt, send_after)
				VALUES ($1, $2, $3, now() + make_interval(secs => $4))`,
				job.Campaign, job.Run, job.Attempt+1, wait.Seconds())
		}
		saved = err == nil
		return err
	})
	return saved && err == nil, err
}

// DeadLetters lists the runs of a campaign that failed every attempt.
func (s *Store) DeadLetters(ctx context.Context, campaign int64) ([]DeadLetter, error) {
	if err := s.checkExists(ctx, campaign); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT number, attempts, worker, detail FROM runs
		WHERE campaign_id = $1 AND outcome = $2 ORDER BY number`,
		campaign, string(runner.SystemError))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[DeadLetter])
}

// Replay gives every dead letter of a campaign one more attempt and returns how
// many there were. Reopening the runs and queueing their jobs is one statement,
// so asking twice at the same moment still queues each run once.
//
// The attempt number keeps counting up. If it restarted at 0, an old message for
// attempt 0 could be mistaken for the new one.
func (s *Store) Replay(ctx context.Context, campaign int64) (replayed int, err error) {
	if err := s.checkExists(ctx, campaign); err != nil {
		return 0, err
	}
	tag, err := s.db.Exec(ctx, `
		WITH reopened AS (
			UPDATE runs SET outcome = NULL, finished_at = NULL
			WHERE campaign_id = $1 AND outcome = $2
			RETURNING campaign_id, number, attempts
		)
		INSERT INTO outbox (campaign_id, run_number, attempt)
		SELECT campaign_id, number, attempts FROM reopened ORDER BY number`,
		campaign, string(runner.SystemError))
	return int(tag.RowsAffected()), err
}

func (s *Store) checkExists(ctx context.Context, campaign int64) error {
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM campaigns WHERE id = $1)`, campaign).Scan(&exists)
	if err == nil && !exists {
		err = ErrNotFound
	}
	return err
}

// Backlog counts the unfinished runs and the dead letters of all campaigns.
func (s *Store) Backlog(ctx context.Context) (unfinished, dead int, err error) {
	err = s.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE outcome IS NULL), count(*) FILTER (WHERE outcome = $1) FROM runs`,
		string(runner.SystemError)).Scan(&unfinished, &dead)
	return unfinished, dead, err
}

// cleanText removes bytes PostgreSQL cannot store as text. Without this, odd
// output from Docker could make a result impossible to save.
func cleanText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", "")
}

// Summary adds up a campaign's saved results. Both queries see the same moment
// in time, so the test counts always match the number of completed runs.
func (s *Store) Summary(ctx context.Context, id int64) (Summary, error) {
	var sum Summary
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.db, opts, func(tx pgx.Tx) error {
		var seconds int
		err := tx.QueryRow(ctx, `
			SELECT c.id, c.image, c.command, c.report, c.timeout_seconds, c.runs,
				count(*) FILTER (WHERE r.outcome = $2),
				count(*) FILTER (WHERE r.outcome = $3),
				count(*) FILTER (WHERE r.outcome = $4),
				count(*) FILTER (WHERE r.outcome = $5),
				sum(r.attempts)
			FROM campaigns c JOIN runs r ON r.campaign_id = c.id
			WHERE c.id = $1 GROUP BY c.id`,
			id, string(runner.Completed), string(runner.TimedOut), string(runner.NoResult), string(runner.SystemError)).
			Scan(&sum.ID, &sum.Image, &sum.Command, &sum.Report, &seconds, &sum.Runs,
				&sum.Completed, &sum.TimedOut, &sum.NoResult, &sum.SystemErrors, &sum.FailedAttempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		sum.Timeout = time.Duration(seconds) * time.Second

		rows, err := tx.Query(ctx, `
			SELECT test,
				count(*) FILTER (WHERE status = $2),
				count(*) FILTER (WHERE status = $3),
				count(*) FILTER (WHERE status = $4)
			FROM results WHERE campaign_id = $1 GROUP BY test`,
			id, string(junit.Passed), string(junit.Failed), string(junit.Skipped))
		if err != nil {
			return err
		}
		sum.Tests, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (t stats.Test, err error) {
			err = row.Scan(&t.Name, &t.Passed, &t.Failed, &t.Skipped)
			return t, err
		})
		stats.Sort(sum.Tests)
		return err
	})
	return sum, err
}
