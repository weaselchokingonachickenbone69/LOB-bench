// Package handlers contains the unified HTTP handlers for control-plane.
package handlers

import (
	"log/slog"

	"github.com/redis/go-redis/v9"

	"github.com/lob-bench/control-plane/kafka"
	"github.com/lob-bench/control-plane/orchestrator"
	"github.com/lob-bench/control-plane/repository"
	"github.com/lob-bench/control-plane/scorer"
)

// Deps bundles everything the handlers need.
type Deps struct {
	Logger         *slog.Logger
	Submissions    repository.SubmissionRepository
	Tests          repository.TestRepository
	Contestants    repository.ContestantRepository
	Redis          *redis.Client
	Producer       *kafka.Producer
	StateMachine   *orchestrator.TestStateMachine
	Scorer         *scorer.Scorer
	BuildJobsTopic string
	MaxUploadBytes int64
	StartedAt      int64
	AdminAPIKey    string
	Environment    string
	DBPing         func() error
}

// Handlers is the HTTP handler set.
type Handlers struct {
	d Deps
}

// New constructs the handler set.
func New(d Deps) *Handlers { return &Handlers{d: d} }
