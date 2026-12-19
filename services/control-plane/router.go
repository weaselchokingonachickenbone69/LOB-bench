package main

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/handlers"
	"github.com/lob-bench/control-plane/hub"
	"github.com/lob-bench/control-plane/middleware"
	"github.com/lob-bench/control-plane/repository"
)

func buildRouter(logger *slog.Logger, h *handlers.Handlers, wsHub *hub.Hub, contestants repository.ContestantRepository, rdb *redis.Client) http.Handler {
	r := chi.NewRouter()

	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)
	r.Use(middleware.CORS)

	// WebSocket endpoint: mounted outside the 30s request timeout so upgrades
	// preserve http.Hijacker and live connections stay open across long tests.
	r.Get("/ws", wsHub.ServeWS)

	// Standard HTTP routes with request tracing, structured logging, security headers, and metrics.
	r.Group(func(api chi.Router) {
		api.Use(chimw.RequestID)
		api.Use(middleware.StructuredLogger(logger))
		api.Use(chimw.Timeout(30 * time.Second))
		api.Use(middleware.SecurityHeaders)
		api.Use(metricsMiddleware)

		// Public health, metrics, and leaderboard read routes.
		api.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})
		api.Get("/readyz", h.Health)
		api.Get("/v1/health", h.Health)
		api.Handle("/metrics", metricsHandler())
		api.With(middleware.RateLimit(rdb, 120)).Get("/v1/leaderboard", h.GetLeaderboard)

		// Authenticated contestant routes.
		api.Group(func(pr chi.Router) {
			pr.Use(middleware.Auth(contestants, rdb))
			pr.Post("/v1/submissions", h.CreateSubmission)
			pr.Get("/v1/submissions/{id}", h.GetSubmission)
			pr.Get("/v1/submissions/{id}/logs", h.GetSubmissionLogs)
			pr.Post("/v1/tests", h.CreateTest)
			pr.Get("/v1/tests/{id}", h.GetTest)
		})

		// Admin operations guarded by constant-time X-Admin-Key verification.
		api.Group(func(adm chi.Router) {
			adm.Use(h.RequireAdmin)
			adm.Post("/admin/v1/leaderboard/freeze", h.FreezeLeaderboard)
			adm.Post("/admin/v1/leaderboard/unfreeze", h.UnfreezeLeaderboard)
			adm.Post("/admin/v1/contestants/disqualify", h.Disqualify)
			adm.Get("/admin/v1/system/status", h.SystemStatus)
			adm.Get("/admin/active-tests", h.ActiveTests)
		})
	})

	return r
}
