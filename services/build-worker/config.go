package main

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Config holds build-worker runtime configuration.
type Config struct {
	KafkaBrokers       string
	BuildJobsTopic     string
	TestCommandsTopic  string
	ConsumerGroupID    string
	DatabaseDSN        string
	RedisURL           string
	DockerHost         string
	WorkDir            string
	MaxConcurrentBuild int
	ContestantNetwork  string
	SandboxMemoryMB    int64
	SandboxCPUCores    string
	SeccompProfile     string
	AppArmorProfile    string
	StrictSandbox      bool
	LogLevel           string
	Environment        string
}

func loadConfig() Config {
	maxConc, _ := strconv.Atoi(getEnv("MAX_CONCURRENT_BUILDS", "3"))
	if maxConc <= 0 {
		maxConc = 3
	}
	memMB := parseMemLimitMB(getEnv("SANDBOX_MEMORY_LIMIT", getEnv("SANDBOX_MEMORY_MB", "512")))
	return Config{
		KafkaBrokers:       getEnv("KAFKA_BROKERS", "localhost:9092"),
		BuildJobsTopic:     getEnv("BUILD_JOBS_TOPIC", "build-jobs"),
		TestCommandsTopic:  getEnv("TEST_COMMANDS_TOPIC", "test-commands"),
		ConsumerGroupID:    getEnv("CONSUMER_GROUP_ID", "build-workers"),
		DatabaseDSN:        getEnv("DATABASE_DSN", "postgres://postgres:postgres@localhost:5432/lob_bench?sslmode=disable"),
		RedisURL:           getEnv("REDIS_URL", "localhost:6379"),
		DockerHost:         getEnv("DOCKER_HOST", "unix:///var/run/docker.sock"),
		WorkDir:            getEnv("WORK_DIR", "/tmp/builds"),
		MaxConcurrentBuild: maxConc,
		ContestantNetwork:  getEnv("CONTESTANT_NETWORK", "lob-bench-contestant-isolated"),
		SandboxMemoryMB:    memMB,
		SandboxCPUCores:    getEnv("SANDBOX_CPU_CORES", "2,3"),
		SeccompProfile:     getEnv("SECCOMP_PROFILE", ""),
		AppArmorProfile:    getEnv("APPARMOR_PROFILE", ""),
		StrictSandbox:      getEnv("SANDBOX_STRICT", "false") == "true",
		LogLevel:           getEnv("LOG_LEVEL", "info"),
		Environment:        getEnv("ENVIRONMENT", "development"),
	}
}

func parseMemLimitMB(raw string) int64 {
	s := strings.TrimSpace(strings.ToLower(raw))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "g"):
		mult = 1024
		s = strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		s = strings.TrimSuffix(s, "m")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 512
	}
	return v * mult
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func initLogger(cfg Config) *slog.Logger {
	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Environment == "production" {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}
