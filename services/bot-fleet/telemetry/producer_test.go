package telemetry

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/trade-eval/bot-fleet/metrics"
)

func TestProducerEmitDroppedUpdatesPrometheusMetric(t *testing.T) {
	m := metrics.New()
	p := &Producer{
		metrics:  m,
		batchCh:  make(chan Event, 1),
		done:     make(chan struct{}),
		loopDone: make(chan struct{}),
	}

	if ok := p.Emit(Event{ContestantID: "c1", OrderID: "o1"}); !ok {
		t.Fatal("first Emit into empty buffer should succeed")
	}
	if ok := p.Emit(Event{ContestantID: "c1", OrderID: "o2"}); ok {
		t.Fatal("second Emit into full 1-slot buffer should drop and return false")
	}
	if got := p.DroppedCount(); got != 1 {
		t.Fatalf("want DroppedCount=1, got %d", got)
	}
	if got := testutil.ToFloat64(m.EventsDropped); got != 1 {
		t.Fatalf("want bot_fleet_kafka_events_dropped_total=1, got %v", got)
	}
}
