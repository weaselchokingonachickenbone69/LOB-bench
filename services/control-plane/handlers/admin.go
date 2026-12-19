package handlers

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/lob-bench/control-plane/apierrors"
)

// RequireAdmin verifies the X-Admin-Key header in constant time.
func (h *Handlers) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Admin-Key")
		if subtle.ConstantTimeCompare([]byte(key), []byte(h.d.AdminAPIKey)) != 1 {
			apierrors.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// FreezeLeaderboard halts scorer updates for 24 hours.
func (h *Handlers) FreezeLeaderboard(w http.ResponseWriter, r *http.Request) {
	if h.d.Redis != nil {
		h.d.Redis.Set(r.Context(), "leaderboard:frozen", "1", 24*time.Hour)
	}
	apierrors.WriteJSON(w, http.StatusOK, map[string]string{"status": "frozen"})
}

// UnfreezeLeaderboard resumes scorer updates.
func (h *Handlers) UnfreezeLeaderboard(w http.ResponseWriter, r *http.Request) {
	if h.d.Redis != nil {
		h.d.Redis.Del(r.Context(), "leaderboard:frozen")
	}
	apierrors.WriteJSON(w, http.StatusOK, map[string]string{"status": "unfrozen"})
}

// SystemStatus returns Redis and active contestant counts for ops checks.
func (h *Handlers) SystemStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	redisOK := false
	var active int64
	var mem string
	var frozen bool

	if h.d.Redis != nil {
		redisOK = h.d.Redis.Ping(ctx).Err() == nil
		active, _ = h.d.Redis.SCard(ctx, "leaderboard:active_contestants").Result()
		if info, err := h.d.Redis.Info(ctx, "memory").Result(); err == nil {
			for _, line := range strings.Split(info, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "used_memory_human:") {
					mem = strings.TrimPrefix(line, "used_memory_human:")
					break
				}
			}
		}
		frozen = h.d.Redis.Exists(ctx, "leaderboard:frozen").Val() == 1
	}

	apierrors.WriteJSON(w, http.StatusOK, map[string]any{
		"redis":              map[string]any{"healthy": redisOK, "memory": mem},
		"active_contestants": active,
		"leaderboard_frozen": frozen,
	})
}

// Disqualify marks a contestant disqualified and removes them from active scoring.
func (h *Handlers) Disqualify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ContestantID string `json:"contestant_id"`
		Reason       string `json:"reason"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.ContestantID == "" {
		apierrors.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "contestant_id required"})
		return
	}
	if h.d.Redis != nil {
		h.d.Redis.Set(r.Context(), "disqualified:"+body.ContestantID, body.Reason, 0)
		h.d.Redis.SRem(r.Context(), "leaderboard:active_contestants", body.ContestantID)
	}
	apierrors.WriteJSON(w, http.StatusOK, map[string]string{"status": "disqualified", "contestant_id": body.ContestantID})
}

// ActiveTests returns the map of locally tracked running tests.
func (h *Handlers) ActiveTests(w http.ResponseWriter, _ *http.Request) {
	apierrors.WriteJSON(w, http.StatusOK, h.d.StateMachine.ActiveTests())
}
