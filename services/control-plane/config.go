package main

import (
	"errors"
	"log/slog"
	"os"
	"strconv"
)

// Config holds unified control-plane runtime configuration sourced from env.
type Config struct {
	Port                  string
	DatabaseDSN           string
	RedisURL              string
	KafkaBrokers          string
	BuildJobsTopic        string
	TestCommandsTopic     string
	ConsumerGroupID       string
	MaxUploadSizeMB       int64
	HeartbeatSeconds      int
	OrphanDetectSecs      int
	AutoTriggerTests      bool
	DefaultDurationSec    int
	DefaultBotCount       int
	LeaderboardIntervalMs int
	MaxWSConns            int
	AdminAPIKey           string
	LogLevel              string
	Environment           string
}

func loadConfig() Config {
	maxUpload, err := strconv.ParseInt(getEnvFirst([]string{"MAX_UPLOAD_SIZE_MB", "MAX_UPLOAD_MB"}, "5"), 10, 64)
	if err != nil || maxUpload <= 0 {
		maxUpload = 5
	}
	hb, _ := strconv.Atoi(getEnv("HEARTBEAT_INTERVAL_SECONDS", "10"))
	if hb <= 0 {
		hb = 10
	}
	orphan, _ := strconv.Atoi(getEnvFirst([]string{"ORPHAN_DETECTION_SECONDS", "ORPHAN_DETECTION_INTERVAL_SECONDS"}, "60"))
	if orphan <= 0 {
		orphan = 60
	}
	dur, _ := strconv.Atoi(getEnv("TEST_DEFAULT_DURATION_SECONDS", "300"))
	if dur <= 0 {
		dur = 300
	}
	bots, _ := strconv.Atoi(getEnv("TEST_DEFAULT_BOT_COUNT", "500"))
	if bots <= 0 {
		bots = 500
	}
	upd, _ := strconv.Atoi(getEnv("LEADERBOARD_UPDATE_INTERVAL_MS", "500"))
	if upd <= 0 {
		upd = 500
	}
	maxWS, _ := strconv.Atoi(getEnv("MAX_WEBSOCKET_CONNECTIONS", "10000"))
	if maxWS <= 0 {
		maxWS = 10000
	}
	return Config{
		Port:                  getEnvFirst([]string{"CONTROL_PLANE_PORT", "PORT"}, "8080"),
		DatabaseDSN:           getEnv("DATABASE_DSN", "postgres://postgres:postgres@localhost:5432/lob_bench?sslmode=disable"),
		RedisURL:              getEnv("REDIS_URL", "localhost:6379"),
		KafkaBrokers:          getEnv("KAFKA_BROKERS", "localhost:9092"),
		BuildJobsTopic:        getEnv("BUILD_JOBS_TOPIC", "build-jobs"),
		TestCommandsTopic:     getEnv("TEST_COMMANDS_TOPIC", "test-commands"),
		ConsumerGroupID:       getEnv("CONTROL_PLANE_CONSUMER_GROUP", "control-plane-orchestrators"),
		MaxUploadSizeMB:       maxUpload,
		HeartbeatSeconds:      hb,
		OrphanDetectSecs:      orphan,
		AutoTriggerTests:      getEnv("AUTO_TRIGGER_TESTS", "false") == "true",
		DefaultDurationSec:    dur,
		DefaultBotCount:       bots,
		LeaderboardIntervalMs: upd,
		MaxWSConns:            maxWS,
		AdminAPIKey:           getEnv("ADMIN_API_KEY", "admin-dev-key-change-in-production"),
		LogLevel:              getEnv("LOG_LEVEL", "info"),
		Environment:           getEnv("ENVIRONMENT", "development"),
	}
}

func (c Config) validate() error {
	if c.Environment == "production" && c.AdminAPIKey == "admin-dev-key-change-in-production" {
		return errors.New("refusing to start in production with default ADMIN_API_KEY")
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvFirst(keys []string, fallback string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return fallback
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func initLogger(cfg Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: parseLogLevel(cfg.LogLevel)}
	if cfg.Environment == "production" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}
