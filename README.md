# FlakeFleet

Runs a test suite many times and reports which tests fail only some of the time.

A flaky test passes and fails on the same code. Rerunning it once says little: a
test that fails 5% of the time usually passes. FlakeFleet repeats the whole suite
in fresh Docker containers, counts every result and shows how certain each
failure rate is.

**Status:** early. It runs on one machine, one run at a time. Next is spreading
runs over several workers without losing or double-counting any when a worker
crashes.

## Try it

You need Go 1.27 and a running Docker.

```sh
docker build -t flakefleet-sample sample
go run ./cmd/flakefleet -image flakefleet-sample -runs 100
```

The [sample suite](sample/test_sample.py) has tests with known failure rates, so
the output can be checked. One run of the command above:

```text
100 of 100 runs completed, 0 timed out, 0 system errors, in 1m19.4s

TEST                                FAILED    RATE     95% RANGE         VERDICT
test_sample.test_broken             100/100   100.0%   96.3% to 100.0%   ALWAYS FAILS
test_sample.test_flaky_20_percent   16/100    16.0%    10.1% to 24.4%    FLAKY
test_sample.test_flaky_5_percent    5/100     5.0%     2.2% to 11.2%     FLAKY
test_sample.test_stable             0/100     0.0%     0.0% to 3.7%      no failures seen
```

The flaky tests are random, so your numbers will differ. "No failures seen" is
not "stable": after 100 clean runs, a failure rate of up to about 3.7% is still
plausible.

## Use it on your own tests

Build an image with your code and its dependencies already installed, because
runs have no network access. The suite must write a JUnit XML report, which
pytest, Gradle, Maven and Vitest can all do. Anything after `--` replaces the
image's default command.

```sh
flakefleet -image my-tests -runs 200 -report /tmp/report.xml -- pytest --junitxml=/tmp/report.xml
```

| Option | Default | Meaning |
|---|---|---|
| `-image` | required | Docker image that contains the suite |
| `-runs` | `100` | How many times to run it |
| `-report` | `/tmp/report.xml` | Path of the report inside the container |
| `-timeout` | `10m` | Time limit for one run |

| Exit code | Meaning |
|---|---|
| 0 | Every run completed and no test failed |
| 1 | A test failed, or the suite timed out, at least once |
| 2 | Wrong usage, or some runs gave no usable result |

## How a run is judged

| What happened | Recorded as | Counts toward failure rates |
|---|---|---|
| The suite ran and wrote a report, with or without failing tests | completed | yes |
| The suite was still running at the time limit | timed out | no, shown separately |
| No container, no report, out of memory, or an exit code that contradicts the report | system error | no, shown separately |

A failed test is a result, not a problem to retry. Retrying until it passes would
hide what the tool is looking for.

## Limits

- Only run code you trust. Containers are limited to 1 CPU, 1 GB of memory and no
  network, but they are not a complete security boundary.
- The report must not already exist in the image, or an old one could be read.
- The 95% range is a Wilson score interval. It assumes runs are independent.

## Development

```sh
go vet ./...
go test ./...
```

The unit tests use a fake Docker, so they need no containers.
