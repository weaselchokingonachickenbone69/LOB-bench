package metrics

import "testing"

func TestTPSCounterCountsRecentActivity(t *testing.T) {
	now := int64(1000)
	c := NewTPSCounter()
	c.now = func() int64 { return now }

	for i := 0; i < 10; i++ {
		c.RecordAt("a", 1000)
	}
	c.RecordAt("a", 1001) // advance maxEventSec to 1001 so bucket 1000 is in [max-5, max-1]
	now = 1001
	if got := c.GetCurrentTPS("a"); got != 2.0 { // 10 over a 5s window
		t.Fatalf("want 2.0 tps, got %v", got)
	}
	if got := c.GetPeakTPS("a"); got != 10 {
		t.Fatalf("want peak 10, got %v", got)
	}
}

// TestTPSCounterStaleAfterIdle verifies that after an idle wall-clock gap,
// GetCurrentTPS returns 0 (triggering the sustained-TPS fallback), and once
// event time advances past the 60s ring, GetPeakTPS returns 0 too.
func TestTPSCounterStaleAfterIdle(t *testing.T) {
	now := int64(1000)
	c := NewTPSCounter()
	c.now = func() int64 { return now }

	for i := 0; i < 50; i++ {
		c.RecordAt("a", 1000)
	}
	now = 1000 + 20 // idle past the 10s wall-clock cutoff
	if got := c.GetCurrentTPS("a"); got != 0 {
		t.Fatalf("current TPS should be 0 after idle, got %v", got)
	}
	// Advance event time past the 60s ring so bucket 1000 ages out of peak scan.
	c.RecordAt("a", 1200)
	if got := c.GetPeakTPS("a"); got != 1 {
		t.Fatalf("old bucket should have aged out of peak TPS, want 1 got %v", got)
	}
}

// TestTPSCounterWrapAroundNotCountedAsCurrent guards the ring index collision:
// activity exactly 60s before maxEventSec maps to the same bucket index but a
// different second, so it must not be read as current.
func TestTPSCounterWrapAroundNotCountedAsCurrent(t *testing.T) {
	now := int64(1000)
	c := NewTPSCounter()
	c.now = func() int64 { return now }
	c.RecordAt("a", 1000) // bucket index 1000%60, tagged second 1000
	now = 1061
	c.RecordAt("a", 1061) // 1061-1 = 1060 maps to same index as 1000 but is a later second

	if got := c.GetCurrentTPS("a"); got != 0 {
		t.Fatalf("stale wrap-around bucket counted as current: %v", got)
	}
}

// TestTPSCounterBurstDrainUsesEventTime ensures replaying 5 seconds of events
// during a single wall second reports the true event-time TPS, not a burst.
func TestTPSCounterBurstDrainUsesEventTime(t *testing.T) {
	now := int64(2000)
	c := NewTPSCounter()
	c.now = func() int64 { return now }

	for sec := int64(1000); sec <= 1005; sec++ {
		for i := 0; i < 100; i++ {
			c.RecordAt("a", sec)
		}
	}
	if got := c.GetPeakTPS("a"); got != 100 {
		t.Fatalf("burst drain inflated peak TPS: want 100 got %v", got)
	}
	if got := c.GetCurrentTPS("a"); got != 100 {
		t.Fatalf("burst drain inflated current TPS: want 100 got %v", got)
	}
}
