package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/repository"
)

// Recovery owns periodic heartbeats and Postgres-backed orphan recovery.
type Recovery struct {
	cfg         Config
	repo        TestStore
	redis       *redis.Client
	sm          *TestStateMachine
	logger      *slog.Logger
	client      *http.Client
	healthCheck func(ctx context.Context, ip string, port int) bool
}

// NewRecovery constructs the crash-recovery worker.
func NewRecovery(cfg Config, repo TestStore, rdb *redis.Client, sm *TestStateMachine, logger *slog.Logger) *Recovery {
	r := &Recovery{
		cfg:    cfg,
		repo:   repo,
		redis:  rdb,
		sm:     sm,
		logger: logger,
		client: &http.Client{Timeout: 2 * time.Second},
	}
	r.healthCheck = r.httpContainerHealthy
	return r
}

// WriteHeartbeats updates last_heartbeat_at for tests owned by this instance.
func (r *Recovery) WriteHeartbeats(ctx context.Context) {
	t := time.NewTicker(time.Duration(r.cfg.HeartbeatSeconds) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for testID := range r.sm.ActiveTests() {
				owned, err := r.repo.Heartbeat(ctx, testID, r.cfg.InstanceID)
				if err == nil && !owned {
					r.sm.DropLocal(testID)
					continue
				}
				if r.redis != nil {
					r.redis.Set(ctx, "orchestrator_heartbeat:"+testID, r.cfg.InstanceID, 30*time.Second)
				}
			}
		}
	}
}

// DetectOrphans polls Postgres for stale running tests and recovers or ends them.
func (r *Recovery) DetectOrphans(ctx context.Context) {
	t := time.NewTicker(time.Duration(r.cfg.OrphanDetectSecs) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.recoverOnce(ctx)
		}
	}
}

func (r *Recovery) recoverOnce(ctx context.Context) {
	orphans, err := r.repo.FindOrphans(ctx, r.cfg.OrphanDetectSecs)
	if err != nil {
		r.logger.Error("find orphans", "error", err)
		return
	}
	for _, o := range orphans {
		if r.redis != nil {
			ok, err := r.redis.SetNX(ctx, "lock:recover:"+o.ID, r.cfg.InstanceID, 30*time.Second).Result()
			if err != nil || !ok {
				continue
			}
		}
		r.recoverOrphan(ctx, o)
		if r.redis != nil {
			r.redis.Del(ctx, "lock:recover:"+o.ID)
		}
	}
}

func (r *Recovery) recoverOrphan(ctx context.Context, o *repository.Test) {
	r.logger.Info("recovering orphaned test", "test_id", o.ID, "last_heartbeat", o.LastHeartbeatAt)

	ip, port := "", 0
	if o.TargetIP != nil {
		ip = *o.TargetIP
	}
	if o.TargetPort != nil {
		port = *o.TargetPort
	}

	if ip == "" || port <= 0 || !r.healthCheck(ctx, ip, port) {
		_ = r.sm.FailTest(ctx, o.ID, "container_unavailable_after_recovery")
		return
	}

	remaining := remainingDuration(o, r.cfg.DefaultDurationSec)
	if remaining > 0 && o.Status != "stopping" {
		claimed, err := r.repo.ClaimRecovery(ctx, o.ID, r.cfg.InstanceID)
		if err != nil {
			r.logger.Error("claim recovery failed", "test_id", o.ID, "error", err)
			return
		}
		if !claimed {
			r.logger.Info("orphan recovery skipped (status changed)", "test_id", o.ID)
			return
		}
		r.sm.RegisterRecoveredTimer(o.ID, o.ContestantID, remaining)
		orphansRecovered.Inc()
		r.logger.Info("orphan re-registered", "test_id", o.ID, "remaining", remaining)
		return
	}
	if o.Status == "stopping" {
		score := 0.0
		if r.sm.scorer != nil {
			if s, err := r.sm.scorer.ComputeContestantScore(ctx, o.ContestantID); err == nil {
				score = s
			}
		}
		_ = r.repo.MarkEnded(ctx, o.ID, score)
		if r.redis != nil {
			r.redis.HSet(ctx, "metrics:"+o.ContestantID, "test_status", "completed", "composite_score", score)
		}
		r.sm.DropLocal(o.ID)
		return
	}
	_ = r.sm.StopTest(ctx, o.ID, "recovered_past_duration")
}

func remainingDuration(o *repository.Test, defaultSec int) time.Duration {
	if o.StartedAt == nil {
		return 0
	}
	durSec := o.DurationSeconds
	if durSec <= 0 {
		durSec = defaultSec
	}
	return time.Duration(durSec)*time.Second - time.Since(*o.StartedAt)
}

func (r *Recovery) httpContainerHealthy(ctx context.Context, ip string, port int) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/health", ip, port), nil)
	if err != nil {
		return false
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
