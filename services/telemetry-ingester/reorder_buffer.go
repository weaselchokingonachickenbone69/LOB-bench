package main

import (
	"sort"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/trade-eval/telemetry-ingester/model"
)

const (
	defaultBufferCapacity = 20_000
	flushRetryInitial     = 100 * time.Millisecond
	flushRetryMax         = 2 * time.Second
)

// pendingEvent pairs a telemetry event with the Kafka message it arrived on so
// the offset can be committed only after the event has been handled. parsed is
// false for a message that failed to decode: it carries no event but is still
// committed in order so it is not redelivered forever.
type pendingEvent struct {
	event  model.TelemetryEvent
	msg    kafka.Message
	parsed bool
}

type topicPartition struct {
	topic string
	part  int32
}

// ReorderBuffer holds events briefly and emits them sorted by sequence number,
// correcting for out-of-order delivery across distributed bots. A semaphore
// bounds buffered events so TimescaleDB stalls apply backpressure to Kafka
// fetching instead of growing memory without bound.
type ReorderBuffer struct {
	mu       sync.Mutex
	pending  []pendingEvent
	sem      chan struct{}
	flushFn  func([]model.TelemetryEvent) error
	commitFn func([]kafka.Message) // invoked after flushFn succeeds; may be nil
	hold     time.Duration
	stopCh   <-chan struct{}
}

// NewReorderBuffer constructs a buffer that flushes sorted batches every hold.
func NewReorderBuffer(hold time.Duration, flushFn func([]model.TelemetryEvent) error) *ReorderBuffer {
	return &ReorderBuffer{
		flushFn: flushFn,
		hold:    hold,
		sem:     make(chan struct{}, defaultBufferCapacity),
	}
}

// SetCommitFn registers the offset-commit callback run after each flush has been
// handled by flushFn. It is set separately from the constructor so the buffer
// can be unit tested without Kafka.
func (rb *ReorderBuffer) SetCommitFn(fn func([]kafka.Message)) { rb.commitFn = fn }

// SetStopCh sets the stop channel checked during flush retry backoff.
func (rb *ReorderBuffer) SetStopCh(stop <-chan struct{}) {
	rb.mu.Lock()
	rb.stopCh = stop
	rb.mu.Unlock()
}

// Add enqueues a decoded event and the message it came from, blocking when the
// buffer is full to apply backpressure to the Kafka consumer.
func (rb *ReorderBuffer) Add(e model.TelemetryEvent, msg kafka.Message) {
	rb.sem <- struct{}{}
	rb.mu.Lock()
	rb.pending = append(rb.pending, pendingEvent{event: e, msg: msg, parsed: true})
	rb.mu.Unlock()
}

// AddUnparsed enqueues a message that failed to decode. It produces no event but
// is committed in order on the next flush so it is dropped exactly once instead
// of being redelivered forever.
func (rb *ReorderBuffer) AddUnparsed(msg kafka.Message) {
	rb.sem <- struct{}{}
	rb.mu.Lock()
	rb.pending = append(rb.pending, pendingEvent{msg: msg, parsed: false})
	rb.mu.Unlock()
}

// Len reports the number of buffered entries. Used in tests.
func (rb *ReorderBuffer) Len() int {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return len(rb.pending)
}

// Run flushes sorted batches until stop is closed, then flushes once more.
func (rb *ReorderBuffer) Run(stop <-chan struct{}) {
	rb.SetStopCh(stop)
	t := time.NewTicker(rb.hold)
	defer t.Stop()
	for {
		select {
		case <-stop:
			rb.flush()
			return
		case <-t.C:
			rb.flush()
		}
	}
}

func (rb *ReorderBuffer) release(n int) {
	for i := 0; i < n; i++ {
		<-rb.sem
	}
}

func (rb *ReorderBuffer) flush() {
	rb.mu.Lock()
	if len(rb.pending) == 0 {
		rb.mu.Unlock()
		return
	}
	batch := rb.pending
	rb.pending = nil
	stopCh := rb.stopCh
	rb.mu.Unlock()
	defer rb.release(len(batch))

	sort.SliceStable(batch, func(i, j int) bool {
		return batch[i].event.SequenceNumber < batch[j].event.SequenceNumber
	})

	events := make([]model.TelemetryEvent, 0, len(batch))
	maxByTP := make(map[topicPartition]kafka.Message)
	for _, pe := range batch {
		if pe.parsed {
			events = append(events, pe.event)
		}
		k := topicPartition{topic: pe.msg.Topic, part: int32(pe.msg.Partition)}
		if cur, ok := maxByTP[k]; !ok || pe.msg.Offset > cur.Offset {
			maxByTP[k] = pe.msg
		}
	}

	// Persist synchronously first, retrying with exponential backoff until the
	// batch succeeds or stop closes so batch N+1 can never commit past a failed
	// batch N.
	if len(events) > 0 && rb.flushFn != nil {
		backoff := flushRetryInitial
		for {
			err := rb.flushFn(events)
			if err == nil {
				break
			}
			if stopCh != nil {
				select {
				case <-stopCh:
					return
				default:
				}
			}
			timer := time.NewTimer(backoff)
			if stopCh != nil {
				select {
				case <-stopCh:
					timer.Stop()
					return
				case <-timer.C:
				}
			} else {
				<-timer.C
			}
			backoff *= 2
			if backoff > flushRetryMax {
				backoff = flushRetryMax
			}
		}
	}

	if rb.commitFn != nil && len(maxByTP) > 0 {
		commits := make([]kafka.Message, 0, len(maxByTP))
		for _, m := range maxByTP {
			commits = append(commits, m)
		}
		rb.commitFn(commits)
	}
}
