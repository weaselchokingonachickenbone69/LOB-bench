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

	if len(committed) != 2 || committed[0] != 4 || committed[1] != 5 {
		t.Fatalf("want committed offsets [4 5], got %v", committed)
	}
	snap := p.registry.Get("bob").GetSnapshot()
	if snap.CorrectOrders != 2 {
		t.Fatalf("want CorrectOrders=2, got %d", snap.CorrectOrders)
	}
}
