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
	id := create(t, db, 5)
	for i, r := range []runner.Result{
		{Outcome: runner.Completed, Cases: []junit.Case{{Name: "a", Status: junit.Passed}, {Name: "b", Status: junit.Skipped}}},
		{Outcome: runner.TimedOut},
		{Outcome: runner.NoResult, Detail: "bad bytes \xff\x00 from Docker"},
	} {
		if saved, err := db.SaveResult(t.Context(), store.Job{Campaign: id, Run: i + 1}, "w", r); err != nil || !saved {
			t.Fatalf("run %d: saved=%v err=%v", i+1, saved, err)
		}
	}
	if saved, err := db.SaveFailure(t.Context(), store.Job{Campaign: id, Run: 4}, "w", "bad bytes \xff\x00", 0, true); err != nil || !saved {
		t.Fatalf("saved=%v err=%v", saved, err)
	}
	sum, err := db.Summary(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Completed != 1 || sum.TimedOut != 1 || sum.NoResult != 1 || sum.SystemErrors != 1 ||
		sum.FailedAttempts != 1 || sum.Pending() != 1 || len(sum.Tests) != 2 {
		t.Errorf("unexpected summary %+v", sum)
	}
	if _, err := db.Summary(t.Context(), id+1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown campaign: got %v, want ErrNotFound", err)
	}
}

// dispatched sends everything that is due and returns it.
func dispatched(t *testing.T, db *store.Store) (jobs []store.Job) {
	t.Helper()
	if _, err := db.Dispatch(t.Context(), func(_ context.Context, due []store.Job) error { jobs = due; return nil }); err != nil {
		t.Fatal(err)
	}
	return jobs
}

func TestOneFailureSchedulesOneRetry(t *testing.T) {
	db, _ := testenv.Store(t)
	id := create(t, db, 1)
	first := dispatched(t, db)[0]

	var saves atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			saved, err := db.SaveFailure(t.Context(), first, "w", "no such image", 0, false)
			if err != nil {
				t.Error(err)
			}
			if saved {
				saves.Add(1)
			}
		})
	}
	wg.Wait()

	second := store.Job{Campaign: id, Run: 1, Attempt: 1}
	if jobs := dispatched(t, db); saves.Load() != 1 || len(jobs) != 1 || jobs[0] != second {
		t.Fatalf("%d saves succeeded and queued %v; want one retry, %v", saves.Load(), jobs, second)
	}
	for job, want := range map[store.Job]bool{first: false, second: true} {
		if _, needed, err := db.Load(t.Context(), job); err != nil || needed != want {
			t.Errorf("%+v: needed=%v err=%v, want needed=%v", job, needed, err, want)
		}
	}
}

func TestRetryWaitsForItsTime(t *testing.T) {
	db, _ := testenv.Store(t)
	create(t, db, 1)
	if _, err := db.SaveFailure(t.Context(), dispatched(t, db)[0], "w", "x", 500*time.Millisecond, false); err != nil {
		t.Fatal(err)
	}
	saved := time.Now()
	if jobs := dispatched(t, db); len(jobs) != 0 {
		t.Fatalf("sent %v before its time", jobs)
	}
	for len(dispatched(t, db)) == 0 {
		if time.Since(saved) > 10*time.Second {
			t.Fatal("the retry was never sent")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReplayQueuesEachDeadLetterOnce(t *testing.T) {
	db, _ := testenv.Store(t)
	id := create(t, db, 3)
	jobs := dispatched(t, db)
	for _, job := range jobs[:2] {
		if _, err := db.SaveFailure(t.Context(), job, "w", "no such image", 0, true); err != nil {
			t.Fatal(err)
		}
	}
	if dead, err := db.DeadLetters(t.Context(), id); err != nil || len(dead) != 2 || dead[1] != (store.DeadLetter{Run: 2, Attempts: 1, Worker: "w", Detail: "no such image"}) {
		t.Fatalf("dead letters %+v, err %v", dead, err)
	}

	var replayed atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			n, err := db.Replay(t.Context(), id)
			if err != nil {
				t.Error(err)
			}
			replayed.Add(int32(n))
		})
	}
	wg.Wait()

	again := dispatched(t, db)
	if replayed.Load() != 2 || len(again) != 2 || again[0] != (store.Job{Campaign: id, Run: 1, Attempt: 1}) {
		t.Fatalf("replayed %d and queued %v; want runs 1 and 2 once each", replayed.Load(), again)
	}
	// A late message about the attempt before the replay must change nothing.
	if saved, err := db.SaveFailure(t.Context(), jobs[0], "w", "late", 0, true); err != nil || saved {
		t.Errorf("an old attempt was saved after the replay (err %v)", err)
	}
	if _, err := db.Replay(t.Context(), id+1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown campaign: got %v, want ErrNotFound", err)
	}
}
