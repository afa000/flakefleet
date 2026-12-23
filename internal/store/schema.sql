CREATE TABLE IF NOT EXISTS campaigns (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    image           text        NOT NULL,
    command         text[]      NOT NULL,
    report          text        NOT NULL,
    timeout_seconds integer     NOT NULL,
    runs            integer     NOT NULL CHECK (runs > 0),
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- One row per planned run, created with the campaign. The outcome stays NULL
-- until the run is finished, and it can be filled in only once. Runs that failed
-- every attempt end as 'system error': those rows are the dead letters.
CREATE TABLE IF NOT EXISTS runs (
    campaign_id bigint  NOT NULL REFERENCES campaigns (id),
    number      integer NOT NULL,
    outcome     text,
    detail      text,
    worker      text,
    finished_at timestamptz,
    PRIMARY KEY (campaign_id, number)
);

CREATE TABLE IF NOT EXISTS results (
    campaign_id bigint  NOT NULL,
    run_number  integer NOT NULL,
    test        text    NOT NULL,
    status      text    NOT NULL,
    FOREIGN KEY (campaign_id, run_number) REFERENCES runs (campaign_id, number)
);
CREATE INDEX IF NOT EXISTS results_by_run ON results (campaign_id, run_number);

-- Jobs that still have to be sent to RabbitMQ, now or later.
CREATE TABLE IF NOT EXISTS outbox (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    campaign_id bigint  NOT NULL,
    run_number  integer NOT NULL,
    FOREIGN KEY (campaign_id, run_number) REFERENCES runs (campaign_id, number)
);

-- Added for retries. Written this way so that older databases get them too.
ALTER TABLE runs   ADD COLUMN IF NOT EXISTS attempts   integer     NOT NULL DEFAULT 0; -- failed attempts so far
ALTER TABLE outbox ADD COLUMN IF NOT EXISTS attempt    integer     NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN IF NOT EXISTS send_after timestamptz NOT NULL DEFAULT now();
