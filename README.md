# FlakeFleet

Runs a test suite many times and reports which tests fail only some of the time.

A flaky test passes and fails on the same code. Rerunning it once says little: a
test that fails 5% of the time usually passes. FlakeFleet repeats the whole suite
in fresh Docker containers, counts every result and shows how certain each
failure rate is.

It works in two ways: `flakefleet run` repeats a suite in a simple loop, and an API
with several workers shares the runs out and keeps the counts exact even if a
worker is killed.

**Status:** early. The workers must share one Docker, so for now they run on the
same computer. Retries for system errors are next.

## Try it

You need Go 1.27 and a running Docker.

```sh
docker build -t flakefleet-sample sample
go run ./cmd/flakefleet run -image flakefleet-sample -runs 100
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

## Use several workers

Start PostgreSQL and RabbitMQ, then the API and as many workers as you like, each
in its own terminal:

```sh
docker compose up -d --wait
go run ./cmd/flakefleet api
go run ./cmd/flakefleet worker -name w1
go run ./cmd/flakefleet worker -name w2
```

Start a campaign, then ask how it is going:

```sh
curl -X POST http://localhost:8090/campaigns -H "Content-Type: application/json" -d '{"image": "flakefleet-sample", "runs": 100}'
curl http://localhost:8090/campaigns/1
```

In PowerShell:

```powershell
Invoke-RestMethod http://localhost:8090/campaigns -Method Post -ContentType application/json -Body '{"image": "flakefleet-sample", "runs": 100}'
(Invoke-RestMethod http://localhost:8090/campaigns/1).tests | Format-Table
```

A campaign also accepts `command` (a list of strings), `report` and
`timeout_seconds`.

### How it stays correct

```text
POST /campaigns
      |
      v
  PostgreSQL: campaign + one row per run + outbox     (one transaction)
      |
      |  dispatcher: send, wait for RabbitMQ to confirm, then clear the outbox
      v
  RabbitMQ ----> worker 1, worker 2, ...
                    |  1. run the suite in a fresh container
                    |  2. save the result in PostgreSQL
                    |  3. acknowledge the job
```

| Failure | What happens |
|---|---|
| A worker dies before saving | RabbitMQ delivers the job again and another worker runs it |
| A worker dies after saving, before acknowledging | The job is delivered again, found to be saved already, and only acknowledged |
| Two workers finish the same run | The first result is kept and the second is ignored |
| RabbitMQ is down when a campaign starts | The jobs wait in the outbox and are sent when it returns |
| Docker stops working for a worker | The job is not acknowledged, so it is tried again |

A run may *execute* more than once, but only one result is ever *counted*. The
[worker tests](internal/worker/worker_test.go) check this by killing a real worker
process both before and after it saves.

## Use it on your own tests

Build an image with your code and its dependencies already installed, because
runs have no network access. The suite must write a JUnit XML report, which
pytest, Gradle, Maven and Vitest can all do. Anything after `--` replaces the
image's default command.

```sh
flakefleet run -image my-tests -runs 200 -report /tmp/report.xml -- pytest --junitxml=/tmp/report.xml
```

Options for `flakefleet run`:

| Option | Default | Meaning |
|---|---|---|
| `-image` | required | Docker image that contains the suite |
| `-runs` | `100` | How many times to run it |
| `-report` | `/tmp/report.xml` | Path of the report inside the container |
| `-timeout` | `10m` | Time limit for one run |

`flakefleet run` ends with one of these exit codes:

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
- The API has no login. It listens only on this computer by default; keep it there.
- A killed worker can leave its container behind. With no workers running, remove
  leftovers with `docker rm -f $(docker ps -aq --filter label=flakefleet)`.
- Jobs already sent to RabbitMQ are lost if its data volume is deleted.
- The report must not already exist in the image, or an old one could be read.
- The 95% range is a Wilson score interval. It assumes runs are independent.

## Development

```sh
go vet ./...
go test ./...
```

The tests that need PostgreSQL and RabbitMQ are skipped by default. To include
them:

```sh
docker compose up -d --wait
FLAKEFLEET_INTEGRATION=1 go test ./...
```

In PowerShell, set the variable first with `$env:FLAKEFLEET_INTEGRATION = 1`.
