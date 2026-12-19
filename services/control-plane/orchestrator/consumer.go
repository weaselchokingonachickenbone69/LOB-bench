package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"

	"github.com/lob-bench/control-plane/repository"
)

// ContainerReadyEvent is published by build-worker when a sandbox passes health check.
type ContainerReadyEvent struct {
	Event         string `json:"event"`
	SubmissionID  string `json:"submission_id"`
	ContestantID  string `json:"contestant_id"`
	ContainerIP   string `json:"container_ip"`
	ContainerPort int    `json:"container_port"`
	Status        string `json:"status"`
}

// ContainerCrashedEvent is published by build-worker when a running sandbox dies.
type ContainerCrashedEvent struct {
	Event        string `json:"event"`
	SubmissionID string `json:"submission_id"`
	ContestantID string `json:"contestant_id"`
	Reason       string `json:"reason"`
}

// Consumer reads build-worker events and sibling STOP_TEST commands from test-commands.
type Consumer struct {
	reader *kafka.Reader
	sm     *TestStateMachine
	repo   TestStore
	cfg    Config
	logger *slog.Logger
}

// NewConsumer constructs the Kafka consumer for build-worker events.
func NewConsumer(brokers, groupID string, cfg Config, repo TestStore, sm *TestStateMachine, logger *slog.Logger) *Consumer {
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     strings.Split(brokers, ","),
		GroupID:     groupID,
		Topic:       cfg.TestCommandsTopic,
		MinBytes:    1,
		MaxBytes:    10 << 20,
		StartOffset: kafka.FirstOffset,
	})
	return &Consumer{reader: r, sm: sm, repo: repo, cfg: cfg, logger: logger}
}

// Run consumes messages until ctx is cancelled.
func (c *Consumer) Run(ctx context.Context) error {
	for {
		msg, err := c.reader.ReadMessage(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			c.logger.Error("read message", "error", err)
			continue
		}
		c.dispatch(ctx, msg.Value)
	}
}

func (c *Consumer) dispatch(ctx context.Context, raw []byte) {
	var envelope struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		c.logger.Warn("bad event json", "error", err)
		return
	}

	switch envelope.Event {
	case "CONTAINER_READY":
		var ev ContainerReadyEvent
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		if !c.cfg.AutoTriggerTests {
			c.logger.Info("container ready, awaiting test start", "submission_id", ev.SubmissionID)
			return
		}
		testID := "test_" + uuid.Must(uuid.NewV7()).String()
		ip, port := ev.ContainerIP, ev.ContainerPort
		row := &repository.Test{
			ID:              testID,
			SubmissionID:    ev.SubmissionID,
			ContestantID:    ev.ContestantID,
			Status:          "pending",
			DurationSeconds: c.cfg.DefaultDurationSec,
			TargetIP:        &ip,
			TargetPort:      &port,
		}
		if err := c.repo.Create(ctx, row); err != nil {
			c.logger.Error("auto-trigger create test failed", "submission_id", ev.SubmissionID, "error", err)
			return
		}
		req := StartTestRequest{
			TestID:          testID,
			ContestantID:    ev.ContestantID,
			TargetIP:        ev.ContainerIP,
			TargetPort:      ev.ContainerPort,
			DurationSeconds: c.cfg.DefaultDurationSec,
			BotCount:        c.cfg.DefaultBotCount,
			BotPersonas:     []string{"market_maker", "aggressive_taker", "spammer", "whale"},
		}
		if err := c.sm.StartTest(ctx, req); err != nil && !errors.Is(err, ErrConcurrentModification) {
			c.logger.Error("auto-trigger start failed", "test_id", testID, "error", err)
		}

	case "CONTAINER_CRASHED":
		var ev ContainerCrashedEvent
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		seen := false
		for testID, contestant := range c.sm.ActiveTests() {
			if contestant == ev.ContestantID {
				seen = true
				_ = c.sm.FailTest(ctx, testID, "container_crashed")
			}
		}
		if !seen {
			if active, err := c.repo.GetActiveByContestantID(ctx, ev.ContestantID); err == nil && active != nil {
				_ = c.sm.FailTest(ctx, active.ID, "container_crashed")
			}
		}

	case "STOP_TEST":
		var ev StopTestEvent
		if json.Unmarshal(raw, &ev) == nil && ev.TestID != "" {
			c.sm.DropLocal(ev.TestID)
		}
	}
}

// Close closes the underlying Kafka reader.
func (c *Consumer) Close() error { return c.reader.Close() }
