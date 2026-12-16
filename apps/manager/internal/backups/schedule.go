package backups

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

const (
	scheduleTick         = time.Minute
	scheduleGrace        = 15 * time.Minute
	failedBackupCooldown = time.Hour
)

type scheduleAlert struct {
	at          time.Time
	operationID string
}

type scheduler struct {
	service *Service
	config.BackupSchedule
	logger     *slog.Logger
	cursor     int
	retryAfter map[string]time.Time
	alerts     map[string]scheduleAlert
}

func newScheduler(s *Service, cfg config.BackupSchedule, logger *slog.Logger) *scheduler {
	return &scheduler{service: s, BackupSchedule: cfg, logger: logger, retryAfter: map[string]time.Time{}, alerts: map[string]scheduleAlert{}}
}

// RunSchedule starts only after an explicit validated configuration. Delay
// the first check to give interrupted work priority, then admit at most one
// job per tick. No catch-up loop runs after downtime.
func (s *Service) RunSchedule(ctx context.Context, cfg config.BackupSchedule) {
	if len(cfg.ProjectIDs) == 0 || cfg.Interval < time.Hour {
		return
	}
	schedule := newScheduler(s, cfg, slog.Default())
	ticker := time.NewTicker(scheduleTick)
	defer ticker.Stop()
	schedule.logger.Info("database backup schedule enabled", "project_count", len(cfg.ProjectIDs), "interval_minutes", int(cfg.Interval.Minutes()))
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe, cancel := context.WithTimeout(ctx, 30*time.Second)
			schedule.tick(probe, time.Now().UTC())
			cancel()
		}
	}
}

func (s *scheduler) alert(now time.Time, code, id, op string) {
	key := id + "/" + code
	if prior, ok := s.alerts[key]; ok && prior.operationID == op && now.Sub(prior.at) >= 0 && now.Sub(prior.at) < time.Hour {
		return
	}
	s.alerts[key] = scheduleAlert{at: now, operationID: op}
	s.logger.Warn("database backup schedule alert", "code", code, "project_id", id, "operation_id", op, "interval_minutes", int(s.Interval.Minutes()))
}

// Count both manual and automatic base backups. Timing is based on Manager
// admission time, independent of the Provisioner clock and backup duration.
// A failed attempt never advances the last verified point.
func (s *scheduler) due(ctx context.Context, now time.Time, id string) (previous string, due bool) {
	jobs, err := s.service.db.DatabaseBackupTiming(ctx, id)
	if err != nil {
		s.alert(now, "BACKUP_HISTORY_UNAVAILABLE", id, "")
		return "", false
	}
	var good, failed *store.BackupJob
	var active bool
	for i := range jobs {
		j := &jobs[i]
		if j.CreatedAt.IsZero() || j.CreatedAt.After(now.Add(scheduleTick)) || !contracts.ValidBackupID(j.OperationID) {
			s.alert(now, "BACKUP_HISTORY_UNAVAILABLE", id, "")
			return "", false
		}
		switch j.Status {
		case contracts.OperationQueued, contracts.OperationRunning, contracts.OperationRollingBack:
			active = true
		case contracts.OperationSucceeded:
			if j.Backup == nil {
				s.alert(now, "BACKUP_HISTORY_UNAVAILABLE", id, j.OperationID)
				return "", false
			}
			good = j
		case contracts.OperationFailed, contracts.OperationCancelled, contracts.OperationRolledBack:
			if good == nil && failed == nil {
				failed = j
			}
		default:
			s.alert(now, "BACKUP_HISTORY_UNAVAILABLE", id, j.OperationID)
			return "", false
		}
	}
	if len(jobs) > 0 {
		previous = jobs[0].OperationID
	}
	if failed != nil {
		s.alert(now, "BACKUP_LAST_FAILED", id, failed.OperationID)
	}
	if good == nil {
		if !active || now.Sub(jobs[0].CreatedAt) >= scheduleGrace {
			s.alert(now, "BACKUP_NO_BASELINE", id, previous)
		}
	} else {
		age := now.Sub(good.CreatedAt)
		if age >= s.Interval+scheduleGrace {
			s.alert(now, "BACKUP_OVERDUE", id, good.OperationID)
		}
		if age < s.Interval {
			return previous, false
		}
	}
	if failed != nil && now.Sub(failed.CreatedAt) < failedBackupCooldown {
		return previous, false
	}
	return previous, !active && !now.Before(s.retryAfter[id])
}

func (s *scheduler) tick(ctx context.Context, now time.Time) {
	// Inspect all selected histories for alerts even while the backup worker
	// is occupied. Only one candidate may probe the repository per minute.
	candidate := -1
	var expected string
	for offset := range s.ProjectIDs {
		if ctx.Err() != nil {
			return
		}
		i := (s.cursor + offset) % len(s.ProjectIDs)
		id := s.ProjectIDs[i]
		if previous, due := s.due(ctx, now, id); due && candidate < 0 {
			candidate, expected = i, previous
		}
	}
	if candidate < 0 || ctx.Err() != nil {
		return
	}
	id := s.ProjectIDs[candidate]
	running, err := s.service.ops.ListActive(ctx, contracts.OperationBackup)
	if err != nil {
		s.alert(now, "BACKUP_HISTORY_UNAVAILABLE", id, "")
		return
	}
	if len(running) > 0 {
		return
	}
	s.cursor = (candidate + 1) % len(s.ProjectIDs)
	operationID, err := s.service.queue(ctx, id, store.BackupOptions{}, &expected)
	if err == nil {
		delete(s.retryAfter, id)
		s.logger.Info("scheduled database backup queued", "project_id", id, "operation_id", operationID)
		return
	}
	if errors.Is(err, store.ErrBackupBusy) || ctx.Err() != nil {
		return
	}
	// Do not expose project configuration, repository paths or transport
	// errors. Persisted operations drive cooldown after an admitted failure.
	code := "BACKUP_QUEUE_UNAVAILABLE"
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, contracts.ErrDeploymentUnavailable), errors.Is(err, store.ErrNodeUnavailable):
		code = "BACKUP_TARGET_UNAVAILABLE"
	case errors.Is(err, store.ErrBackupSource), errors.Is(err, store.ErrConfigurationBusy):
		code = "BACKUP_SOURCE_NOT_READY"
	case errors.Is(err, ErrUnavailable):
		code = "BACKUP_REPOSITORY_UNAVAILABLE"
	}
	s.retryAfter[id] = now.Add(scheduleGrace)
	s.alert(now, code, id, "")
}
