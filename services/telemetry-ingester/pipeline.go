package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/trade-eval/telemetry-ingester/metrics"
	"github.com/trade-eval/telemetry-ingester/model"
	"github.com/trade-eval/telemetry-ingester/shadowbook"
	"github.com/trade-eval/telemetry-ingester/storage"
)

// Pipeline wires reorder -> validate -> persist -> aggregate + checkpoint.
type Pipeline struct {
	mu        sync.Mutex
	validator *shadowbook.CorrectnessValidator
	registry  *metrics.Registry
	timescale *storage.TimescaleWriter
	redis     *storage.RedisMetricsWriter
	logger    *slog.Logger
	lastSeq   map[shadowbook.BookKey]int64
	hydrated  map[shadowbook.BookKey]bool
}

// NewPipeline constructs the pipeline.
func NewPipeline(tw *storage.TimescaleWriter, rw *storage.RedisMetricsWriter, logger *slog.Logger) *Pipeline {
	return &Pipeline{
		validator: shadowbook.NewCorrectnessValidator(),
		registry:  metrics.NewRegistry(),
		timescale: tw,
		redis:     rw,
		logger:    logger,
		lastSeq:   make(map[shadowbook.BookKey]int64),
		hydrated:  make(map[shadowbook.BookKey]bool),
	}
}

func (p *Pipeline) hydrateKey(ctx context.Context, key shadowbook.BookKey) {
	if p.hydrated[key] {
		return
	}
	p.hydrated[key] = true
	if p.redis == nil || key.TestID == "" {
		return
	}
	minAsk, maxBid, prices, found, err := p.redis.LoadShadowFacts(ctx, key.TestID)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("load shadow facts failed", "test_id", key.TestID, "error", err)
		}
	} else if found {
		book := p.validator.GetOrCreateBook(key)
		book.HydrateFacts(minAsk, maxBid, prices)
	}
	co, ct, hv, total, valid, matched, err := p.redis.LoadAggregatorCheckpoint(ctx, key.ContestantID, key.TestID)
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("load aggregator checkpoint failed", "test_id", key.TestID, "error", err)
		}
	} else if matched {
		if agg := p.registry.GetForTest(key.ContestantID, key.TestID); agg != nil {
			agg.Hydrate(co, ct, hv, total, valid)
		}
	}
}

// ProcessBatch validates a sequence-ordered batch, persists raw samples to
// TimescaleDB BEFORE mutating aggregator counters or lastSeq cursors, and
// checkpoints new ShadowBook liquidity facts to Redis for crash recovery.
func (p *Pipeline) ProcessBatch(events []model.TelemetryEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	byKey := make(map[shadowbook.BookKey][]model.TelemetryEvent)
	hasCorrectness := make(map[shadowbook.BookKey]bool)
	for _, e := range events {
		k := shadowbook.BookKey{ContestantID: e.ContestantID, TestID: e.TestID}
		// Only apply monotonic sequence dedup to the serialized correctness
		// phase. In concurrent PhaseLoad, slow orders (>100ms) and timeouts
		// (5000ms) legitimately arrive in later batches with sequence numbers
		// lower than already-flushed fast orders.
		if e.Phase == model.PhaseCorrectness && e.SequenceNumber > 0 && e.SequenceNumber <= p.lastSeq[k] {
			continue // skip duplicate correctness replay
		}
		byKey[k] = append(byKey[k], e)
		if e.Phase == model.PhaseCorrectness {
			hasCorrectness[k] = true
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	type validatedGroup struct {
		events  []model.TelemetryEvent
		results []model.ValidationResult
		maxSeq  int64
		prev    *shadowbook.OrderBook // snapshot for rollback on DB write error
		hadPrev bool
	}

	hydrateCtx, hydrateCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer hydrateCancel()

	groups := make(map[shadowbook.BookKey]validatedGroup, len(byKey))
	samples := make([]storage.LatencySample, 0, len(events))
	for key, evs := range byKey {
		p.hydrateKey(hydrateCtx, key)
		var prev *shadowbook.OrderBook
		hadPrev := false
		if hasCorrectness[key] {
			if existing := p.validator.GetBook(key); existing != nil {
				prev = existing.Clone()
				hadPrev = true
			}
		}
		results := p.validator.ValidateBatch(evs)
		var maxSeq int64
		for i, e := range evs {
			if e.Phase == model.PhaseCorrectness && e.SequenceNumber > maxSeq {
				maxSeq = e.SequenceNumber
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
		groups[key] = validatedGroup{
			events:  evs,
			results: results,
			maxSeq:  maxSeq,
			prev:    prev,
			hadPrev: hadPrev,
		}
	}

	// Persist raw samples BEFORE updating aggregators or sequence cursors.
	if len(samples) > 0 && p.timescale != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := p.timescale.WriteBatch(ctx, samples)
		cancel()
		if err != nil {
			// Roll back correctness-phase books so the retry produces exact verdicts.
			for key, g := range groups {
				if hasCorrectness[key] {
					if g.hadPrev {
						p.validator.RestoreBook(key, g.prev)
					} else {
						p.validator.RestoreBook(key, nil)
					}
				}
			}
			if p.logger != nil {
				p.logger.Error("write telemetry batch failed", "error", err, "samples", len(samples))
			}
			return err
		}
	}

	// Write succeeded: commit lastSeq, aggregator metrics, and ShadowBook facts.
	ckptCtx, ckptCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer ckptCancel()
	for key, g := range groups {
		if g.maxSeq > p.lastSeq[key] {
			p.lastSeq[key] = g.maxSeq
		}
		agg := p.registry.GetForTest(key.ContestantID, key.TestID)
		for i, e := range g.events {
			if agg != nil {
				agg.ProcessEvent(e, g.results[i])
			}
			eventsProcessed.Inc()
			if g.results[i].Correct {
				eventsCorrect.Inc()
			}
		}
		if p.redis != nil && key.TestID != "" {
			if book := p.validator.GetBook(key); book != nil {
				facts := book.Facts()
				newPrices := book.DrainNewPrices()
				if err := p.redis.SaveShadowFacts(ckptCtx, key.TestID, facts.MinAskEver, facts.MaxBidEver, facts.AnyAsk, facts.AnyBid, newPrices); err != nil && p.logger != nil {
					p.logger.Warn("save shadow facts failed", "test_id", key.TestID, "error", err)
				}
			}
		}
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
