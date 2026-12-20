package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/trade-eval/telemetry-ingester/metrics"
	"github.com/trade-eval/telemetry-ingester/model"
	"github.com/trade-eval/telemetry-ingester/shadowbook"
	"github.com/trade-eval/telemetry-ingester/storage"
)

// Pipeline wires reorder -> validate -> aggregate -> persist.
type Pipeline struct {
	validator *shadowbook.CorrectnessValidator
	registry  *metrics.Registry
	timescale *storage.TimescaleWriter
	redis     *storage.RedisMetricsWriter
	logger    *slog.Logger
}

// NewPipeline constructs the pipeline.
func NewPipeline(tw *storage.TimescaleWriter, rw *storage.RedisMetricsWriter, logger *slog.Logger) *Pipeline {
	return &Pipeline{
		validator: shadowbook.NewCorrectnessValidator(),
		registry:  metrics.NewRegistry(),
		timescale: tw,
		redis:     rw,
		logger:    logger,
	}
}

// ProcessBatch validates and records a sequence-ordered batch, then
// synchronously persists raw samples to TimescaleDB before returning.
func (p *Pipeline) ProcessBatch(events []model.TelemetryEvent) error {
	byContestant := make(map[string][]model.TelemetryEvent)
	for _, e := range events {
		byContestant[e.ContestantID] = append(byContestant[e.ContestantID], e)
	}
	samples := make([]storage.LatencySample, 0, len(events))
	for contestantID, evs := range byContestant {
		results := p.validator.ValidateBatch(evs)
		for i, e := range evs {
			agg := p.registry.GetForTest(contestantID, e.TestID)
			agg.ProcessEvent(e, results[i])
			eventsProcessed.Inc()
			if results[i].Correct {
				eventsCorrect.Inc()
			}
			samples = append(samples, storage.LatencySample{
				Time:         time.Unix(0, e.SentAtNs),
				ContestantID: e.ContestantID,
				TestID:       e.TestID,
				BotID:        e.BotID,
				BotPersona:   e.BotPersona,
				LatencyUs:    e.LatencyUs,
				OrderType:    e.OrderType,
				Correct:      results[i].Correct,
				TimedOut:     e.TimedOut,
				OrderID:      e.OrderID,
				SentAtNs:     e.SentAtNs,
			})
		}
	}
	if len(samples) == 0 || p.timescale == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.timescale.WriteBatch(ctx, samples); err != nil {
		if p.logger != nil {
			p.logger.Error("write telemetry batch failed", "error", err, "samples", len(samples))
		}
		return err
	}
	return nil
}

// RunPublishers advances windows and flushes Redis metrics every second.
func (p *Pipeline) RunPublishers(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.registry.AdvanceAll()
			for _, snap := range p.registry.Snapshots() {
				_ = p.redis.PublishSnapshot(ctx, snap)
			}
		}
	}
}
