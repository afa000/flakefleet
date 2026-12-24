// Package runner executes a test suite once in a fresh Docker container.
package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/afa000/flakefleet/internal/junit"
)

type Outcome string

const (
	// Completed means the suite ran and reported results. Failing tests are
	// results too, so a run full of failures is still Completed.
	Completed Outcome = "completed"
	// TimedOut means the suite ran too long. It might be a real deadlock, so it
	// is reported separately from both test failures and system errors.
	TimedOut Outcome = "timed out"
	// NoResult means the suite ran but left nothing we can trust: it ran out of
	// memory, crashed or wrote no readable report. Like a timeout this may be the
	// suite's own fault, so it is reported and never retried.
	NoResult Outcome = "no result"
	// SystemError means Docker could not run the suite at all. That says nothing
	// about the tests, so trying again is safe.
	SystemError Outcome = "system error"
)

// expiresLabel is on every container and holds the time, in Unix seconds, after
// which no worker can still be using it. A killed worker cannot remove its
// container, and this is how others tell a leftover from one that is in use.
const expiresLabel = "flakefleet.expires"

// expiryMargin is added to a run's time limit, to leave time for creating the
// container, copying the report and removing the container.
const expiryMargin = time.Minute

type Result struct {
	Outcome Outcome
	Cases   []junit.Case // set only when Completed
	Detail  string       // why the run did not complete
}

type Config struct {
	Image   string
	Command []string // empty uses the image's default command
	Report  string   // JUnit XML report inside the container, or a folder of them
	Timeout time.Duration
}

// Docker runs one docker command and returns its standard output.
type Docker func(ctx context.Context, args ...string) ([]byte, error)

// CLI is the real Docker, called through its command-line tool.
func CLI(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// ResolveImage turns a tag into an image ID, so that every run in a campaign
// uses the same image even if the tag moves partway through.
func ResolveImage(ctx context.Context, docker Docker, image string) (string, error) {
	out, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Run executes the suite once. The error is non-nil only if ctx was cancelled;
// everything else that can go wrong is described by the Result.
func Run(ctx context.Context, docker Docker, cfg Config) (Result, error) {
	result := run(ctx, docker, cfg)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return result, nil
}

func run(ctx context.Context, docker Docker, cfg Config) Result {
	expires := time.Now().Add(cfg.Timeout + expiryMargin).Unix()
	create := []string{"create", "--label", "flakefleet", "--label", fmt.Sprintf("%s=%d", expiresLabel, expires), "--network", "none", "--memory", "1g", "--cpus", "1", "--pids-limit", "512", cfg.Image}
	out, err := docker(ctx, append(create, cfg.Command...)...)
	if err != nil {
		return systemError(err)
	}
	id := strings.TrimSpace(string(out))

	// Remove the container even if ctx was cancelled.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		docker(cleanup, "rm", "--force", "--volumes", id)
	}()

	timed, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	// The error is not used on its own: "docker start" fails both when a test
	// fails and when Docker does. Inspecting the container tells them apart.
	_, startErr := docker(timed, "start", "--attach", id)
	if errors.Is(timed.Err(), context.DeadlineExceeded) {
		return Result{Outcome: TimedOut, Detail: fmt.Sprintf("still running after %s", cfg.Timeout)}
	}

	out, err = docker(ctx, "inspect", "--format", "{{.State.Status}} {{.State.OOMKilled}} {{.State.ExitCode}} {{.State.StartedAt}}", id)
	if err != nil {
		return systemError(err)
	}
	var status string
	var outOfMemory bool
	var exitCode int
	var startedAt string
	if _, err := fmt.Sscan(string(out), &status, &outOfMemory, &exitCode, &startedAt); err != nil {
		return systemError(fmt.Errorf("read container state %q: %w", out, err))
	}
	started, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		return systemError(fmt.Errorf("read container start time: %w", err))
	}
	if status != "exited" {
		return systemError(fmt.Errorf("container is %q instead of exited: %w", status, startErr))
	}
	if outOfMemory {
		return noResult(errors.New("container ran out of memory"))
	}

	archive, err := docker(ctx, "cp", id+":"+cfg.Report, "-")
	if err != nil {
		return noResult(fmt.Errorf("no report (suite exit code %d): %w", exitCode, err))
	}
	cases, err := readReports(archive, started)
	if err != nil {
		return noResult(fmt.Errorf("suite exit code %d: %w", exitCode, err))
	}
	if exitCode != 0 && !anyFailed(cases) {
		return noResult(fmt.Errorf("suite exit code %d, but the report shows no failed test", exitCode))
	}
	return Result{Outcome: Completed, Cases: cases}
}

// RemoveExpired removes containers left behind by killed workers and returns how
// many it removed. It carries on if one cannot be removed, for example because
// another worker is removing it at the same moment.
func RemoveExpired(ctx context.Context, docker Docker) (removed int, err error) {
	out, err := docker(ctx, "ps", "--all", "--filter", "label="+expiresLabel, "--format", `{{.ID}} {{.Label "`+expiresLabel+`"}}`)
	if err != nil {
		return 0, err
	}
	var problems []error
	for line := range strings.Lines(string(out)) {
		var id string
		var expires int64
		if _, err := fmt.Sscan(line, &id, &expires); err != nil {
			problems = append(problems, fmt.Errorf("read container %q: %w", line, err))
			continue
		}
		if time.Now().Unix() <= expires {
			continue // a worker may still be using it
		}
		if _, err := docker(ctx, "rm", "--force", "--volumes", id); err != nil {
			problems = append(problems, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(problems...)
}

// readReports reads the tar archive that "docker cp" writes. It holds either one
// report or a folder, because Gradle and Maven write one report per test class.
// In a folder, every .xml file must be a readable report: skipping a damaged one
// could hide a failure.
//
// A report from before the run started must have come with the image. Build tools
// such as Gradle skip tests that already ran and leave their old reports in place,
// which would look like a perfect run every time.
func readReports(archive []byte, started time.Time) ([]junit.Case, error) {
	var all []junit.Case
	found := false
	r := tar.NewReader(bytes.NewReader(archive))
	for first := true; ; first = false {
		file, err := r.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("read report archive: %w", err)
		}
		// The first entry is what -report names, so a file there may have any name.
		if file.Typeflag != tar.TypeReg || !first && !strings.HasSuffix(file.Name, ".xml") {
			continue
		}
		found = true
		// The archive may hold whole seconds only, so compare whole seconds.
		if file.ModTime.Before(started.Truncate(time.Second)) {
			return nil, fmt.Errorf("%s is older than this run: the tests did not run again, or the report came with the image", file.Name)
		}
		cases, err := junit.Parse(r)
		if err != nil && !errors.Is(err, junit.ErrNoTests) {
			return nil, fmt.Errorf("%s: %w", file.Name, err)
		}
		all = append(all, cases...)
	}
	if !found {
		return nil, errors.New("there is no report file at that path")
	}
	if len(all) == 0 {
		return nil, junit.ErrNoTests
	}
	return junit.Merge(all), nil
}

func anyFailed(cases []junit.Case) bool {
	for _, c := range cases {
		if c.Status == junit.Failed {
			return true
		}
	}
	return false
}

func noResult(err error) Result {
	return Result{Outcome: NoResult, Detail: err.Error()}
}

func systemError(err error) Result {
	return Result{Outcome: SystemError, Detail: err.Error()}
}
