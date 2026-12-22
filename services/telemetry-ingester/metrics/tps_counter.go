// Package metrics aggregates per-contestant performance.
package metrics

import (
	"sync"
	"time"
)

// tpsBucket holds the count for one second and the epoch second it represents.
// Tagging the bucket with its second lets a read ignore a bucket left over from
// an earlier minute, so an inactivity gap reads as zero rather than stale.
type tpsBucket struct {
	sec   int64
	count int64
}

type tpsWindow struct {
	buckets     [60]tpsBucket
	maxEventSec int64
	lastWallSec int64
}

// TPSCounter tracks event-time orders-per-second per contestant using a ring of
// 60 one-second buckets. Bucketing by event timestamp prevents Kafka backlog
// drain bursts from inflating measured TPS.
type TPSCounter struct {
	mu      sync.Mutex
	windows map[string]*tpsWindow
	now     func() int64
}

// NewTPSCounter constructs the counter.
func NewTPSCounter() *TPSCounter {
	return &TPSCounter{
		windows: make(map[string]*tpsWindow),
		now:     func() int64 { return time.Now().Unix() },
	}
}

// RecordAt increments the event-time second bucket for a contestant.
func (t *TPSCounter) RecordAt(contestantID string, eventSec int64) {
	if eventSec <= 0 {
		eventSec = t.now()
	}
	idx := ((eventSec % 60) + 60) % 60
	wall := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.windows[contestantID]
	if w == nil {
		w = &tpsWindow{maxEventSec: eventSec}
		t.windows[contestantID] = w
	}
	if eventSec > w.maxEventSec {
		w.maxEventSec = eventSec
	}
	w.lastWallSec = wall
	b := &w.buckets[idx]
	if b.sec != eventSec {
		b.sec = eventSec
		b.count = 0
	}
	b.count++
}

// GetCurrentTPS returns the smoothed event-time TPS over the five seconds
// before maxEventSec. If no events have been recorded in the last 10 wall
// seconds, it returns 0 so callers fall back to sustained average TPS.
func (t *TPSCounter) GetCurrentTPS(contestantID string) float64 {
	wall := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.windows[contestantID]
	if w == nil || wall-w.lastWallSec > 10 {
		return 0
	}
	sec := w.maxEventSec
	var sum int64
	for i := int64(1); i <= 5; i++ {
		want := sec - i
		b := w.buckets[((want%60)+60)%60]
		if b.sec == want {
			sum += b.count
		}
	}
	return float64(sum) / 5.0
}

// Reset clears all TPS buckets for a contestant when starting a new test.
func (t *TPSCounter) Reset(contestantID string) {
	t.mu.Lock()
	delete(t.windows, contestantID)
	t.mu.Unlock()
}

// GetPeakTPS returns the highest single-second event-time count within the
// trailing 60s window ending at maxEventSec.
func (t *TPSCounter) GetPeakTPS(contestantID string) float64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.windows[contestantID]
	if w == nil {
		return 0
	}
	sec := w.maxEventSec
	var max int64
	for _, b := range w.buckets {
		if b.sec > sec-60 && b.sec <= sec && b.count > max {
			max = b.count
		}
	}
	return float64(max)
}
