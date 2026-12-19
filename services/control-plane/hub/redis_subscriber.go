package hub

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// Broadcaster receives serialized leaderboard updates.
type Broadcaster interface{ Broadcast([]byte) }

// RedisSubscriber relays the leaderboard:updates Redis pub/sub channel into
// the local WebSocket hub so every control-plane replica pushes live updates.
type RedisSubscriber struct {
	redis *redis.Client
	hub   Broadcaster
}

// NewSubscriber constructs the subscriber.
func NewSubscriber(rdb *redis.Client, hub Broadcaster) *RedisSubscriber {
	return &RedisSubscriber{redis: rdb, hub: hub}
}

// Run subscribes until ctx is done.
func (s *RedisSubscriber) Run(ctx context.Context) {
	if s.redis == nil {
		return
	}
	sub := s.redis.Subscribe(ctx, "leaderboard:updates")
	defer sub.Close()
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			s.hub.Broadcast([]byte(msg.Payload))
		}
	}
}
