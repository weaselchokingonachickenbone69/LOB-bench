package client

import (
	"testing"
	"time"
)

func TestCircuitBreaker_HalfOpenSingleProbe(t *testing.T) {
	cb := NewCircuitBreaker()
	cb.minTraffic = 2
	cb.openCooldown = 5 * time.Millisecond

	cb.Record(false)
	cb.Record(false)
	if cb.State() != Open {
		t.Fatalf("expected Open, got %v", cb.State())
	}

	time.Sleep(10 * time.Millisecond)

	if !cb.Allow() {
		t.Fatal("first request after cooldown should probe in HalfOpen")
	}
	if cb.Allow() {
		t.Fatal("second concurrent request in HalfOpen must be blocked while probe is in flight")
	}
	cb.Record(true)
	if !cb.Allow() {
		t.Fatal("next probe should be admitted after previous probe completed")
	}
}
