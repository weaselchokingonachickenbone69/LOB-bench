// Package storage persists telemetry to TimescaleDB and Redis.
package storage

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LatencySample is one row destined for latency_samples.
type LatencySample struct {
	Time         time.Time
	ContestantID string
	TestID       string
	BotID        string
	BotPersona   string
	LatencyUs    int64
	OrderType    string
	Correct      bool
	TimedOut     bool
	OrderID      string
	SentAtNs     int64
}

// TimescaleWriter synchronously batch-inserts telemetry rows using PostgreSQL
// COPY so callers only commit Kafka offsets once rows are persisted.
type TimescaleWriter struct {
	pool      *pgxpool.Pool
	batchSize int
	dropped   atomic.Int64
	logger    *slog.Logger
	insertFn  func(context.Context, []LatencySample) error // overridable in tests
}

// NewTimescaleWriter constructs a synchronous COPY writer.
func NewTimescaleWriter(pool *pgxpool.Pool, batchSize int, logger *slog.Logger) *TimescaleWriter {
	w := &TimescaleWriter{
		pool:      pool,
		batchSize: batchSize,
		logger:    logger,
	}
	w.insertFn = w.copyFrom
	return w
}

// WriteBatch synchronously persists samples to TimescaleDB via CopyFrom before
// returning. If an error occurs, Dropped is incremented by the unwritten sample
// count and the error is returned so callers do not advance Kafka offsets.
func (w *TimescaleWriter) WriteBatch(ctx context.Context, samples []LatencySample) error {
	if len(samples) == 0 {
		return nil
	}
	fn := w.insertFn
	if fn == nil {
		fn = w.copyFrom
	}

	step := w.batchSize
	if step <= 0 || step >= len(samples) {
		if err := fn(ctx, samples); err != nil {
			w.dropped.Add(int64(len(samples)))
			return err
		}
		return nil
	}

	for start := 0; start < len(samples); start += step {
		end := start + step
		if end > len(samples) {
			end = len(samples)
		}
		if err := fn(ctx, samples[start:end]); err != nil {
			w.dropped.Add(int64(len(samples) - start))
			return err
		}
	}
	return nil
}

// Dropped returns the number of samples that failed persistence.
func (w *TimescaleWriter) Dropped() int64 { return w.dropped.Load() }

func (w *TimescaleWriter) copyFrom(ctx context.Context, samples []LatencySample) error {
	if len(samples) == 0 || w.pool == nil {
		return nil
	}
	rows := pgx.CopyFromSlice(len(samples), func(i int) ([]any, error) {
		s := samples[i]
		return []any{s.Time, s.ContestantID, s.TestID, s.BotID, s.BotPersona,
			s.LatencyUs, s.OrderType, s.Correct, s.TimedOut, s.OrderID, s.SentAtNs}, nil
	})
	_, err := w.pool.CopyFrom(ctx, pgx.Identifier{"latency_samples"},
		[]string{"time", "contestant_id", "test_id", "bot_id", "bot_persona",
			"latency_us", "order_type", "correct", "timed_out", "order_id", "sent_at_ns"}, rows)
	if err != nil {
		if w.logger != nil {
			w.logger.Warn("timescale copy failed", "error", err, "n", len(samples))
		}
		return err
	}
	return nil
}
