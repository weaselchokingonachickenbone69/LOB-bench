package storage

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/trade-eval/telemetry-ingester/metrics"
)

const shadowCheckpointTTL = time.Hour

// RedisMetricsWriter publishes rolling metrics and ShadowBook checkpoints to
// Redis so telemetry-ingester can recover mid-test state after a crash.
type RedisMetricsWriter struct {
	redis *redis.Client
}

// NewRedisMetricsWriter constructs the writer.
func NewRedisMetricsWriter(rdb *redis.Client) *RedisMetricsWriter {
	return &RedisMetricsWriter{redis: rdb}
}

// PublishSnapshot writes a snapshot using a single pipelined round trip.
func (w *RedisMetricsWriter) PublishSnapshot(ctx context.Context, s metrics.Snapshot) error {
	if w.redis == nil {
		return nil
	}
	pipe := w.redis.Pipeline()
	args := []any{
		"p50_latency_us", s.P50LatencyUs,
		"p90_latency_us", s.P90LatencyUs,
		"p99_latency_us", s.P99LatencyUs,
		"tps", s.CurrentTPS,
		"peak_tps", s.PeakTPS,
		"total_orders", s.TotalOrders,
		"valid_orders", s.ValidOrders,
		"hard_violations", s.HardViolations,
		"last_updated_ns", time.Now().UnixNano(),
	}
	if s.TestID != "" {
		args = append(args, "test_id", s.TestID)
	}
	if s.CorrectnessEvents > 0 {
		args = append(args,
			"correctness_rate", s.CorrectnessRate,
			"correct_orders", s.CorrectOrders,
			"correctness_total", s.CorrectnessEvents,
		)
	}
	pipe.HSet(ctx, "metrics:"+s.ContestantID, args...)
	pipe.SAdd(ctx, "leaderboard:active_contestants", s.ContestantID)
	_, err := pipe.Exec(ctx)
	return err
}

// SaveShadowFacts checkpoints per-test liquidity bounds and newly observed
// limit price cents into Redis with a 1-hour expiry.
func (w *RedisMetricsWriter) SaveShadowFacts(ctx context.Context, testID string, minAsk, maxBid float64, anyAsk, anyBid bool, newPrices []int64) error {
	if w.redis == nil || testID == "" {
		return nil
	}
	if !anyAsk && !anyBid && len(newPrices) == 0 {
		return nil
	}
	factsKey := "shadow:facts:" + testID
	pricesKey := "shadow:prices:" + testID
	pipe := w.redis.Pipeline()
	if anyAsk || anyBid {
		var fields []any
		if anyAsk {
			fields = append(fields, "min_ask", minAsk)
		}
		if anyBid {
			fields = append(fields, "max_bid", maxBid)
		}
		pipe.HSet(ctx, factsKey, fields...)
		pipe.Expire(ctx, factsKey, shadowCheckpointTTL)
	}
	if len(newPrices) > 0 {
		members := make([]any, len(newPrices))
		for i, p := range newPrices {
			members[i] = p
		}
		pipe.SAdd(ctx, pricesKey, members...)
		pipe.Expire(ctx, pricesKey, shadowCheckpointTTL)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// LoadShadowFacts hydrates per-test liquidity bounds and quoted price cents.
func (w *RedisMetricsWriter) LoadShadowFacts(ctx context.Context, testID string) (minAsk, maxBid float64, prices []int64, found bool, err error) {
	minAsk = math.Inf(1)
	maxBid = math.Inf(-1)
	if w.redis == nil || testID == "" {
		return minAsk, maxBid, nil, false, nil
	}
	facts, err := w.redis.HGetAll(ctx, "shadow:facts:"+testID).Result()
	if err != nil {
		return minAsk, maxBid, nil, false, err
	}
	if len(facts) > 0 {
		found = true
		if s, ok := facts["min_ask"]; ok {
			if v, perr := strconv.ParseFloat(s, 64); perr == nil {
				minAsk = v
			}
		}
		if s, ok := facts["max_bid"]; ok {
			if v, perr := strconv.ParseFloat(s, 64); perr == nil {
				maxBid = v
			}
		}
	}
	rawPrices, err := w.redis.SMembers(ctx, "shadow:prices:"+testID).Result()
	if err != nil {
		return minAsk, maxBid, nil, found, err
	}
	if len(rawPrices) > 0 {
		found = true
		prices = make([]int64, 0, len(rawPrices))
		for _, s := range rawPrices {
			if v, perr := strconv.ParseInt(s, 10, 64); perr == nil {
				prices = append(prices, v)
			}
		}
	}
	return minAsk, maxBid, prices, found, nil
}

// LoadAggregatorCheckpoint restores correctness and order-count checkpoints
// from metrics:<contestantID> when its stored test_id matches testID.
func (w *RedisMetricsWriter) LoadAggregatorCheckpoint(ctx context.Context, contestantID, testID string) (correctOrders, correctnessTotal, hardViolations, totalOrders, validOrders int64, matched bool, err error) {
	if w.redis == nil || contestantID == "" || testID == "" {
		return 0, 0, 0, 0, 0, false, nil
	}
	m, err := w.redis.HGetAll(ctx, "metrics:"+contestantID).Result()
	if err != nil || len(m) == 0 || m["test_id"] != testID {
		return 0, 0, 0, 0, 0, false, err
	}
	correctOrders, _ = strconv.ParseInt(m["correct_orders"], 10, 64)
	correctnessTotal, _ = strconv.ParseInt(m["correctness_total"], 10, 64)
	hardViolations, _ = strconv.ParseInt(m["hard_violations"], 10, 64)
	totalOrders, _ = strconv.ParseInt(m["total_orders"], 10, 64)
	validOrders, _ = strconv.ParseInt(m["valid_orders"], 10, 64)
	return correctOrders, correctnessTotal, hardViolations, totalOrders, validOrders, correctnessTotal > 0 || totalOrders > 0, nil
}

// PublishBehavior records a contestant's behaviour classification.
func (w *RedisMetricsWriter) PublishBehavior(ctx context.Context, contestantID, behavior string) {
	if w.redis == nil {
		return
	}
	w.redis.HSet(ctx, "metrics:"+contestantID, "behavior", behavior)
}
