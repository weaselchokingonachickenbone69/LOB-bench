package bots

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/trade-eval/bot-fleet/client"
	"github.com/trade-eval/bot-fleet/metrics"
)

func TestDepsMetricsRecording(t *testing.T) {
	m := metrics.New()
	cb := client.NewCircuitBreaker()
	var seq atomic.Int64

	d := Deps{
		Breaker:      cb,
		Metrics:      m,
		ContestantID: "alice",
		TestID:       "test-1",
		Seq:          &seq,
	}

	d.measureAndEmit(
		d.nextSeq(), PhaseLoad, "ord-1", "bot-1", "market_maker", "LIMIT_BUY",
		1_000_000, 1_500_000, 100, 10,
		ExpectedFill{Status: "PENDING"}, "PENDING", 0, 0, true, false,
	)

	if got := testutil.ToFloat64(m.OrdersSent.WithLabelValues("market_maker", "LIMIT_BUY", "alice")); got != 1 {
		t.Fatalf("want OrdersSent=1, got %v", got)
	}
	if got := testutil.ToFloat64(m.OrdersCorrect.WithLabelValues("market_maker", "alice")); got != 1 {
		t.Fatalf("want OrdersCorrect=1, got %v", got)
	}
	if got := testutil.ToFloat64(m.OrdersTimedOut.WithLabelValues("market_maker", "alice")); got != 0 {
		t.Fatalf("want OrdersTimedOut=0, got %v", got)
	}
	if got := testutil.ToFloat64(m.BreakerState.WithLabelValues("alice")); got != float64(client.Closed) {
		t.Fatalf("want BreakerState=0, got %v", got)
	}

	// Trip breaker after 20+ consecutive failures and verify state updates to Open (1).
	for i := 0; i < 25; i++ {
		d.recordBreaker(false)
	}
	if got := testutil.ToFloat64(m.BreakerState.WithLabelValues("alice")); got != float64(client.Open) {
		t.Fatalf("want BreakerState=1 (Open), got %v", got)
	}

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"bot_fleet_orders_sent_total",
		"bot_fleet_order_latency_microseconds_count",
		"bot_fleet_circuit_breaker_state",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected /metrics output to contain %q", want)
		}
	}
}
