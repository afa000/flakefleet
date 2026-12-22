package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afa000/flakefleet/internal/junit"
	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
	"github.com/afa000/flakefleet/internal/testenv"
)

func create(t *testing.T, db *store.Store, runs int) int64 {
	t.Helper()
	id, err := db.CreateCampaign(t.Context(), store.Campaign{Image: "x", Report: "/r.xml", Timeout: time.Minute, Runs: runs})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOneResultPerRunWhenWorkersSaveTogether(t *testing.T) {
	db, _ := testenv.Store(t)
	id := create(t, db, 1)
	result := runner.Result{Outcome: runner.Completed, Cases: []junit.Case{{Name: "a", Status: junit.Failed}}}

	var saves atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			saved, err := db.SaveResult(t.Context(), store.Job{Campaign: id, Run: 1}, "w", result)
			if err != nil {
				t.Error(err)
			}
			if saved {
				saves.Add(1)
			}
		})
	}
	wg.Wait()

	sum, err := db.Summary(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if saves.Load() != 1 || sum.Completed != 1 || len(sum.Tests) != 1 || sum.Tests[0].Failed != 1 {
		t.Errorf("%d saves succeeded, summary %+v; want exactly one result", saves.Load(), sum)
	}
}

func TestJobsStayInTheOutboxUntilPublished(t *testing.T) {
	db, _ := testenv.Store(t)
	create(t, db, 3)

	down := errors.New("RabbitMQ is down")
	if _, err := db.Dispatch(t.Context(), func(context.Context, []store.Job) error { return down }); !errors.Is(err, down) {
		t.Fatalf("got %v, want the publish error", err)
	}
	var got []store.Job
	publish := func(_ context.Context, jobs []store.Job) error { got = append(got, jobs...); return nil }
	for range 2 { // the second call must find nothing left
		if _, err := db.Dispatch(t.Context(), publish); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 3 || got[0].Run != 1 || got[2].Run != 3 {
		t.Errorf("published %v, want runs 1 to 3 once each", got)
	}
}

func TestTwoDispatchersTakeDifferentJobs(t *testing.T) {
	db, _ := testenv.Store(t)
	create(t, db, 150) // more than one batch
	seen := map[store.Job]int{}
	record := func(jobs []store.Job) {
		for _, j := range jobs {
			seen[j]++
		}
	}
	_, err := db.Dispatch(t.Context(), func(ctx context.Context, first []store.Job) error {
		record(first)
		// The first dispatcher still holds its batch while the second one works.
		_, err := db.Dispatch(ctx, func(_ context.Context, second []store.Job) error { record(second); return nil })
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 150 {
		t.Errorf("saw %d different jobs, want 150", len(seen))
	}
	for job, n := range seen {
		if n != 1 {
			t.Errorf("%v was sent %d times", job, n)
		}
	}
}

func TestSummaryKeepsOutcomesApart(t *testing.T) {
	db, _ := testenv.Store(t)
	id := create(t, db, 4)
	for i, r := range []runner.Result{
		{Outcome: runner.Completed, Cases: []junit.Case{{Name: "a", Status: junit.Passed}, {Name: "b", Status: junit.Skipped}}},
		{Outcome: runner.TimedOut},
		{Outcome: runner.SystemError, Detail: "bad bytes \xff\x00 from Docker"},
	} {
		if saved, err := db.SaveResult(t.Context(), store.Job{Campaign: id, Run: i + 1}, "w", r); err != nil || !saved {
			t.Fatalf("run %d: saved=%v err=%v", i+1, saved, err)
		}
	}
	sum, err := db.Summary(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Completed != 1 || sum.TimedOut != 1 || sum.SystemErrors != 1 || sum.Pending() != 1 || len(sum.Tests) != 2 {
		t.Errorf("unexpected summary %+v", sum)
	}
	if _, err := db.Summary(t.Context(), id+1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown campaign: got %v, want ErrNotFound", err)
	}
}
