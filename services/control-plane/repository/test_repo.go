package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lob-bench/control-plane/apierrors"
)

// TestRepository is the unified persistence contract for API and orchestrator.
type TestRepository interface {
	Create(ctx context.Context, t *Test) error
	GetByID(ctx context.Context, id string) (*Test, error)
	GetActiveByContestantID(ctx context.Context, contestantID string) (*Test, error)
	CASStatus(ctx context.Context, testID, from, to, instanceID string) (bool, error)
	CASStatusFrom(ctx context.Context, testID string, from []string, to, instanceID string) (bool, error)
	SetFailureReason(ctx context.Context, testID, reason string) error
	MarkEnded(ctx context.Context, testID string, score float64) error
	Heartbeat(ctx context.Context, testID, instanceID string) (bool, error)
	FindOrphans(ctx context.Context, staleSeconds int) ([]*Test, error)
	ClaimRecovery(ctx context.Context, testID, instanceID string) (bool, error)
	GetContestantName(ctx context.Context, contestantID string) string
}

// PostgresTestRepository implements TestRepository with pgx.
type PostgresTestRepository struct {
	pool *pgxpool.Pool
}

// NewPostgresTestRepository constructs the repository.
func NewPostgresTestRepository(pool *pgxpool.Pool) *PostgresTestRepository {
	return &PostgresTestRepository{pool: pool}
}

func (r *PostgresTestRepository) Create(ctx context.Context, t *Test) error {
	const q = `
		INSERT INTO tests (id, submission_id, contestant_id, status, duration_seconds, target_ip, target_port)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`
	_, err := r.pool.Exec(ctx, q, t.ID, t.SubmissionID, t.ContestantID, t.Status, t.DurationSeconds, t.TargetIP, t.TargetPort)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return &apierrors.ErrConflict{Message: "test already running"}
		}
		return fmt.Errorf("testRepo.Create: %w", err)
	}
	return nil
}

func (r *PostgresTestRepository) GetByID(ctx context.Context, id string) (*Test, error) {
	const q = `
		SELECT id, submission_id, contestant_id, status, duration_seconds, target_ip, target_port,
		       started_at, ended_at, final_score, failure_reason, orchestrator_instance_id,
		       last_heartbeat_at, created_at, updated_at
		FROM tests WHERE id = $1`
	rows, err := r.pool.Query(ctx, q, id)
	if err != nil {
		return nil, fmt.Errorf("testRepo.GetByID: %w", err)
	}
	t, err := pgx.CollectOneRow(rows, pgx.RowToAddrOfStructByName[Test])
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &apierrors.ErrNotFound{Message: "test not found"}
		}
		return nil, fmt.Errorf("testRepo.GetByID scan: %w", err)
	}
	return t, nil
}

func (r *PostgresTestRepository) GetActiveByContestantID(ctx context.Context, contestantID string) (*Test, error) {
	const q = `
		SELECT id, submission_id, contestant_id, status, duration_seconds, target_ip, target_port,
		       started_at, ended_at, final_score, failure_reason, orchestrator_instance_id,
		       last_heartbeat_at, created_at, updated_at
		FROM tests
		WHERE contestant_id = $1 AND status IN ('pending','running','stopping')
		ORDER BY created_at DESC LIMIT 1`
	rows, err := r.pool.Query(ctx, q, contestantID)
	if err != nil {
		return nil, fmt.Errorf("testRepo.GetActiveByContestantID: %w", err)
	}
	t, err := pgx.CollectOneRow(rows, pgx.RowToAddrOfStructByName[Test])
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &apierrors.ErrNotFound{Message: "no active test"}
		}
		return nil, fmt.Errorf("testRepo.GetActiveByContestantID scan: %w", err)
	}
	return t, nil
}

// CASStatus performs an optimistic status transition. When moving to running,
// it stamps started_at and last_heartbeat_at atomically in the same update.
func (r *PostgresTestRepository) CASStatus(ctx context.Context, testID, from, to, instanceID string) (bool, error) {
	var q string
	if to == "running" {
		q = `
			UPDATE tests
			SET status = $3, updated_at = NOW(), orchestrator_instance_id = $4,
			    started_at = NOW(), last_heartbeat_at = NOW()
			WHERE id = $1 AND status = $2`
	} else {
		q = `
			UPDATE tests
			SET status = $3, updated_at = NOW(), orchestrator_instance_id = $4
			WHERE id = $1 AND status = $2`
	}
	tag, err := r.pool.Exec(ctx, q, testID, from, to, instanceID)
	if err != nil {
		return false, fmt.Errorf("testRepo.CASStatus: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// CASStatusFrom transitions a test to `to` if its current status is any value in `from`.
func (r *PostgresTestRepository) CASStatusFrom(ctx context.Context, testID string, from []string, to, instanceID string) (bool, error) {
	const q = `
		UPDATE tests
		SET status = $3, updated_at = NOW(), orchestrator_instance_id = $4
		WHERE id = $1 AND status = ANY($2)`
	tag, err := r.pool.Exec(ctx, q, testID, from, to, instanceID)
	if err != nil {
		return false, fmt.Errorf("testRepo.CASStatusFrom: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (r *PostgresTestRepository) SetFailureReason(ctx context.Context, testID, reason string) error {
	_, err := r.pool.Exec(ctx, `UPDATE tests SET failure_reason = $2, ended_at = NOW() WHERE id = $1`, testID, reason)
	return err
}

func (r *PostgresTestRepository) MarkEnded(ctx context.Context, testID string, score float64) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE tests SET status = 'completed', ended_at = NOW(), final_score = $2, updated_at = NOW() WHERE id = $1`, testID, score)
	return err
}

// Heartbeat updates last_heartbeat_at for tests owned by instanceID and reports
// whether this instance still owns the running row.
func (r *PostgresTestRepository) Heartbeat(ctx context.Context, testID, instanceID string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE tests SET last_heartbeat_at = NOW()
		 WHERE id = $1 AND orchestrator_instance_id = $2 AND status IN ('running','stopping')`,
		testID, instanceID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *PostgresTestRepository) FindOrphans(ctx context.Context, staleSeconds int) ([]*Test, error) {
	const q = `
		SELECT id, submission_id, contestant_id, status, duration_seconds, target_ip, target_port,
		       started_at, ended_at, final_score, failure_reason, orchestrator_instance_id,
		       last_heartbeat_at, created_at, updated_at
		FROM tests
		WHERE status IN ('running','stopping')
		  AND (last_heartbeat_at IS NULL OR last_heartbeat_at < NOW() - make_interval(secs => $1))`
	rows, err := r.pool.Query(ctx, q, staleSeconds)
	if err != nil {
		return nil, fmt.Errorf("testRepo.FindOrphans: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToAddrOfStructByName[Test])
}

func (r *PostgresTestRepository) ClaimRecovery(ctx context.Context, testID, instanceID string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE tests
		 SET orchestrator_instance_id = $2, last_heartbeat_at = NOW()
		 WHERE id = $1 AND status IN ('running', 'stopping')`,
		testID, instanceID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *PostgresTestRepository) GetContestantName(ctx context.Context, contestantID string) string {
	var name string
	_ = r.pool.QueryRow(ctx, `SELECT name FROM contestants WHERE id = $1`, contestantID).Scan(&name)
	return name
}

// Keep unused time import referenced via Test.StartedAt field usage if needed.
var _ = time.Now
