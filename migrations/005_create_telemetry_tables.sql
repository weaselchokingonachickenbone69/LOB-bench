-- Raw per-order latency samples. The highest-volume table in the platform.
CREATE TABLE IF NOT EXISTS latency_samples (
    time          TIMESTAMPTZ NOT NULL,
    contestant_id TEXT        NOT NULL,
    test_id       TEXT        NOT NULL,
    bot_id        TEXT        NOT NULL,
    bot_persona   TEXT        NOT NULL,
    latency_us    BIGINT      NOT NULL,
    order_type    TEXT        NOT NULL,
    correct       BOOLEAN     NOT NULL,
    timed_out     BOOLEAN     NOT NULL DEFAULT false,
    order_id      TEXT,
    sent_at_ns    BIGINT
);

-- Convert to a hypertable partitioned on time.
SELECT create_hypertable('latency_samples', 'time', if_not_exists => TRUE);

-- Query-pattern indexes (deduplication of at-least-once COPY replays happens at
-- query time via (sent_at_ns, bot_id, order_id)).
CREATE INDEX IF NOT EXISTS idx_latency_samples_time_contestant
    ON latency_samples (time, contestant_id);
CREATE INDEX IF NOT EXISTS idx_latency_samples_test
    ON latency_samples (test_id);
CREATE INDEX IF NOT EXISTS idx_latency_samples_contestant_persona
    ON latency_samples (contestant_id, bot_persona);
CREATE INDEX IF NOT EXISTS idx_latency_samples_contestant_time
    ON latency_samples (contestant_id, time DESC);
CREATE INDEX IF NOT EXISTS idx_latency_samples_test_time
    ON latency_samples (test_id, time DESC);

-- Per-window throughput samples.
CREATE TABLE IF NOT EXISTS tps_samples (
    time              TIMESTAMPTZ      NOT NULL,
    contestant_id     TEXT             NOT NULL,
    test_id           TEXT             NOT NULL,
    orders_per_second DOUBLE PRECISION NOT NULL,
    window_size_ms    INT              NOT NULL DEFAULT 1000
);

SELECT create_hypertable('tps_samples', 'time', if_not_exists => TRUE);

CREATE INDEX IF NOT EXISTS idx_tps_samples_time_contestant
    ON tps_samples (time, contestant_id);

-- Final per-test rollups, written when a test completes.
CREATE TABLE IF NOT EXISTS test_summaries (
    test_id            TEXT PRIMARY KEY,
    contestant_id      TEXT             NOT NULL,
    started_at         TIMESTAMPTZ      NOT NULL,
    ended_at           TIMESTAMPTZ,
    p50_latency_us     BIGINT,
    p90_latency_us     BIGINT,
    p99_latency_us     BIGINT,
    peak_tps           DOUBLE PRECISION,
    avg_tps            DOUBLE PRECISION,
    total_orders       BIGINT DEFAULT 0,
    correct_orders     BIGINT DEFAULT 0,
    timed_out_orders   BIGINT DEFAULT 0,
    correctness_rate   DOUBLE PRECISION,
    composite_score    DOUBLE PRECISION,
    status             TEXT NOT NULL DEFAULT 'running'
);

CREATE INDEX IF NOT EXISTS idx_test_summaries_contestant
    ON test_summaries (contestant_id);

-- Columnar compression + chunk sizing for the high-volume hypertable.
-- Wrapped so a missing capability never fails the whole migration run.
DO $$
BEGIN
  PERFORM set_chunk_time_interval('latency_samples', INTERVAL '1 hour');
  ALTER TABLE latency_samples SET (
    timescaledb.compress,
    timescaledb.compress_orderby = 'time DESC',
    timescaledb.compress_segmentby = 'contestant_id'
  );
  PERFORM add_compression_policy('latency_samples', INTERVAL '7 days');
EXCEPTION WHEN OTHERS THEN
  RAISE NOTICE 'compression setup skipped: %', SQLERRM;
END $$;

ANALYZE latency_samples;
