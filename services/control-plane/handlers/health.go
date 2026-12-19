package handlers

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/lob-bench/control-plane/apierrors"
)

// Health handles GET /v1/health and /readyz, checking Redis, TimescaleDB, and Kafka config.
func (h *Handlers) Health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	var (
		mu     sync.Mutex
		states = map[string]string{}
		wg     sync.WaitGroup
	)
	set := func(name, state string) {
		mu.Lock()
		states[name] = state
		mu.Unlock()
	}

	wg.Add(3)
	go func() {
		defer wg.Done()
		if h.d.Redis == nil {
			set("redis", "disabled")
			return
		}
		if err := h.d.Redis.Ping(ctx).Err(); err != nil {
			set("redis", "down")
		} else {
			set("redis", "ok")
		}
	}()
	go func() {
		defer wg.Done()
		if h.d.DBPing == nil {
			set("db", "disabled")
			return
		}
		if err := h.d.DBPing(); err != nil {
			set("db", "down")
		} else {
			set("db", "ok")
		}
	}()
	go func() {
		defer wg.Done()
		if h.d.Producer == nil {
			set("kafka", "disabled")
		} else {
			set("kafka", "ok")
		}
	}()
	wg.Wait()

	healthy := true
	for _, s := range states {
		if s == "down" {
			healthy = false
		}
	}

	status := http.StatusOK
	overall := "ok"
	if !healthy {
		status = http.StatusServiceUnavailable
		overall = "degraded"
	}

	env := h.d.Environment
	if env == "" {
		env = "development"
	}

	apierrors.WriteJSON(w, status, map[string]any{
		"status":         overall,
		"service":        "control-plane",
		"version":        "2.0.0",
		"environment":    env,
		"uptime_seconds": time.Now().Unix() - h.d.StartedAt,
		"kafka":          states["kafka"],
		"redis":          states["redis"],
		"db":             states["db"],
	})
}
