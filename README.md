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
same computer.

## Try it

You need Go 1.27 and a running Docker.

```sh
docker build -t flakefleet-sample sample
go run ./cmd/flakefleet run -image flakefleet-sample -runs 100
```

The [sample suite](sample/test_sample.py) has tests with known failure rates, so
the output can be checked. One run of the command above:

```text
100 of 100 runs completed, 0 timed out, 0 without a result, 0 system errors, in 1m40.7s

TEST                                FAILED    RATE     95% RANGE         VERDICT
test_sample.test_broken             100/100   100.0%   96.3% to 100.0%   ALWAYS FAILS
test_sample.test_flaky_20_percent   24/100    24.0%    16.7% to 33.2%    FLAKY
test_sample.test_flaky_5_percent    6/100     6.0%     2.8% to 12.5%     FLAKY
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

### When Docker cannot run the suite

If a container cannot be created or started, the run is tried up to 5 times. The
waits grow from a few seconds to about half a minute and are partly random, so
runs that failed together do not all come back together. A run that fails all 5
attempts becomes a dead letter: it is set aside for you to look at.

List a campaign's dead letters, fix the cause, then replay them. A replay gives
each one more attempt.

```sh
curl http://localhost:8090/campaigns/1/dead-letters
curl -X POST http://localhost:8090/campaigns/1/replay -H "Content-Type: application/json"
```

In PowerShell:

```powershell
Invoke-RestMethod http://localhost:8090/campaigns/1/dead-letters
Invoke-RestMethod http://localhost:8090/campaigns/1/replay -Method Post -ContentType application/json
```

In a campaign's status, `system_errors` is the number of dead letters and
`failed_attempts` counts every failed attempt, including those a retry fixed.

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
                    |  2. save the result in PostgreSQL, or on a system error
                    |     put the next attempt in the outbox with a send time
                    |  3. acknowledge the job
```

| Failure | What happens |
|---|---|
| A worker dies before saving | RabbitMQ delivers the job again and another worker runs it |
| A worker dies after saving, before acknowledging | The job is delivered again, found to be saved already, and only acknowledged |
| Two workers finish the same run | The first result is kept and the second is ignored |
| RabbitMQ is down when a campaign starts | The jobs wait in the outbox and are sent when it returns |
| Docker stops working for a worker | The job is not acknowledged, so it is tried again. This does not use up an attempt |
| A worker dies after saving a failed attempt, before acknowledging | The job is delivered again, but that attempt is already recorded, so it is only acknowledged. One retry is scheduled, not two |
| A worker is killed and leaves its container running | Each container is labelled with the time by which its run must be over. Workers remove containers past that time |
| Someone replays the same dead letters twice | Each run is queued once |

A run may *execute* more than once, but only one result is ever *counted*. The
[worker tests](internal/worker/worker_test.go) check this by killing a real worker
process before and after it saves a result, and after it saves a failed attempt.

## How fast is it?

It depends on the suite. These are median times for one campaign, on one computer
(i7-12700K, 32 GB, Windows 11, Docker Desktop):

| Workers | CPU-heavy suite, 24 runs | Speedup | Very short suite, 40 runs | Speedup |
|---:|---:|---:|---:|---:|
| 1 | 53.2 s | 1.00x | 34.6 s | 1.00x |
| 2 | 27.9 s | 1.91x | 20.0 s | 1.73x |
| 4 | 15.2 s | 3.49x | 13.2 s | 2.63x |
| 8 | 9.4 s | 5.65x | 8.8 s | 3.93x |

One run takes about 2.2 s in the first suite and 0.9 s in the second. With 8
workers, each run costs roughly 0.9 s of extra worker time in both. That points to
a fixed cost per run, probably Docker creating and removing many containers at
once, so workers help most when the suite itself is slow.

The CPU-heavy suite was timed 5 times per row and the short one 3 times. To repeat
this, start the services and the API as above, but no workers, because the
benchmark starts its own:

```sh
go run ./cmd/flakefleet bench -workers "1,2,4,8" -runs 24 -rounds 5 -- pytest -q cpu_suite.py --junitxml=/tmp/report.xml
go run ./cmd/flakefleet bench -workers "1,2,4,8" -runs 40
```

In Git Bash on Windows, run `export MSYS_NO_PATHCONV=1` first. Otherwise it turns
`/tmp/report.xml` into a Windows path.

## Watch it work

Prometheus collects numbers from the API, the workers and RabbitMQ, and Grafana
draws them. This part needs Docker Desktop, because Prometheus runs in a container
and has to reach programs on your computer.

```sh
docker compose --profile monitoring up -d --wait
go run ./cmd/flakefleet api
go run ./cmd/flakefleet worker -name w1 -metrics 127.0.0.1:9101
go run ./cmd/flakefleet worker -name w2 -metrics 127.0.0.1:9102
```

Then open <http://localhost:3030/d/flakefleet>. It shows the runs left to do, dead
letters, the speed of each worker, how long runs take and the jobs waiting in
RabbitMQ. Prometheus looks for workers on ports 9101 to 9108.

## Use it on your own tests

Build an image with your code and its dependencies already installed, because
runs have no network access. The suite must write JUnit XML, either as one file or
as a folder of files. Many test tools can do this; pytest and Gradle have been
tried here. Anything after `--` replaces the image's default command.

```sh
flakefleet run -image my-tests -runs 200 -report /tmp/report.xml -- pytest --junitxml=/tmp/report.xml
flakefleet run -image my-tests -runs 200 -report /app/build/test-results/test -- ./gradlew --offline --no-daemon test --rerun
```

Gradle needs `--rerun`. Without it, Gradle skips tests that already passed while
the image was built and leaves the old reports in place. FlakeFleet notices
reports that are older than the run and records "no result" instead of counting
them.

Options for `flakefleet run`:

| Option | Default | Meaning |
|---|---|---|
| `-image` | required | Docker image that contains the suite |
| `-runs` | `100` | How many times to run it |
| `-report` | `/tmp/report.xml` | Report inside the container, or a folder. Every `.xml` file in a folder is read, including subfolders |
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
| The suite ran, but crashed, ran out of memory, wrote no readable report, left only an old one, or its exit code contradicts the report | no result | no, shown separately |
| Docker could not create or start the container | system error | no, shown separately |

Only system errors are retried, and only by the workers; `flakefleet run` just
reports them. A failed test is a result, and a suite that hangs or crashes might
do so only sometimes. Retrying those until they pass would hide what the tool is
looking for.

## Limits

- Only run code you trust. Containers are limited to 1 CPU, 1 GB of memory and no
  network, but they are not a complete security boundary.
- The API has no login. It listens only on this computer by default; keep it there.
- A killed worker leaves its container behind. The other workers remove it, but only
  one to two minutes after the run's time limit, because until then it might still
  be in use. `flakefleet run` does not remove leftovers itself.
- Jobs already sent to RabbitMQ are lost if its data volume is deleted.
- Retries are sent by the API program, so they wait while it is stopped.
- A job that crashes the worker program itself is not counted as a failed attempt,
  so it would be delivered again without limit.
- In a report folder, a class whose report is missing cannot be noticed if another
  test failed. That test then shows fewer runs than the others.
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
