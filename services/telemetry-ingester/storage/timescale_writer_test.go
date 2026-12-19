package storage

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

func TestWriteBatchEmptySliceIsNoOp(t *testing.T) {
	called := false
	w := NewTimescaleWriter(nil, 2, slog.Default())
	w.insertFn = func(_ context.Context, _ []LatencySample) error {
		called = true
		return nil
	}
	if err := w.WriteBatch(context.Background(), nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Fatal("expected empty batch not to invoke insertFn")
	}
}

func TestWriteBatchSynchronousChunking(t *testing.T) {
	var chunkSizes []int
	var total int
	w := NewTimescaleWriter(nil, 2, slog.Default())
	w.insertFn = func(_ context.Context, batch []LatencySample) error {
		chunkSizes = append(chunkSizes, len(batch))
		total += len(batch)
		return nil
	}

	samples := []LatencySample{
		{ContestantID: "c1", OrderID: "o1"},
		{ContestantID: "c1", OrderID: "o2"},
		{ContestantID: "c1", OrderID: "o3"},
		{ContestantID: "c1", OrderID: "o4"},
		{ContestantID: "c1", OrderID: "o5"},
	}
	if err := w.WriteBatch(context.Background(), samples); err != nil {
		t.Fatalf("WriteBatch failed: %v", err)
	}
	if total != 5 {
		t.Fatalf("want 5 samples synchronously written, got %d", total)
	}
	wantSizes := []int{2, 2, 1}
	if len(chunkSizes) != len(wantSizes) {
		t.Fatalf("want chunk sizes %v, got %v", wantSizes, chunkSizes)
	}
	for i := range wantSizes {
		if chunkSizes[i] != wantSizes[i] {
			t.Fatalf("want chunk sizes %v, got %v", wantSizes, chunkSizes)
		}
	}
}

func TestWriteBatchErrorIncrementsDroppedAndReturnsErr(t *testing.T) {
	boom := errors.New("copy failed")
	calls := 0
	w := NewTimescaleWriter(nil, 2, slog.Default())
	w.insertFn = func(_ context.Context, _ []LatencySample) error {
		calls++
		if calls == 2 {
			return boom
		}
		return nil
	}

	samples := make([]LatencySample, 5)
	err := w.WriteBatch(context.Background(), samples)
	if !errors.Is(err, boom) {
		t.Fatalf("want %v, got %v", boom, err)
	}
	if calls != 2 {
		t.Fatalf("expected WriteBatch to stop after chunk failure, calls=%d", calls)
	}
	if got := w.Dropped(); got != 3 {
		t.Fatalf("want 3 dropped remaining samples, got %d", got)
	}
}
