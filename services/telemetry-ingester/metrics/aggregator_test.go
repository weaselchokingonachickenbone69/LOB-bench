package metrics

import (
	"testing"

	"github.com/trade-eval/telemetry-ingester/model"
)

func TestCorrectnessRate(t *testing.T) {
	r := NewRegistry()
	a := r.Get("c1")
	// Correctness is scored from the serialized correctness phase.
	for i := 0; i < 500; i++ {
		a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", LatencyUs: 100, Phase: model.PhaseCorrectness}, model.ValidationResult{Correct: true})
	}
	for i := 0; i < 500; i++ {
		a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", LatencyUs: 100, Phase: model.PhaseCorrectness}, model.ValidationResult{Correct: false})
	}
	s := a.GetSnapshot()
	if s.CorrectnessRate < 0.49 || s.CorrectnessRate > 0.51 {
		t.Fatalf("expected ~0.5, got %v", s.CorrectnessRate)
	}
}

// TestLoadPhaseDoesNotInflateCorrectness asserts that ordering-sensitive
// load-phase events (no hard violation) do not move the correctness rate, while
// a hard violation in the load phase does count against it.
func TestLoadPhaseDoesNotInflateCorrectness(t *testing.T) {
	r := NewRegistry()
	a := r.Get("c1")
	// One correct serialized event: rate should be 1.0.
	a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", Phase: model.PhaseCorrectness}, model.ValidationResult{Correct: true})
	// A flood of tolerated load events must not change the rate.
	for i := 0; i < 1000; i++ {
		a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", Phase: model.PhaseLoad}, model.ValidationResult{Correct: true})
	}
	if s := a.GetSnapshot(); s.CorrectnessRate != 1.0 {
		t.Fatalf("load events changed the rate: got %v, want 1.0", s.CorrectnessRate)
	}
	// A load-phase hard violation must count against correctness.
	a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", Phase: model.PhaseLoad}, model.ValidationResult{HardViolation: true})
	s := a.GetSnapshot()
	if s.HardViolations != 1 {
		t.Fatalf("hard violation not counted: %d", s.HardViolations)
	}
	if s.CorrectnessRate != 0.5 { // 1 correct of 2 counted
		t.Fatalf("expected 0.5 after hard violation, got %v", s.CorrectnessRate)
	}
}

// TestTimedOutExcludedFromCorrectness asserts timed-out orders do not count.
func TestTimedOutExcludedFromCorrectness(t *testing.T) {
	r := NewRegistry()
	a := r.Get("c1")
	a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", Phase: model.PhaseCorrectness}, model.ValidationResult{Correct: true})
	for i := 0; i < 100; i++ {
		a.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", Phase: model.PhaseCorrectness, TimedOut: true}, model.ValidationResult{})
	}
	s := a.GetSnapshot()
	if s.CorrectnessRate != 1.0 {
		t.Fatalf("timed-out orders affected the rate: %v", s.CorrectnessRate)
	}
	if s.ValidOrders != 1 {
		t.Fatalf("expected 1 valid order, got %d", s.ValidOrders)
	}
}

func TestTPSCounter_Counts(t *testing.T) {
	c := NewTPSCounter()
	for i := 0; i < 1000; i++ {
		c.RecordAt("c1", 100)
	}
	if peak := c.GetPeakTPS("c1"); peak < 1 {
		t.Fatalf("expected peak >= 1, got %v", peak)
	}
}

func TestSustainedTPSFallbackAfterIdle(t *testing.T) {
	r := NewRegistry()
	a := r.Get("c1")
	for i := int64(0); i < 200; i++ {
		a.ProcessEvent(model.TelemetryEvent{
			ContestantID: "c1",
			Phase:        model.PhaseLoad,
			LatencyUs:    100,
			SentAtNs:     1_000_000_000 + i*10_000_000, // 2 seconds total span
			AckedAtNs:    1_000_100_000 + i*10_000_000,
		}, model.ValidationResult{Correct: true})
	}
	s := a.GetSnapshot()
	if s.CurrentTPS <= 0 {
		t.Fatalf("expected sustained TPS fallback > 0 when sliding buckets haven't rotated, got %v", s.CurrentTPS)
	}
	if s.PeakTPS < 1 {
		t.Fatalf("expected PeakTPS >= 1, got %v", s.PeakTPS)
	}
}

func TestRegistry_ResetsPerTestID(t *testing.T) {
	r := NewRegistry()
	a1 := r.GetForTest("c1", "test-1")
	a1.ProcessEvent(model.TelemetryEvent{ContestantID: "c1", TestID: "test-1", Phase: model.PhaseCorrectness}, model.ValidationResult{Correct: true})
	if s := a1.GetSnapshot(); s.TotalOrders != 1 {
		t.Fatalf("want 1 order in test-1, got %d", s.TotalOrders)
	}

	a2 := r.GetForTest("c1", "test-2")
	if a2 == a1 {
		t.Fatal("expected new Aggregator instance when testID changed")
	}
	if s := a2.GetSnapshot(); s.TotalOrders != 0 {
		t.Fatalf("expected fresh 0 orders for test-2, got %d", s.TotalOrders)
	}
	// Trailing packet from superseded test-1 must be ignored and not reset test-2.
	if trailing := r.GetForTest("c1", "test-1"); trailing != nil {
		t.Fatal("expected nil for superseded test-1")
	}
}

func TestAggregatorHydrate_RestoresCountsAndEligibility(t *testing.T) {
	r := NewRegistry()
	a := r.GetForTest("c1", "t-crash")
	a.Hydrate(22, 22, 0, 5000, 4990)

	s := a.GetSnapshot()
	if s.TotalOrders != 5000 || s.ValidOrders != 4990 {
		t.Fatalf("want total=5000 valid=4990, got total=%d valid=%d", s.TotalOrders, s.ValidOrders)
	}
	if s.CorrectOrders != 22 || s.CorrectnessEvents != 22 || s.CorrectnessRate != 1.0 {
		t.Fatalf("unexpected correctness checkpoint: %+v", s)
	}
}
