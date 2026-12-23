package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
	"github.com/afa000/flakefleet/internal/testenv"
)

func TestWorkerMetricsCountFinishedRuns(t *testing.T) {
	seconds := newRunSeconds()
	for _, r := range []struct {
		outcome runner.Outcome
		err     error
	}{{runner.Completed, nil}, {runner.Completed, nil}, {runner.TimedOut, nil}, {"", errors.New("stopped by the user")}} {
		timed(seconds, func(context.Context, runner.Config) (runner.Result, error) {
			return runner.Result{Outcome: r.outcome}, r.err
		})(t.Context(), runner.Config{})
	}
	expectMetrics(t, seconds, `flakefleet_run_seconds_count{outcome="completed"} 2`, `flakefleet_run_seconds_count{outcome="timed out"} 1`)
}

func TestAPIMetricsShowTheBacklog(t *testing.T) {
	db, _ := testenv.Store(t)
	id, err := db.CreateCampaign(t.Context(), store.Campaign{Image: "x", Report: "/r.xml", Runs: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveFailure(t.Context(), store.Job{Campaign: id, Run: 1}, "w", "x", 0, true); err != nil {
		t.Fatal(err)
	}
	expectMetrics(t, backlog{db}, "flakefleet_unfinished_runs 3", "flakefleet_dead_letters 1")
}

func expectMetrics(t *testing.T, metrics prometheus.Collector, want ...string) {
	t.Helper()
	w := httptest.NewRecorder()
	metricsHandler(metrics).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range want {
		if !strings.Contains(w.Body.String(), line+"\n") {
			t.Errorf("missing %q in:\n%s", line, w.Body)
		}
	}
}
