package main

import (
	"errors"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/trade-eval/telemetry-ingester/model"
)

// TestReorderBufferSortsBySequence asserts a flush emits events in send-time
// sequence order regardless of arrival order.
func TestReorderBufferSortsBySequence(t *testing.T) {
	var got []int64
	rb := NewReorderBuffer(time.Hour, func(evs []model.TelemetryEvent) error {
		for _, e := range evs {
			got = append(got, e.SequenceNumber)
		}
		return nil
	})
	rb.Add(model.TelemetryEvent{SequenceNumber: 3}, kafka.Message{})
	rb.Add(model.TelemetryEvent{SequenceNumber: 1}, kafka.Message{})
	rb.Add(model.TelemetryEvent{SequenceNumber: 2}, kafka.Message{})
	rb.flush()

	want := []int64{1, 2, 3}
	if len(got) != len(want) {
		t.Fatalf("want %v got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("out of order: want %v got %v", want, got)
		}
	}
}

// TestReorderBufferCommitsAfterFlush asserts commitFn runs after flushFn, and is
// passed the highest offset per (topic, partition) in the flushed batch.
func TestReorderBufferCommitsAfterFlush(t *testing.T) {
	order := []string{}
	committed := map[int]int64{}
	rb := NewReorderBuffer(time.Hour, func(evs []model.TelemetryEvent) error {
		order = append(order, "flush")
		return nil
	})
	rb.SetCommitFn(func(msgs []kafka.Message) {
		order = append(order, "commit")
		for _, m := range msgs {
			committed[m.Partition] = m.Offset
		}
	})
	// Out-of-sequence offsets on partition 0 and an offset on partition 1.
	rb.Add(model.TelemetryEvent{SequenceNumber: 2}, kafka.Message{Topic: "t", Partition: 0, Offset: 10})
	rb.Add(model.TelemetryEvent{SequenceNumber: 1}, kafka.Message{Topic: "t", Partition: 0, Offset: 11})
	rb.Add(model.TelemetryEvent{SequenceNumber: 3}, kafka.Message{Topic: "t", Partition: 1, Offset: 7})
	rb.flush()

	if len(order) != 2 || order[0] != "flush" || order[1] != "commit" {
		t.Fatalf("commit must follow flush, got %v", order)
	}
	if len(committed) != 2 || committed[0] != 11 || committed[1] != 7 {
		t.Fatalf("want high-water-mark offsets {0:11, 1:7}, got %v", committed)
	}
}

// TestReorderBufferEmptyFlushNoCommit asserts an empty buffer neither flushes nor
// commits, so it cannot advance the offset past unhandled data.
func TestReorderBufferEmptyFlushNoCommit(t *testing.T) {
	calls := 0
	rb := NewReorderBuffer(time.Hour, func([]model.TelemetryEvent) error { calls++; return nil })
	rb.SetCommitFn(func([]kafka.Message) { calls++ })
	rb.flush()
	if calls != 0 {
		t.Fatalf("empty flush triggered callbacks: %d", calls)
	}
}

// TestReorderBufferErrorRetriesThenCommits asserts transient persistence errors
// are retried with backoff until success before committing offsets.
func TestReorderBufferErrorRetriesThenCommits(t *testing.T) {
	attempts := 0
	committed := false
	rb := NewReorderBuffer(time.Hour, func([]model.TelemetryEvent) error {
		attempts++
		if attempts < 2 {
			return errors.New("transient timescale error")
		}
		return nil
	})
	rb.SetCommitFn(func([]kafka.Message) { committed = true })
	rb.Add(model.TelemetryEvent{SequenceNumber: 1}, kafka.Message{Offset: 42})
	rb.flush()
	if attempts != 2 || !committed {
		t.Fatalf("want 2 attempts and commit, got attempts=%d committed=%v", attempts, committed)
	}
}

// TestReorderBufferErrorSkipsCommitOnStop asserts a persistence error stops
// commitFn from running when shutdown closes stop.
func TestReorderBufferErrorSkipsCommitOnStop(t *testing.T) {
	committed := false
	stop := make(chan struct{})
	close(stop)
	rb := NewReorderBuffer(time.Hour, func([]model.TelemetryEvent) error {
		return errors.New("timescale write failed")
	})
	rb.SetStopCh(stop)
	rb.SetCommitFn(func([]kafka.Message) { committed = true })
	rb.Add(model.TelemetryEvent{SequenceNumber: 1}, kafka.Message{Offset: 42})
	rb.flush()
	if committed {
		t.Fatal("commitFn ran even though flushFn returned an error")
	}
}
