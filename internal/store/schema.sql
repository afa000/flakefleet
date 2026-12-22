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
-- until a worker saves a result, and it can be filled in only once.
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

-- Jobs that still have to be sent to RabbitMQ.
CREATE TABLE IF NOT EXISTS outbox (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    campaign_id bigint  NOT NULL,
    run_number  integer NOT NULL,
    FOREIGN KEY (campaign_id, run_number) REFERENCES runs (campaign_id, number)
);
