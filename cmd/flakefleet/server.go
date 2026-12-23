package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/afa000/flakefleet/internal/api"
	"github.com/afa000/flakefleet/internal/queue"
	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
	"github.com/afa000/flakefleet/internal/worker"
)

const queueName = "flakefleet.runs"

// The defaults match compose.yaml.
func databaseURL() string {
	return cmp.Or(os.Getenv("FLAKEFLEET_DATABASE_URL"), "postgres://flakefleet:flakefleet@127.0.0.1:5433/flakefleet")
}

func amqpURL() string {
	return cmp.Or(os.Getenv("FLAKEFLEET_AMQP_URL"), "amqp://flakefleet:flakefleet@127.0.0.1:5673/")
}

func runAPI(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("flakefleet api", flag.ContinueOnError)
	addr := flags.String("addr", "127.0.0.1:8090", "address to listen on; there is no login, so keep it local")
	if code, ok := parse(flags, args); !ok {
		return code
	}

	db, err := store.Open(ctx, databaseURL())
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		return fail(err)
	}

	go keepTrying(ctx, "dispatcher", func() error { return dispatchJobs(ctx, db) })

	mux := http.NewServeMux()
	mux.Handle("/", api.Handler(db, runner.CLI))
	mux.Handle("GET /metrics", metricsHandler(backlog{db}))
	server := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(shutdown)
	}()
	slog.Info("API listening", "address", "http://"+*addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return fail(err)
	}
	return exitClean
}

// dispatchJobs moves jobs from the outbox to RabbitMQ until something fails.
func dispatchJobs(ctx context.Context, db *store.Store) error {
	q, err := queue.Open(amqpURL(), queueName)
	if err != nil {
		return err
	}
	defer q.Close()
	for {
		sent, err := db.Dispatch(ctx, q.Publish)
		if err != nil {
			return err
		}
		if sent == 0 {
			if err := sleep(ctx, 500*time.Millisecond); err != nil {
				return err
			}
		}
	}
}

func runWorker(ctx context.Context, args []string) int {
	host, _ := os.Hostname()
	flags := flag.NewFlagSet("flakefleet worker", flag.ContinueOnError)
	name := flags.String("name", fmt.Sprintf("%s-%d", host, os.Getpid()), "name saved with each result")
	metrics := flags.String("metrics", "", "address to offer Prometheus metrics on, such as 127.0.0.1:9101 (default none)")
	if code, ok := parse(flags, args); !ok {
		return code
	}

	db, err := store.Open(ctx, databaseURL())
	if err != nil {
		return fail(err)
	}
	defer db.Close()

	seconds := newRunSeconds()
	if *metrics != "" {
		if err := serveMetrics(ctx, *metrics, metricsHandler(seconds)); err != nil {
			return fail(err)
		}
	}

	w := &worker.Worker{
		Name:  *name,
		Store: db,
		Execute: timed(seconds, func(ctx context.Context, cfg runner.Config) (runner.Result, error) {
			return runner.Run(ctx, runner.CLI, cfg)
		}),
		CheckDocker: func(ctx context.Context) error {
			_, err := runner.CLI(ctx, "version", "--format", "{{.Server.Version}}")
			return err
		},
		Log: slog.With("worker", *name),
	}
	go removeLeftovers(ctx, w.Log)
	keepTrying(ctx, "worker "+*name, func() error {
		q, err := queue.Open(amqpURL(), queueName)
		if err != nil {
			return err
		}
		defer q.Close()
		slog.Info("waiting for jobs", "worker", *name)
		return q.Consume(ctx, w.Handle)
	})
	return exitClean
}

// removeLeftovers looks for containers of killed workers now and every minute.
func removeLeftovers(ctx context.Context, log *slog.Logger) {
	for ctx.Err() == nil {
		removed, err := runner.RemoveExpired(ctx, runner.CLI)
		if err != nil && ctx.Err() == nil {
			log.Warn("could not remove every leftover container", "error", err)
		}
		if removed > 0 {
			log.Info("removed leftover containers", "count", removed)
		}
		sleep(ctx, time.Minute)
	}
}

// keepTrying restarts fn two seconds after each failure, until ctx ends. fn opens
// its own connection, so every attempt starts clean.
func keepTrying(ctx context.Context, name string, fn func() error) {
	for ctx.Err() == nil {
		err := fn()
		if ctx.Err() != nil {
			return
		}
		slog.Error(name+" stopped, trying again", "error", err)
		sleep(ctx, 2*time.Second)
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// parse reads the options. If ok is false, the program should exit with code.
func parse(flags *flag.FlagSet, args []string) (code int, ok bool) {
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return exitClean, false
	} else if err != nil {
		return exitError, false
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", flags.Arg(0))
		return exitError, false
	}
	return 0, true
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "flakefleet:", err)
	return exitError
}
