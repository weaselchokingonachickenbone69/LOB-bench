package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/lob-bench/control-plane/repository"
)

type memTestStore struct {
	mu          sync.Mutex
	tests       map[string]*repository.Test
	names       map[string]string
	claimedBy   map[string]string
	endedCalled bool
	lastEndedID string
	lastScore   float64
}

func newMemTestStore() *memTestStore {
	return &memTestStore{
		tests:     make(map[string]*repository.Test),
		names:     make(map[string]string),
		claimedBy: make(map[string]string),
	}
}

func (m *memTestStore) Create(_ context.Context, t *repository.Test) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *t
	m.tests[t.ID] = &cp
	return nil
}

func (m *memTestStore) GetByID(_ context.Context, id string) (*repository.Test, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tests[id]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *t
	return &cp, nil
}

func (m *memTestStore) GetActiveByContestantID(_ context.Context, contestantID string) (*repository.Test, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tests {
		if t.ContestantID == contestantID && (t.Status == "pending" || t.Status == "running" || t.Status == "stopping") {
			cp := *t
			return &cp, nil
		}
	}
	return nil, errors.New("no active test")
}

func (m *memTestStore) CASStatus(_ context.Context, testID, from, to, instanceID string) (bool, error) {
	return m.CASStatusFrom(context.Background(), testID, []string{from}, to, instanceID)
}

func (m *memTestStore) CASStatusFrom(_ context.Context, testID string, from []string, to, instanceID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tests[testID]
	if !ok {
		return false, nil
	}
	matched := false
	for _, f := range from {
		if t.Status == f {
			matched = true
			break
		}
	}
	if !matched {
		return false, nil
	}
	t.Status = to
	t.OrchestratorInstanceID = &instanceID
	if to == "running" {
		now := time.Now()
		t.StartedAt = &now
		t.LastHeartbeatAt = &now
	}
	return true, nil
}

func (m *memTestStore) SetFailureReason(_ context.Context, testID, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tests[testID]; ok {
		t.FailureReason = &reason
		now := time.Now()
		t.EndedAt = &now
	}
	return nil
}

func (m *memTestStore) MarkEnded(_ context.Context, testID string, score float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endedCalled = true
	m.lastEndedID = testID
	m.lastScore = score
	if t, ok := m.tests[testID]; ok {
		now := time.Now()
		t.Status = "completed"
		t.EndedAt = &now
		t.FinalScore = &score
	}
	return nil
}

func (m *memTestStore) Heartbeat(_ context.Context, testID, instanceID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tests[testID]
	if !ok || t.OrchestratorInstanceID == nil || *t.OrchestratorInstanceID != instanceID || (t.Status != "running" && t.Status != "stopping") {
		return false, nil
	}
	now := time.Now()
	t.LastHeartbeatAt = &now
	return true, nil
}

func (m *memTestStore) FindOrphans(_ context.Context, staleSeconds int) ([]*repository.Test, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().Add(-time.Duration(staleSeconds) * time.Second)
	var out []*repository.Test
	for _, t := range m.tests {
		if (t.Status == "running" || t.Status == "stopping") && (t.LastHeartbeatAt == nil || t.LastHeartbeatAt.Before(cutoff)) {
			cp := *t
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (m *memTestStore) ClaimRecovery(_ context.Context, testID, instanceID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tests[testID]
	if !ok || (t.Status != "running" && t.Status != "stopping") {
		return false, nil
	}
	m.claimedBy[testID] = instanceID
	t.OrchestratorInstanceID = &instanceID
	now := time.Now()
	t.LastHeartbeatAt = &now
	return true, nil
}

func (m *memTestStore) GetContestantName(_ context.Context, contestantID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.names[contestantID]
}

type recordedMsg struct {
	topic string
	key   string
	value []byte
}

type fakeProducer struct {
	mu   sync.Mutex
	msgs []recordedMsg
	err  error
}

func (p *fakeProducer) Produce(_ context.Context, topic string, key, value []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.msgs = append(p.msgs, recordedMsg{topic: topic, key: string(key), value: append([]byte(nil), value...)})
	return nil
}

func (p *fakeProducer) events() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.msgs))
	for _, m := range p.msgs {
		var env struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal(m.value, &env)
		out = append(out, env.Event)
	}
	return out
}

type fixedScorer struct {
	score float64
}

func (s fixedScorer) ComputeContestantScore(_ context.Context, _ string) (float64, error) {
	return s.score, nil
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testCfg() Config {
	return Config{
		InstanceID:         "inst-1",
		TestCommandsTopic:  "test-commands",
		HeartbeatSeconds:   10,
		OrphanDetectSecs:   60,
		DefaultDurationSec: 30,
		DefaultBotCount:    10,
		FinalFlushDelay:    -1, // skip sleep in unit tests
	}
}

func TestStateMachine_StartAndStopLifecycle(t *testing.T) {
	store := newMemTestStore()
	prod := &fakeProducer{}
	sm := NewStateMachine(testCfg(), store, nil, prod, fixedScorer{score: 87.5}, testLogger())

	ip := "10.0.0.5"
	port := 8080
	_ = store.Create(context.Background(), &repository.Test{
		ID:              "test_1",
		SubmissionID:    "sub_1",
		ContestantID:    "c_alice",
		Status:          "pending",
		DurationSeconds: 60,
		TargetIP:        &ip,
		TargetPort:      &port,
	})

	req := StartTestRequest{
		TestID:          "test_1",
		ContestantID:    "c_alice",
		TargetIP:        ip,
		TargetPort:      port,
		DurationSeconds: 60,
		BotCount:        20,
		BotPersonas:     []string{"market_maker"},
	}
	if err := sm.StartTest(context.Background(), req); err != nil {
		t.Fatalf("StartTest failed: %v", err)
	}

	// Second start on the same test must lose the CAS race and emit nothing.
	if err := sm.StartTest(context.Background(), req); !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification, got %v", err)
	}

	active := sm.ActiveTests()
	if active["test_1"] != "c_alice" {
		t.Fatalf("expected test_1 in activeTests, got %+v", active)
	}

	if err := sm.StopTest(context.Background(), "test_1", "duration_elapsed"); err != nil {
		t.Fatalf("StopTest failed: %v", err)
	}
	if len(sm.ActiveTests()) != 0 {
		t.Fatalf("expected activeTests empty after stop, got %+v", sm.ActiveTests())
	}

	row, _ := store.GetByID(context.Background(), "test_1")
	if row.Status != "completed" || row.EndedAt == nil || row.FinalScore == nil || *row.FinalScore != 87.5 {
		t.Fatalf("unexpected final test row: %+v", row)
	}

	evs := prod.events()
	if len(evs) != 2 || evs[0] != "DISPATCH_TEST" || evs[1] != "STOP_TEST" {
		t.Fatalf("unexpected events published: %v", evs)
	}
	if prod.msgs[0].topic != "test-commands" || prod.msgs[1].topic != "test-commands" {
		t.Fatalf("expected test-commands topic, got %v", prod.msgs)
	}
	if prod.msgs[0].key != "c_alice" || prod.msgs[1].key != "c_alice" {
		t.Fatalf("expected DISPATCH_TEST and STOP_TEST keyed by contestantID c_alice, got %q and %q", prod.msgs[0].key, prod.msgs[1].key)
	}
}

func TestStateMachine_DispatchFailureFailsTest(t *testing.T) {
	store := newMemTestStore()
	prod := &fakeProducer{err: errors.New("kafka down")}
	sm := NewStateMachine(testCfg(), store, nil, prod, fixedScorer{}, testLogger())

	_ = store.Create(context.Background(), &repository.Test{
		ID:              "test_err",
		SubmissionID:    "sub_1",
		ContestantID:    "c_bob",
		Status:          "pending",
		DurationSeconds: 30,
	})

	err := sm.StartTest(context.Background(), StartTestRequest{
		TestID:          "test_err",
		ContestantID:    "c_bob",
		DurationSeconds: 30,
	})
	if err == nil {
		t.Fatal("expected dispatch error")
	}

	row, _ := store.GetByID(context.Background(), "test_err")
	if row.Status != "failed" {
		t.Fatalf("expected status failed when dispatch fails, got %s", row.Status)
	}
	if len(sm.ActiveTests()) != 0 {
		t.Fatalf("activeTests should be cleared on dispatch failure")
	}
}

func TestRecovery_ReRegistersHealthyAndStopsOrFailsStale(t *testing.T) {
	store := newMemTestStore()
	prod := &fakeProducer{}
	cfg := testCfg()
	sm := NewStateMachine(cfg, store, nil, prod, fixedScorer{score: 91.2}, testLogger())
	rec := NewRecovery(cfg, store, nil, sm, testLogger())

	staleHB := time.Now().Add(-2 * time.Minute)
	recentStart := time.Now().Add(-10 * time.Second)
	oldStart := time.Now().Add(-120 * time.Second)
	ipHealthy := "172.20.0.10"
	ipDead := "172.20.0.11"
	port := 8080

	rec.healthCheck = func(_ context.Context, ip string, _ int) bool {
		return ip == ipHealthy
	}

	store.tests["t_recover"] = &repository.Test{
		ID: "t_recover", ContestantID: "c1", Status: "running",
		DurationSeconds: 60, TargetIP: &ipHealthy, TargetPort: &port,
		StartedAt: &recentStart, LastHeartbeatAt: &staleHB,
	}
	store.tests["t_expired"] = &repository.Test{
		ID: "t_expired", ContestantID: "c2", Status: "running",
		DurationSeconds: 30, TargetIP: &ipHealthy, TargetPort: &port,
		StartedAt: &oldStart, LastHeartbeatAt: &staleHB,
	}
	store.tests["t_dead"] = &repository.Test{
		ID: "t_dead", ContestantID: "c3", Status: "running",
		DurationSeconds: 60, TargetIP: &ipDead, TargetPort: &port,
		StartedAt: &recentStart, LastHeartbeatAt: &staleHB,
	}
	store.tests["t_stopping_dead"] = &repository.Test{
		ID: "t_stopping_dead", ContestantID: "c4", Status: "stopping",
		DurationSeconds: 60, TargetIP: &ipDead, TargetPort: &port,
		StartedAt: &recentStart, LastHeartbeatAt: &staleHB,
	}

	rec.recoverOnce(context.Background())

	if store.claimedBy["t_recover"] != cfg.InstanceID {
		t.Fatalf("expected t_recover claimed by %s, got %q", cfg.InstanceID, store.claimedBy["t_recover"])
	}
	if sm.ActiveTests()["t_recover"] != "c1" {
		t.Fatalf("expected t_recover registered in activeTests")
	}
	sm.DropLocal("t_recover") // stop timer before test returns

	if row, _ := store.GetByID(context.Background(), "t_expired"); row.Status != "completed" || row.FinalScore == nil || *row.FinalScore != 91.2 {
		t.Fatalf("expected t_expired completed with score 91.2, got %+v", row)
	}
	if row, _ := store.GetByID(context.Background(), "t_dead"); row.Status != "failed" || row.FailureReason == nil {
		t.Fatalf("expected t_dead failed, got %+v", row)
	}
	if row, _ := store.GetByID(context.Background(), "t_stopping_dead"); row.Status != "failed" || row.FailureReason == nil {
		t.Fatalf("expected t_stopping_dead failed, got %+v", row)
	}
}

func TestConsumer_ContainerCrashedFailsRemoteActiveTest(t *testing.T) {
	store := newMemTestStore()
	prod := &fakeProducer{}
	cfg := testCfg()
	sm := NewStateMachine(cfg, store, nil, prod, fixedScorer{}, testLogger())
	c := &Consumer{sm: sm, repo: store, cfg: cfg, logger: testLogger()}

	store.tests["t_remote"] = &repository.Test{
		ID: "t_remote", ContestantID: "c_dave", Status: "running", DurationSeconds: 60,
	}

	raw, _ := json.Marshal(ContainerCrashedEvent{
		Event: "CONTAINER_CRASHED", SubmissionID: "sub_9", ContestantID: "c_dave", Reason: "container died",
	})
	c.dispatch(context.Background(), raw)

	row, _ := store.GetByID(context.Background(), "t_remote")
	if row.Status != "failed" {
		t.Fatalf("expected remote running test failed on CONTAINER_CRASHED, got %s", row.Status)
	}
}
