package main

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
)

// Prometheus collects numbers by asking each program for its /metrics page every
// few seconds. Workers report what they do. The API reports what is left to do,
// which it reads from the database, so it is right even if every worker is dead.

// metricsHandler serves the given metrics as a page Prometheus can read.
func metricsHandler(metrics ...prometheus.Collector) http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics...)
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// newRunSeconds returns a histogram: it counts runs in groups by how long they took. The
// groups give the usual and the slowest times, and their total is the number of
// runs.
func newRunSeconds() *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "flakefleet_run_seconds",
		Help:    "Time to run the suite once, including creating and removing its container.",
		Buckets: []float64{0.5, 0.75, 1, 1.5, 2, 3, 5, 10, 30, 60, 300, 1800},
	}, []string{"outcome"})
}

// timed measures every run that execute finishes.
func timed(seconds *prometheus.HistogramVec, execute func(context.Context, runner.Config) (runner.Result, error)) func(context.Context, runner.Config) (runner.Result, error) {
	return func(ctx context.Context, cfg runner.Config) (runner.Result, error) {
		started := time.Now()
		result, err := execute(ctx, cfg)
		if err == nil {
			seconds.WithLabelValues(string(result.Outcome)).Observe(time.Since(started).Seconds())
		}
		return result, err
	}
}

// serveMetrics offers a worker's metrics until ctx ends.
func serveMetrics(ctx context.Context, addr string, handler http.Handler) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", handler)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	context.AfterFunc(ctx, func() { server.Close() })
	return nil
}

var (
	unfinishedRuns = prometheus.NewDesc("flakefleet_unfinished_runs", "Runs that have no result yet.", nil, nil)
	deadLetters    = prometheus.NewDesc("flakefleet_dead_letters", "Runs that failed every attempt.", nil, nil)
)

// backlog asks the database for its numbers each time Prometheus asks for them.
type backlog struct{ db *store.Store }

func (b backlog) Describe(ch chan<- *prometheus.Desc) {
	ch <- unfinishedRuns
	ch <- deadLetters
}

func (b backlog) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unfinished, dead, err := b.db.Backlog(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(unfinishedRuns, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(unfinishedRuns, prometheus.GaugeValue, float64(unfinished))
	ch <- prometheus.MustNewConstMetric(deadLetters, prometheus.GaugeValue, float64(dead))
}
