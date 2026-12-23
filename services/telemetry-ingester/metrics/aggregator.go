package metrics

import (
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trade-eval/telemetry-ingester/latency"
	"github.com/trade-eval/telemetry-ingester/model"
)

// Snapshot is a point-in-time view of a contestant's metrics.
type Snapshot struct {
	ContestantID      string
	TestID            string
	P50LatencyUs      int64
	P90LatencyUs      int64
	P99LatencyUs      int64
	CurrentTPS        float64
	PeakTPS           float64
	TotalOrders       int64
	ValidOrders       int64 // non-timed-out orders; used for the disqualification rule
	CorrectOrders     int64 // exact-correct orders in the serialized correctness phase
	CorrectnessEvents int64 // correctness-phase events + hard violations evaluated so far
	HardViolations    int64 // impossible fills detected in any phase
	CorrectnessRate   float64
}

// Aggregator combines latency, TPS, and correctness for one contestant.
//
// The correctness rate is computed from the serialized correctness phase (exact
// comparison) plus any hard violation in any phase, not from the permissive
// concurrent comparison. Load-phase events that are merely ordering-sensitive do
// not move the rate, because their true processing order is unknowable.
type Aggregator struct {
	hist             *latency.SlidingWindowHistogram
	totalHist        *latency.HDRHistogram // cumulative all-time; never expires
	totalHistMu      sync.Mutex
	tps              *TPSCounter
	contestantID     string
	testID           string
	totalOrders      atomic.Int64
	correctnessTotal atomic.Int64 // denominator of the correctness rate
	correctOrders    atomic.Int64 // correctness-phase exact-correct events
	timedOutOrders   atomic.Int64
	incorrectOrders  atomic.Int64
	hardViolations   atomic.Int64
	firstEventNs     atomic.Int64
	lastEventNs      atomic.Int64
	maxPeakTPSBits   atomic.Uint64
}

// NewAggregator constructs an aggregator sharing a TPS counter.
func NewAggregator(contestantID string, tps *TPSCounter) *Aggregator {
	return &Aggregator{
		hist:         latency.NewSlidingWindow(),
		totalHist:    latency.NewHDRHistogram(),
		tps:          tps,
		contestantID: contestantID,
	}
}

// TestID returns the test identifier bound to this aggregator.
func (a *Aggregator) TestID() string { return a.testID }

// Hydrate restores persisted correctness and order-count checkpoints after a
// telemetry-ingester restart so post-crash load-phase events preserve both the
// pre-crash correctness rate and MinValidOrders eligibility.
func (a *Aggregator) Hydrate(correctOrders, correctnessTotal, hardViolations, totalOrders, validOrders int64) {
	if correctnessTotal > a.correctnessTotal.Load() {
		a.correctnessTotal.Store(correctnessTotal)
		a.correctOrders.Store(correctOrders)
		a.hardViolations.Store(hardViolations)
	}
	if totalOrders > a.totalOrders.Load() {
		a.totalOrders.Store(totalOrders)
		timedOut := totalOrders - validOrders
		if timedOut < 0 {
			timedOut = 0
		}
		a.timedOutOrders.Store(timedOut)
	}
}

// Advance rotates the latency window (call once per second).
func (a *Aggregator) Advance() { a.hist.Advance() }

// ProcessEvent updates counters for one event.
func (a *Aggregator) ProcessEvent(e model.TelemetryEvent, v model.ValidationResult) {
	evNs := e.AckedAtNs
	if evNs <= 0 {
		evNs = e.SentAtNs
	}
	if evNs <= 0 {
		evNs = time.Now().UnixNano()
	}
	for {
		cur := a.firstEventNs.Load()
		if cur != 0 && cur <= evNs {
			break
		}
		if a.firstEventNs.CompareAndSwap(cur, evNs) {
			break
		}
	}
	for {
		cur := a.lastEventNs.Load()
		if cur >= evNs {
			break
		}
		if a.lastEventNs.CompareAndSwap(cur, evNs) {
			break
		}
	}

	a.totalOrders.Add(1)
	a.tps.RecordAt(e.ContestantID, evNs/1e9)
	a.hist.Record(e.LatencyUs)
	// Also record into the cumulative histogram so percentiles survive the
	// 30-second sliding window expiry (important when the Kafka backlog drains
	// slower than the window rotates).
	a.totalHistMu.Lock()
	a.totalHist.RecordValue(e.LatencyUs)
	a.totalHistMu.Unlock()

	if e.TimedOut {
		a.timedOutOrders.Add(1)
		return
	}
	switch {
	case v.HardViolation:
		// A hard violation counts against correctness regardless of phase.
		a.hardViolations.Add(1)
		a.correctnessTotal.Add(1)
		a.incorrectOrders.Add(1)
	case e.Phase == model.PhaseCorrectness:
		a.correctnessTotal.Add(1)
		if v.Correct {
			a.correctOrders.Add(1)
		} else {
			a.incorrectOrders.Add(1)
		}
	}
	// Load-phase events without a hard violation are not scored for correctness.
}

// GetSnapshot returns the current aggregated metrics.
func (a *Aggregator) GetSnapshot() Snapshot {
	p50, p90, p99 := a.hist.GetPercentiles()
	// If the sliding window has expired (all buckets zeroed after 30 s of
	// inactivity), fall back to the cumulative histogram so the leaderboard
	// keeps showing real values even after a test ends.
	if p99 == 0 && a.totalOrders.Load() > 0 {
		a.totalHistMu.Lock()
		p50 = a.totalHist.Percentile(0.50)
		p90 = a.totalHist.Percentile(0.90)
		p99 = a.totalHist.Percentile(0.99)
		a.totalHistMu.Unlock()
	}
	total := a.totalOrders.Load()
	timedOut := a.timedOutOrders.Load()
	correct := a.correctOrders.Load()
	ctotal := a.correctnessTotal.Load()
	valid := total - timedOut
	// Correctness is unproven until the serialized phase produces events, so the
	// rate is 0 until then rather than a misleading 1.0.
	rate := 0.0
	if ctotal > 0 {
		rate = float64(correct) / float64(ctotal)
	}

	currTPS := a.tps.GetCurrentTPS(a.contestantID)
	peakTPS := a.tps.GetPeakTPS(a.contestantID)
	for {
		prevBits := a.maxPeakTPSBits.Load()
		prev := math.Float64frombits(prevBits)
		if prev >= peakTPS {
			peakTPS = prev
			break
		}
		if a.maxPeakTPSBits.CompareAndSwap(prevBits, math.Float64bits(peakTPS)) {
			break
		}
	}
	// Preserve sustained average TPS once live activity ends so leaderboard
	// ranking remains accurate when contestants finish at different times.
	if currTPS == 0 && total > 0 {
		elapsedSec := float64(a.lastEventNs.Load()-a.firstEventNs.Load()) / 1e9
		if elapsedSec < 1.0 {
			elapsedSec = 1.0
		}
		currTPS = float64(total) / elapsedSec
	}

	return Snapshot{
		ContestantID:      a.contestantID,
		TestID:            a.testID,
		P50LatencyUs:      p50,
		P90LatencyUs:      p90,
		P99LatencyUs:      p99,
		CurrentTPS:        currTPS,
		PeakTPS:           peakTPS,
		TotalOrders:       total,
		ValidOrders:       valid,
		CorrectOrders:     correct,
		CorrectnessEvents: ctotal,
		HardViolations:    a.hardViolations.Load(),
		CorrectnessRate:   rate,
	}
}

// Registry holds per-contestant aggregators and remembers superseded test IDs
// so trailing packets from an earlier test never wipe a newer test's counters.
type Registry struct {
	mu        sync.RWMutex
	tps       *TPSCounter
	aggs      map[string]*Aggregator
	seenTests map[string]map[string]bool // contestant -> ended test IDs
}

// NewRegistry constructs the registry.
func NewRegistry() *Registry {
	return &Registry{
		tps:       NewTPSCounter(),
		aggs:      make(map[string]*Aggregator),
		seenTests: make(map[string]map[string]bool),
	}
}

// Get returns (creating if needed) the aggregator for a contestant.
func (r *Registry) Get(contestantID string) *Aggregator {
	return r.GetForTest(contestantID, "")
}

// GetForTest returns the active aggregator for (contestantID, testID).
// If testID was already superseded by a newer test for the same contestant,
// it returns nil so trailing events are safely ignored.
func (r *Registry) GetForTest(contestantID, testID string) *Aggregator {
	r.mu.RLock()
	a := r.aggs[contestantID]
	ended := testID != "" && r.seenTests[contestantID][testID]
	r.mu.RUnlock()
	if ended {
		return nil
	}
	if a != nil && (testID == "" || a.testID == "" || a.testID == testID) {
		if testID != "" && a.testID == "" {
			r.mu.Lock()
			if cur := r.aggs[contestantID]; cur == a && cur.testID == "" {
				cur.testID = testID
			}
			r.mu.Unlock()
		}
		return a
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if testID != "" && r.seenTests[contestantID][testID] {
		return nil
	}
	a = r.aggs[contestantID]
	if a == nil || (testID != "" && a.testID != "" && a.testID != testID) {
		if a != nil && a.testID != "" {
			if r.seenTests[contestantID] == nil {
				r.seenTests[contestantID] = make(map[string]bool)
			}
			r.seenTests[contestantID][a.testID] = true
		}
		if testID != "" {
			r.tps.Reset(contestantID)
		}
		a = NewAggregator(contestantID, r.tps)
		a.testID = testID
		r.aggs[contestantID] = a
	} else if testID != "" && a.testID == "" {
		a.testID = testID
	}
	return a
}

// Snapshots returns a snapshot for every known contestant.
func (r *Registry) Snapshots() []Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Snapshot, 0, len(r.aggs))
	for _, a := range r.aggs {
		out = append(out, a.GetSnapshot())
	}
	return out
}

// AdvanceAll rotates every aggregator's latency window.
func (r *Registry) AdvanceAll() {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.aggs {
		a.Advance()
	}
}
