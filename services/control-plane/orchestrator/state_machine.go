// Package orchestrator manages the test lifecycle state machine, crash recovery,
// and Kafka command/event coordination.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/repository"
)

// ErrConcurrentModification indicates a CAS status transition lost a race.
var ErrConcurrentModification = errors.New("concurrent modification")

var (
	testsStarted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "orchestrator_tests_started_total",
		Help: "Total tests started.",
	})
	testsCompleted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "orchestrator_tests_completed_total",
		Help: "Total tests completed.",
	})
	testsFailed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "orchestrator_tests_failed_total",
		Help: "Total tests failed.",
	})
	orphansRecovered = promauto.NewCounter(prometheus.CounterOpts{
		Name: "orchestrator_orphans_recovered_total",
		Help: "Total orphaned tests recovered after a crash.",
	})
	activeTestsGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "orchestrator_active_tests",
		Help: "Locally-owned running tests.",
	})
)

// StartTestRequest is passed synchronously from POST /v1/tests (or auto-trigger)
// to transition pending -> running and dispatch bots via Kafka.
type StartTestRequest struct {
	TestID          string   `json:"test_id"`
	ContestantID    string   `json:"contestant_id"`
	TargetIP        string   `json:"target_ip"`
	TargetPort      int      `json:"target_port"`
	DurationSeconds int      `json:"duration_seconds"`
	BotCount        int      `json:"bot_count"`
	BotPersonas     []string `json:"bot_personas"`
}

// DispatchTestEvent is emitted to test-commands for bot-fleet.
type DispatchTestEvent struct {
	Event           string   `json:"event"`
	TestID          string   `json:"test_id"`
	ContestantID    string   `json:"contestant_id"`
	TargetIP        string   `json:"target_ip"`
	TargetPort      int      `json:"target_port"`
	DurationSeconds int      `json:"duration_seconds"`
	BotCount        int      `json:"bot_count"`
	BotPersonas     []string `json:"bot_personas"`
}

// StopTestEvent is emitted to test-commands when a test completes or fails.
type StopTestEvent struct {
	Event  string `json:"event"`
	TestID string `json:"test_id"`
	Reason string `json:"reason"`
}

// EventProducer publishes test lifecycle commands to Kafka.
type EventProducer interface {
	Produce(ctx context.Context, topic string, key, value []byte) error
}

// ScoreComputer calculates a contestant's composite score using the single scorer.
type ScoreComputer interface {
	ComputeContestantScore(ctx context.Context, contestantID string) (float64, error)
}

// TestStore is the minimal persistence interface required by the orchestrator.
type TestStore interface {
	Create(ctx context.Context, t *repository.Test) error
	GetByID(ctx context.Context, id string) (*repository.Test, error)
	GetActiveByContestantID(ctx context.Context, contestantID string) (*repository.Test, error)
	CASStatus(ctx context.Context, testID, from, to, instanceID string) (bool, error)
	CASStatusFrom(ctx context.Context, testID string, from []string, to, instanceID string) (bool, error)
	SetFailureReason(ctx context.Context, testID, reason string) error
	MarkEnded(ctx context.Context, testID string, score float64) error
	Heartbeat(ctx context.Context, testID, instanceID string) (bool, error)
	FindOrphans(ctx context.Context, staleSeconds int) ([]*repository.Test, error)
	ClaimRecovery(ctx context.Context, testID, instanceID string) (bool, error)
	GetContestantName(ctx context.Context, contestantID string) string
}

// Config holds orchestrator loop settings.
type Config struct {
	InstanceID         string
	TestCommandsTopic  string
	HeartbeatSeconds   int
	OrphanDetectSecs   int
	AutoTriggerTests   bool
	DefaultDurationSec int
	DefaultBotCount    int
	FinalFlushDelay    time.Duration
}

// TestStateMachine owns pending -> running -> completed/failed transitions,
// test duration timers, final scoring, and DISPATCH_TEST/STOP_TEST emission.
type TestStateMachine struct {
	mu          sync.RWMutex
	cfg         Config
	repo        TestStore
	redis       *redis.Client
	producer    EventProducer
	scorer      ScoreComputer
	logger      *slog.Logger
	activeTests map[string]string // testID -> contestantID
	timers      map[string]*time.Timer
}

// NewStateMachine constructs the state machine.
func NewStateMachine(cfg Config, repo TestStore, rdb *redis.Client, producer EventProducer, sc ScoreComputer, logger *slog.Logger) *TestStateMachine {
	if cfg.FinalFlushDelay == 0 {
		// Callers in production pass non-zero; tests can set -1 to skip sleep.
		cfg.FinalFlushDelay = 1500 * time.Millisecond
	}
	return &TestStateMachine{
		cfg:         cfg,
		repo:        repo,
		redis:       rdb,
		producer:    producer,
		scorer:      sc,
		logger:      logger,
		activeTests: make(map[string]string),
		timers:      make(map[string]*time.Timer),
	}
}

// ActiveTests returns a snapshot of locally owned testID -> contestantID pairs.
func (sm *TestStateMachine) ActiveTests() map[string]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	res := make(map[string]string, len(sm.activeTests))
	for k, v := range sm.activeTests {
		res[k] = v
	}
	return res
}

// DropLocal stops and removes any local timer/tracking entry if another replica
// took ownership or closed the test.
func (sm *TestStateMachine) DropLocal(testID string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if timer, exists := sm.timers[testID]; exists {
		timer.Stop()
		delete(sm.timers, testID)
	}
	delete(sm.activeTests, testID)
	activeTestsGauge.Set(float64(len(sm.activeTests)))
}

// RegisterRecoveredTimer re-arms a duration timer for a recovered orphan test.
func (sm *TestStateMachine) RegisterRecoveredTimer(testID, contestantID string, remaining time.Duration) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if old, ok := sm.timers[testID]; ok {
		old.Stop()
	}
	sm.activeTests[testID] = contestantID
	sm.timers[testID] = time.AfterFunc(remaining, func() {
		_ = sm.StopTest(context.Background(), testID, "duration_elapsed")
	})
	activeTestsGauge.Set(float64(len(sm.activeTests)))
}

// StartTest transitions pending -> running in Postgres, clears stale Redis
// metrics (preserving contestant_name), arms the duration timer, and publishes
// DISPATCH_TEST to test-commands.
func (sm *TestStateMachine) StartTest(ctx context.Context, req StartTestRequest) error {
	ok, err := sm.repo.CASStatus(ctx, req.TestID, "pending", "running", sm.cfg.InstanceID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrConcurrentModification
	}

	sm.mu.Lock()
	sm.activeTests[req.TestID] = req.ContestantID
	dur := time.Duration(req.DurationSeconds) * time.Second
	if dur <= 0 {
		dur = time.Duration(sm.cfg.DefaultDurationSec) * time.Second
	}
	sm.timers[req.TestID] = time.AfterFunc(dur, func() {
		_ = sm.StopTest(context.Background(), req.TestID, "duration_elapsed")
	})
	activeTestsGauge.Set(float64(len(sm.activeTests)))
	sm.mu.Unlock()

	testsStarted.Inc()
	sm.resetContestantRedisMetrics(ctx, req.ContestantID)

	if err := sm.publishDispatch(ctx, req); err != nil {
		sm.logger.Error("failed to publish DISPATCH_TEST; failing test", "test_id", req.TestID, "error", err)
		_ = sm.FailTest(context.Background(), req.TestID, "dispatch_failed: "+err.Error())
		return err
	}
	sm.logger.Info("test started", "test_id", req.TestID, "contestant_id", req.ContestantID, "duration_s", req.DurationSeconds)
	return nil
}

// StopTest transitions running -> stopping, publishes STOP_TEST, waits briefly
// for telemetry to settle, computes final_score via the shared scorer, and
// atomically stamps status='completed', ended_at, and final_score in Postgres.
func (sm *TestStateMachine) StopTest(ctx context.Context, testID, reason string) error {
	ok, err := sm.repo.CASStatus(ctx, testID, "running", "stopping", sm.cfg.InstanceID)
	if err != nil {
		return err
	}

	sm.mu.Lock()
	if timer, exists := sm.timers[testID]; exists {
		timer.Stop()
		delete(sm.timers, testID)
	}
	contestantID := sm.activeTests[testID]
	delete(sm.activeTests, testID)
	activeTestsGauge.Set(float64(len(sm.activeTests)))
	sm.mu.Unlock()

	if !ok {
		return ErrConcurrentModification
	}

	if contestantID == "" {
		if row, err := sm.repo.GetByID(ctx, testID); err == nil && row != nil {
			contestantID = row.ContestantID
		}
	}

	if err := sm.publishStop(ctx, testID, contestantID, reason); err != nil {
		sm.logger.Warn("failed to publish STOP_TEST", "test_id", testID, "error", err)
	}

	if sm.cfg.FinalFlushDelay > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(sm.cfg.FinalFlushDelay):
		}
	}

	finalScore := 0.0
	if sm.scorer != nil && contestantID != "" {
		if score, err := sm.scorer.ComputeContestantScore(ctx, contestantID); err == nil {
			finalScore = score
		}
	}

	if err := sm.repo.MarkEnded(ctx, testID, finalScore); err != nil {
		sm.logger.Warn("mark ended failed", "test_id", testID, "error", err)
	}
	if sm.redis != nil && contestantID != "" {
		sm.redis.HSet(ctx, "metrics:"+contestantID,
			"test_status", "completed",
			"composite_score", finalScore,
			"last_updated_ns", time.Now().UnixNano(),
		)
	}

	testsCompleted.Inc()
	sm.logger.Info("test completed", "test_id", testID, "reason", reason, "final_score", finalScore)
	return nil
}

// FailTest transitions running|stopping -> failed, records the failure reason,
// marks Redis test_status=failed, and notifies bot-fleet via STOP_TEST.
func (sm *TestStateMachine) FailTest(ctx context.Context, testID, reason string) error {
	ok, err := sm.repo.CASStatusFrom(ctx, testID, []string{"running", "stopping"}, "failed", sm.cfg.InstanceID)
	if err != nil {
		return err
	}

	sm.mu.Lock()
	if timer, exists := sm.timers[testID]; exists {
		timer.Stop()
		delete(sm.timers, testID)
	}
	contestantID := sm.activeTests[testID]
	delete(sm.activeTests, testID)
	activeTestsGauge.Set(float64(len(sm.activeTests)))
	sm.mu.Unlock()

	if !ok {
		return ErrConcurrentModification
	}

	if contestantID == "" {
		if row, err := sm.repo.GetByID(ctx, testID); err == nil && row != nil {
			contestantID = row.ContestantID
		}
	}

	_ = sm.repo.SetFailureReason(ctx, testID, reason)
	if sm.redis != nil && contestantID != "" {
		sm.redis.HSet(ctx, "metrics:"+contestantID,
			"test_status", "failed",
			"last_updated_ns", time.Now().UnixNano(),
		)
	}

	testsFailed.Inc()
	sm.logger.Info("test failed", "test_id", testID, "reason", reason)
	return sm.publishStop(ctx, testID, contestantID, reason)
}

func (sm *TestStateMachine) resetContestantRedisMetrics(ctx context.Context, contestantID string) {
	if sm.redis == nil {
		return
	}
	name, _ := sm.redis.HGet(ctx, "metrics:"+contestantID, "contestant_name").Result()
	if name == "" {
		name = sm.repo.GetContestantName(ctx, contestantID)
	}
	pipe := sm.redis.Pipeline()
	pipe.Del(ctx, "metrics:"+contestantID)
	args := []any{
		"test_status", "running",
		"last_updated_ns", time.Now().UnixNano(),
	}
	if name != "" {
		args = append(args, "contestant_name", name)
	}
	pipe.HSet(ctx, "metrics:"+contestantID, args...)
	pipe.SAdd(ctx, "leaderboard:active_contestants", contestantID)
	_, _ = pipe.Exec(ctx)
}

func (sm *TestStateMachine) publishDispatch(ctx context.Context, req StartTestRequest) error {
	if sm.producer == nil {
		return nil
	}
	ev := DispatchTestEvent{
		Event:           "DISPATCH_TEST",
		TestID:          req.TestID,
		ContestantID:    req.ContestantID,
		TargetIP:        req.TargetIP,
		TargetPort:      req.TargetPort,
		DurationSeconds: req.DurationSeconds,
		BotCount:        req.BotCount,
		BotPersonas:     req.BotPersonas,
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return sm.producer.Produce(ctx, sm.cfg.TestCommandsTopic, []byte(req.ContestantID), b)
}

func (sm *TestStateMachine) publishStop(ctx context.Context, testID, contestantID, reason string) error {
	if sm.producer == nil {
		return nil
	}
	ev := StopTestEvent{
		Event:  "STOP_TEST",
		TestID: testID,
		Reason: reason,
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	key := contestantID
	if key == "" {
		key = testID
	}
	return sm.producer.Produce(ctx, sm.cfg.TestCommandsTopic, []byte(key), b)
}
