// Package middleware contains HTTP middleware for control-plane.
package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/apierrors"
	"github.com/lob-bench/control-plane/repository"
)

// rateLimitScript increments a counter and sets its expiry on first use in a
// single atomic step, so the key can never be left without a TTL.
var rateLimitScript = redis.NewScript(`
local c = redis.call('INCR', KEYS[1])
if c == 1 then
  redis.call('EXPIRE', KEYS[1], ARGV[1])
end
return c
`)

const submissionRateLimitPerHour = 10

type ctxKey string

// ContestantContextKey is the context key under which the authenticated
// contestant is stored.
const ContestantContextKey ctxKey = "contestant"

// ContestantFromContext returns the authenticated contestant, if any.
func ContestantFromContext(ctx context.Context) (*repository.Contestant, bool) {
	c, ok := ctx.Value(ContestantContextKey).(*repository.Contestant)
	return c, ok
}

// Auth builds API-key authentication plus the per-contestant hourly upload limit.
func Auth(repo repository.ContestantRepository, rdb *redis.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiKey := r.Header.Get("X-API-Key")
			if apiKey == "" {
				apierrors.WriteError(w, &apierrors.ErrUnauthorized{Message: "missing X-API-Key header"})
				return
			}

			contestant, err := repo.GetByAPIKey(r.Context(), apiKey)
			if err != nil {
				apierrors.WriteError(w, err)
				return
			}

			if r.Method == http.MethodPost && r.URL.Path == "/v1/submissions" && rdb != nil {
				key := "rate_limit:submission:" + contestant.ID
				count, err := rateLimitScript.Run(r.Context(), rdb, []string{key}, int(time.Hour.Seconds())).Int64()
				if err == nil && count > submissionRateLimitPerHour {
					apierrors.WriteError(w, &apierrors.ErrRateLimit{RetryAfter: 3600})
					return
				}
			}

			ctx := context.WithValue(r.Context(), ContestantContextKey, contestant)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
