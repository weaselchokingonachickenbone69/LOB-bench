// Command control-plane is the unified ingress, test orchestrator, scorer,
// and WebSocket fan-out service for LOB-bench.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/handlers"
	"github.com/lob-bench/control-plane/hub"
	"github.com/lob-bench/control-plane/kafka"
	"github.com/lob-bench/control-plane/orchestrator"
	"github.com/lob-bench/control-plane/repository"
	"github.com/lob-bench/control-plane/scorer"
)

func main() {
	if err := run(); err != nil {
		slog.Error("control-plane failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	instanceID := uuid.NewString()
	cfg := loadConfig()
	if err := cfg.validate(); err != nil {
		return err
	}
	logger := initLogger(cfg)
	slog.SetDefault(logger)
	logger.Info("control-plane starting", "port", cfg.Port, "instance", instanceID, "environment", cfg.Environment)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DatabaseDSN)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisURL})
	defer rdb.Close()

	producer := kafka.NewProducer(cfg.KafkaBrokers)
	defer producer.Close()

	submissions := repository.NewPostgresSubmissionRepository(pool)
	tests := repository.NewPostgresTestRepository(pool)
	contestants := repository.NewPostgresContestantRepository(pool, rdb)

	wsHub := hub.NewHub(cfg.MaxWSConns, logger)
	go wsHub.Run()

	sc := scorer.New(rdb, instanceID, time.Duration(cfg.LeaderboardIntervalMs)*time.Millisecond, logger)
	go sc.Run(ctx)

	sub := hub.NewSubscriber(rdb, wsHub)
	go sub.Run(ctx)
	go sampleWSConnections(ctx, wsHub)

	orchCfg := orchestrator.Config{
		InstanceID:         instanceID,
		TestCommandsTopic:  cfg.TestCommandsTopic,
		HeartbeatSeconds:   cfg.HeartbeatSeconds,
		OrphanDetectSecs:   cfg.OrphanDetectSecs,
		AutoTriggerTests:   cfg.AutoTriggerTests,
		DefaultDurationSec: cfg.DefaultDurationSec,
		DefaultBotCount:    cfg.DefaultBotCount,
		FinalFlushDelay:    1500 * time.Millisecond,
	}
	sm := orchestrator.NewStateMachine(orchCfg, tests, rdb, producer, sc, logger)
	recovery := orchestrator.NewRecovery(orchCfg, tests, rdb, sm, logger)
	consumer := orchestrator.NewConsumer(cfg.KafkaBrokers, cfg.ConsumerGroupID, orchCfg, tests, sm, logger)
	defer consumer.Close()

	go recovery.WriteHeartbeats(ctx)
	go recovery.DetectOrphans(ctx)
	go func() {
		if err := consumer.Run(ctx); err != nil {
			logger.Error("orchestrator consumer stopped", "error", err)
		}
	}()

	h := handlers.New(handlers.Deps{
		Logger:         logger,
		Submissions:    submissions,
		Tests:          tests,
		Contestants:    contestants,
		Redis:          rdb,
		Producer:       producer,
		StateMachine:   sm,
		Scorer:         sc,
		BuildJobsTopic: cfg.BuildJobsTopic,
		MaxUploadBytes: cfg.MaxUploadSizeMB * 1024 * 1024,
		StartedAt:      time.Now().Unix(),
		AdminAPIKey:    cfg.AdminAPIKey,
		Environment:    cfg.Environment,
		DBPing:         func() error { return pool.Ping(context.Background()) },
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      buildRouter(logger, h, wsHub, contestants, rdb),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  3600 * time.Second, // long-lived WS
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server error", "error", err)
		}
	}()
	logger.Info("control-plane listening", "addr", srv.Addr)

	<-ctx.Done()
	logger.Info("control-plane shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
