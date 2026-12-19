package handlers

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/lob-bench/control-plane/scorer"
)

// GetLeaderboard handles GET /v1/leaderboard, returning Redis cached output or
// computing live rankings via the unified scorer package on cache miss.
func (h *Handlers) GetLeaderboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if h.d.Redis != nil {
		if cached, err := h.d.Redis.Get(ctx, "leaderboard:cached").Bytes(); err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached)
			return
		}
	}

	entries, err := h.d.Scorer.Compute(ctx)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	now := time.Now().UnixMilli()
	upd := scorer.Update{
		Type:      "leaderboard_update",
		Timestamp: now,
		UpdatedAt: now,
		Entries:   entries,
	}
	body, _ := json.Marshal(upd)
	if h.d.Redis != nil {
		h.d.Redis.Set(ctx, "leaderboard:cached", body, 500*time.Millisecond)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
