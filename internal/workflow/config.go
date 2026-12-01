package workflow

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/rds"

	"rds-scheduler/internal/audit"
	"rds-scheduler/internal/env"
	"rds-scheduler/internal/notify"
	"rds-scheduler/internal/rdsx"
	"rds-scheduler/internal/store"
)

// FromEnv builds a handler from TABLE_NAME, FORCE_SIMULATION,
// ALLOWED_DB_INSTANCES, LOCK_TTL_MINUTES, STUCK_LOCK_TTL_MINUTES and
// DEFAULT_COOLDOWN_MINUTES, CONFLICT_COOLDOWN_MINUTES, NOTIFY_WEBHOOK_URL
// and NOTIFY_FORMAT. An unset ALLOWED_DB_INSTANCES allows no instance; an
// unset NOTIFY_WEBHOOK_URL disables notifications.
func FromEnv(ctx context.Context, log *slog.Logger) (*Handler, error) {
	table, err := env.Required("TABLE_NAME")
	if err != nil {
		return nil, err
	}
	forceSim, err := env.Bool("FORCE_SIMULATION", false)
	if err != nil {
		return nil, err
	}
	lockTTL, err := env.Int("LOCK_TTL_MINUTES", 180)
	if err != nil {
		return nil, err
	}
	stuckTTL, err := env.Int("STUCK_LOCK_TTL_MINUTES", 720)
	if err != nil {
		return nil, err
	}
	cooldown, err := env.Int("DEFAULT_COOLDOWN_MINUTES", 60)
	if err != nil {
		return nil, err
	}
	conflictCooldown, err := env.Int("CONFLICT_COOLDOWN_MINUTES", 1440)
	if err != nil {
		return nil, err
	}

	notifier, err := notify.FromEnv()
	if err != nil {
		return nil, err
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	allowed := env.Set("ALLOWED_DB_INSTANCES")
	if allowed == nil {
		allowed = map[string]bool{}
	}
	return &Handler{
		Store:  store.New(env.DynamoDB(cfg), table),
		RDS:    rdsx.New(rds.NewFromConfig(cfg)),
		Audit:  audit.New(log),
		Notify: notifier,
		Now:    time.Now,
		Config: Config{
			ForceSimulation:  forceSim,
			AllowedInstances: allowed,
			LockTTL:          time.Duration(lockTTL) * time.Minute,
			StuckLockTTL:     time.Duration(stuckTTL) * time.Minute,
			DefaultCooldown:  time.Duration(cooldown) * time.Minute,
			ConflictCooldown: time.Duration(conflictCooldown) * time.Minute,
		},
	}, nil
}
