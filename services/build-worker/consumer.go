package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/segmentio/kafka-go"
)

type partitionKey struct {
	topic string
	part  int
}

type pendingBuild struct {
	msg  kafka.Message
	done bool
}

// offsetTracker ensures concurrent builds commit only up to the highest
// contiguous completed offset per partition so a fast build at N+1 never
// commits past an in-flight slow build at N.
type offsetTracker struct {
	mu      sync.Mutex
	pending map[partitionKey][]*pendingBuild
}

func newOffsetTracker() *offsetTracker {
	return &offsetTracker{pending: make(map[partitionKey][]*pendingBuild)}
}

func (ot *offsetTracker) Track(msg kafka.Message) *pendingBuild {
	ot.mu.Lock()
	defer ot.mu.Unlock()
	k := partitionKey{topic: msg.Topic, part: msg.Partition}
	pb := &pendingBuild{msg: msg}
	ot.pending[k] = append(ot.pending[k], pb)
	return pb
}

func (ot *offsetTracker) Complete(pb *pendingBuild) (kafka.Message, bool) {
	ot.mu.Lock()
	defer ot.mu.Unlock()
	pb.done = true
	k := partitionKey{topic: pb.msg.Topic, part: pb.msg.Partition}
	q := ot.pending[k]
	var commitMsg kafka.Message
	advanced := false
	idx := 0
	for idx < len(q) && q[idx].done {
		commitMsg = q[idx].msg
		advanced = true
		idx++
	}
	if idx > 0 {
		remaining := append([]*pendingBuild(nil), q[idx:]...)
		if len(remaining) == 0 {
			delete(ot.pending, k)
		} else {
			ot.pending[k] = remaining
		}
	}
	return commitMsg, advanced
}

// Consumer reads build jobs and dispatches them to a bounded worker pool.
type Consumer struct {
	reader  *kafka.Reader
	logger  *slog.Logger
	worker  *Worker
	sem     chan struct{}
	tracker *offsetTracker
}

// NewConsumer constructs the consumer group reader.
func NewConsumer(cfg Config, logger *slog.Logger, worker *Worker) *Consumer {
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     strings.Split(cfg.KafkaBrokers, ","),
		GroupID:     cfg.ConsumerGroupID,
		Topic:       cfg.BuildJobsTopic,
		MinBytes:    1,
		MaxBytes:    10 << 20,
		StartOffset: kafka.FirstOffset,
	})
	return &Consumer{
		reader:  r,
		logger:  logger,
		worker:  worker,
		sem:     make(chan struct{}, cfg.MaxConcurrentBuild),
		tracker: newOffsetTracker(),
	}
}

// Run consumes until the context is cancelled. Offsets are committed only
// contiguously after ProcessBuild returns without cancellation (at-least-once).
func (c *Consumer) Run(ctx context.Context) error {
	for {
		msg, err := c.reader.FetchMessage(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			c.logger.Error("fetch message", "error", err)
			continue
		}

		pb := c.tracker.Track(msg)
		var job BuildJob
		if err := json.Unmarshal(msg.Value, &job); err != nil {
			c.logger.Error("bad build job", "error", err)
			if cm, ok := c.tracker.Complete(pb); ok {
				_ = c.reader.CommitMessages(ctx, cm) // poison message - skip it
			}
			continue
		}

		c.sem <- struct{}{}
		go func(entry *pendingBuild, j BuildJob) {
			defer func() { <-c.sem }()
			c.worker.ProcessBuild(ctx, j)
			// Never commit a build interrupted by shutdown; let Kafka redeliver.
			if ctx.Err() != nil {
				return
			}
			if cm, ok := c.tracker.Complete(entry); ok {
				if err := c.reader.CommitMessages(context.Background(), cm); err != nil {
					c.logger.Error("commit offset", "error", err)
				}
			}
		}(pb, job)
	}
}

// Close closes the reader.
func (c *Consumer) Close() error { return c.reader.Close() }
