package main

import (
	"log/slog"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/trade-eval/telemetry-ingester/model"
	"github.com/trade-eval/telemetry-ingester/storage"
)

func TestPipelineProcessBatch_AlignsUnsortedVerdictsAndAggregates(t *testing.T) {
	tw := storage.NewTimescaleWriter(nil, 100, slog.Default())
	p := NewPipeline(tw, nil, slog.Default())

	// Even if ProcessBatch receives unsorted events directly, ValidateBatch maps
	// verdicts back to original indices:
	//   seq 1: LIMIT_SELL @100 qty=5 PENDING (correct)
	//   seq 2: LIMIT_BUY  @100 qty=5 FILLED  (correct)
	//   seq 3: MARKET_BUY qty=5 claiming FILLED on empty book (incorrect)
	events := []model.TelemetryEvent{
		{
			ContestantID: "alice", TestID: "t1", Phase: model.PhaseCorrectness,
			OrderID: "m1", OrderType: "MARKET_BUY", Quantity: 5, SequenceNumber: 3,
			SentAtNs: 3000, LatencyUs: 150,
			ActualFill: model.Fill{Status: "FILLED", Price: 100, Quantity: 5},
		},
		{
			ContestantID: "alice", TestID: "t1", Phase: model.PhaseCorrectness,
			OrderID: "b1", OrderType: "LIMIT_BUY", Price: 100, Quantity: 5, SequenceNumber: 2,
			SentAtNs: 2000, LatencyUs: 120,
			ActualFill: model.Fill{Status: "FILLED", Price: 100, Quantity: 5},
		},
		{
			ContestantID: "alice", TestID: "t1", Phase: model.PhaseCorrectness,
			OrderID: "s1", OrderType: "LIMIT_SELL", Price: 100, Quantity: 5, SequenceNumber: 1,
			SentAtNs: 1000, LatencyUs: 100,
			ActualFill: model.Fill{Status: "PENDING"},
		},
	}

	if err := p.ProcessBatch(events); err != nil {
		t.Fatalf("ProcessBatch failed: %v", err)
	}

	snap := p.registry.Get("alice").GetSnapshot()
	if snap.TotalOrders != 3 {
		t.Fatalf("want TotalOrders=3, got %d", snap.TotalOrders)
	}
	if snap.CorrectOrders != 2 {
		t.Fatalf("want CorrectOrders=2 (s1 and b1), got %d", snap.CorrectOrders)
	}
}

func TestReorderBufferWithPipelineCommitsInOrder(t *testing.T) {
	tw := storage.NewTimescaleWriter(nil, 100, slog.Default())
	p := NewPipeline(tw, nil, slog.Default())

	var committed []int64
	rb := NewReorderBuffer(time.Hour, p.ProcessBatch)
	rb.SetCommitFn(func(msgs []kafka.Message) {
		for _, m := range msgs {
			committed = append(committed, m.Offset)
		}
	})

	rb.Add(model.TelemetryEvent{
		ContestantID: "bob", TestID: "t1", Phase: model.PhaseCorrectness,
		OrderID: "b1", OrderType: "LIMIT_BUY", Price: 100, Quantity: 5, SequenceNumber: 2,
		SentAtNs: 2000, ActualFill: model.Fill{Status: "FILLED", Price: 100, Quantity: 5},
	}, kafka.Message{Offset: 5})
	rb.Add(model.TelemetryEvent{
		ContestantID: "bob", TestID: "t1", Phase: model.PhaseCorrectness,
		OrderID: "s1", OrderType: "LIMIT_SELL", Price: 100, Quantity: 5, SequenceNumber: 1,
		SentAtNs: 1000, ActualFill: model.Fill{Status: "PENDING"},
	}, kafka.Message{Offset: 4})

	rb.flush()

	// ReorderBuffer commits highest offset per (topic, partition): offset 5.
	if len(committed) != 1 || committed[0] != 5 {
		t.Fatalf("want high-water-mark committed offset [5], got %v", committed)
	}
	snap := p.registry.Get("bob").GetSnapshot()
	if snap.CorrectOrders != 2 {
		t.Fatalf("want CorrectOrders=2, got %d", snap.CorrectOrders)
	}
}

func TestPipelineProcessBatch_SkipsDuplicateReplay(t *testing.T) {
	tw := storage.NewTimescaleWriter(nil, 100, slog.Default())
	p := NewPipeline(tw, nil, slog.Default())

	batch := []model.TelemetryEvent{
		{
			ContestantID: "eve", TestID: "t1", Phase: model.PhaseCorrectness,
			OrderID: "s1", OrderType: "LIMIT_SELL", Price: 100, Quantity: 5, SequenceNumber: 1,
			SentAtNs: 1000, LatencyUs: 100, ActualFill: model.Fill{Status: "PENDING"},
		},
	}
	if err := p.ProcessBatch(batch); err != nil {
		t.Fatalf("first ProcessBatch failed: %v", err)
	}
	if err := p.ProcessBatch(batch); err != nil {
		t.Fatalf("duplicate ProcessBatch failed: %v", err)
	}
	snap := p.registry.Get("eve").GetSnapshot()
	if snap.TotalOrders != 1 {
		t.Fatalf("duplicate replay should not double-count: want 1 got %d", snap.TotalOrders)
	}
}

func TestPipelineProcessBatch_DoesNotDropLateLoadEventsOrTimeouts(t *testing.T) {
	tw := storage.NewTimescaleWriter(nil, 100, slog.Default())
	p := NewPipeline(tw, nil, slog.Default())

	// Fast batch flushes first with seq 5000.
	fast := []model.TelemetryEvent{
		{
			ContestantID: "alice", TestID: "t_tail", Phase: model.PhaseLoad,
			OrderID: "fast_1", OrderType: "LIMIT_SELL", Price: 100, Quantity: 5, SequenceNumber: 5000,
			SentAtNs: 5_000_000_000, LatencyUs: 200, ActualFill: model.Fill{Status: "PENDING"},
		},
	}
	if err := p.ProcessBatch(fast); err != nil {
		t.Fatalf("fast batch failed: %v", err)
	}

	// Late slow/timeout order (seq 1000) arrives in a later batch and must be retained.
	late := []model.TelemetryEvent{
		{
			ContestantID: "alice", TestID: "t_tail", Phase: model.PhaseLoad,
			OrderID: "slow_1", OrderType: "LIMIT_BUY", Price: 100, Quantity: 5, SequenceNumber: 1000,
			SentAtNs: 1_000_000_000, LatencyUs: 5_000_000, TimedOut: true, ActualFill: model.Fill{},
		},
	}
	if err := p.ProcessBatch(late); err != nil {
		t.Fatalf("late batch failed: %v", err)
	}

	snap := p.registry.Get("alice").GetSnapshot()
	if snap.TotalOrders != 2 {
		t.Fatalf("late load timeout was dropped: want TotalOrders=2 got %d", snap.TotalOrders)
	}
	if snap.ValidOrders != 1 {
		t.Fatalf("want ValidOrders=1 (fast only, timeout counted), got %d", snap.ValidOrders)
	}
	// 2-significant-digit HDR histogram reports the lower bucket bound (~4,980,736 µs) for 5s.
	if snap.P99LatencyUs < 4_900_000 {
		t.Fatalf("want P99 to include 5s timeout sample, got %d us", snap.P99LatencyUs)
	}
}
