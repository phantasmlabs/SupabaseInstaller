package backups

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type scheduleClient struct {
	requests    chan contracts.DatabaseBackupRequest
	release     chan error
	probes      atomic.Int32
	disabled    bool
	beforeProbe func()
}

func (c *scheduleClient) BackupsEnabled(context.Context) (bool, error) {
	c.probes.Add(1)
	if c.beforeProbe != nil {
		c.beforeProbe()
	}
	return !c.disabled, nil
}

func proof(req contracts.DatabaseBackupRequest) contracts.DatabaseBackup {
	hash := strings.Repeat("d", 64)
	return contracts.DatabaseBackup{DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, CreatedAt: time.Now().UTC(),
		ImageID: "sha256:" + hash, TemplateSHA256: hash, SHA256: hash, Bytes: 64, PostgresVersion: 170006, SystemID: "111", Timeline: 1, StartLSN: "0/100", EndLSN: "0/200"}
}

func (c *scheduleClient) DatabaseBackup(ctx context.Context, req contracts.DatabaseBackupRequest, resume bool) (contracts.DatabaseBackup, error) {
	if resume {
		return contracts.DatabaseBackup{}, errors.New("unexpected check-only probe")
	}
	c.requests <- req
	select {
	case err := <-c.release:
		return proof(req), err
	case <-ctx.Done():
		return contracts.DatabaseBackup{}, ctx.Err()
	}
}

func scheduleFixture(t *testing.T, ids ...string) (*scheduler, *scheduleClient, *bytes.Buffer) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "scheduler.db"))
	if err != nil {
		t.Fatal(err)
	}
	client := &scheduleClient{requests: make(chan contracts.DatabaseBackupRequest, 8), release: make(chan error, 8)}
	svc := New(db, operation.NewService(db, rand.Text, time.Now), client)
	t.Cleanup(func() {
		close(client.release)
		waitWorkers(t, svc)
		db.Close()
	})
	for _, id := range []string{"first", "second", "remote", "stopped", "unapplied"} {
		cfg := project.DefaultConfiguration(contracts.PresetStandard)
		cfg.General.Domain = id + ".example.com"
		cfg.General.SiteURL = "https://" + cfg.General.Domain
		p := contracts.Project{ID: id, Name: id, Slug: id, CreatedAt: time.Now(), UpdatedAt: time.Now(), Preset: contracts.PresetStandard, Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy}
		if id == "remote" {
			p.Deployment = contracts.LocalDeployment()
			p.Deployment.NodeID = "agent-a"
		}
		if id == "stopped" {
			p.Status = contracts.ProjectStatusStopped
		}
		if err := db.CreateProject(t.Context(), p, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB().Exec(`UPDATE projects SET config_revision=2 WHERE id='unapplied'`); err != nil {
		t.Fatal(err)
	}
	buf := new(bytes.Buffer)
	return newScheduler(svc, config.BackupSchedule{ProjectIDs: ids, Interval: 24 * time.Hour}, slog.New(slog.NewJSONHandler(buf, nil))), client, buf
}

func waitWorkers(t *testing.T, s *Service) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		s.running.Range(func(_, _ any) bool { busy = true; return false })
		if !busy {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("backup worker did not finish")
}

func receiveBackup(t *testing.T, c *scheduleClient, want string) contracts.DatabaseBackupRequest {
	t.Helper()
	select {
	case req := <-c.requests:
		if req.ProjectID != want || req.Scope != "" || req.CoordinateStorage || req.Revision != 1 || !req.Valid() {
			t.Fatalf("unexpected scheduled scope or target: %+v", req)
		}
		return req
	case <-time.After(2 * time.Second):
		t.Fatal("no scheduled backup")
	}
	return contracts.DatabaseBackupRequest{}
}

func TestSchedulerStaggersAndSurvivesRestartWithoutReplay(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first", "second")
	ctx := t.Context()
	now := time.Now().UTC()
	s.tick(ctx, now)
	first := receiveBackup(t, c, "first")
	if c.probes.Load() != 1 {
		t.Fatal("burst on first tick")
	}
	s.tick(ctx, now.Add(time.Minute))
	if c.probes.Load() != 1 {
		t.Fatal("probed repository while another backup was active")
	}
	if _, err := s.service.db.AdmitScheduledBackup(ctx, scheduledOp("parallel", "second", now), ""); !errors.Is(err, store.ErrBackupBusy) {
		t.Fatalf("admitted two simultaneous scheduled backups: %v", err)
	}
	c.release <- nil
	waitWorkers(t, s.service)
	s.tick(ctx, now.Add(2*time.Minute))
	receiveBackup(t, c, "second")
	c.release <- nil
	waitWorkers(t, s.service)
	restarted := newScheduler(s.service, s.BackupSchedule, s.logger)
	restarted.tick(ctx, now.Add(23*time.Hour))
	if c.probes.Load() != 2 {
		t.Fatal("restart replayed a recent backup")
	}
	buf.Reset()
	restarted.tick(ctx, now.Add(26*time.Hour))
	receiveBackup(t, c, "first")
	if !strings.Contains(buf.String(), "BACKUP_OVERDUE") || !strings.Contains(buf.String(), first.BackupID) {
		t.Fatal("missing previous verified operation in overdue alert")
	}
	c.release <- nil
	waitWorkers(t, s.service)
	jobs, err := s.service.db.BackupHistory(ctx, "first")
	if err != nil || len(jobs) != 2 || jobs[1].OperationID != first.BackupID || jobs[1].Backup == nil {
		t.Fatalf("history was changed: %v", err)
	}
}

func TestSchedulerFailedJobSurvivesRestartAndAlertsAreSanitized(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first")
	ctx := t.Context()
	now := time.Now().UTC()
	s.tick(ctx, now)
	req := receiveBackup(t, c, "first")
	c.release <- errors.New("never-log-this-repository-key")
	waitWorkers(t, s.service)
	buf.Reset()
	s = newScheduler(s.service, s.BackupSchedule, s.logger)
	s.tick(ctx, now.Add(time.Minute))
	s.tick(ctx, now.Add(30*time.Minute))
	if c.probes.Load() != 1 || strings.Count(buf.String(), "BACKUP_LAST_FAILED") != 1 || !strings.Contains(buf.String(), req.BackupID) || strings.Contains(buf.String(), "never-log") {
		t.Fatalf("retry or log storm: %s", buf)
	}
	s.tick(ctx, now.Add(61*time.Minute))
	receiveBackup(t, c, "first")
	c.release <- nil
	waitWorkers(t, s.service)
	buf.Reset()
	s.tick(ctx, now.Add(2*time.Hour))
	if buf.Len() != 0 {
		t.Fatal("stale failure alert after recovery")
	}
}

func TestScheduleRejectsUnknownRemoteStoppedAndUnappliedTargets(t *testing.T) {
	s, c, buf := scheduleFixture(t, "absent", "remote", "stopped", "unapplied", "first")
	ctx := t.Context()
	now := time.Now().UTC()
	for i := range 4 {
		s.tick(ctx, now.Add(time.Duration(i)*time.Minute))
		if jobs, err := s.service.db.BackupHistory(ctx, s.ProjectIDs[i]); err != nil || len(jobs) != 0 {
			t.Fatal("unexpected backup for blocked target")
		}
	}
	if !strings.Contains(buf.String(), "BACKUP_TARGET_UNAVAILABLE") || !strings.Contains(buf.String(), "BACKUP_SOURCE_NOT_READY") {
		t.Fatal("missing blocked target alerts")
	}
	if c.probes.Load() != 1 {
		t.Fatalf("unexpected repository probes: %d", c.probes.Load())
	}
	s.tick(ctx, now.Add(4*time.Minute))
	receiveBackup(t, c, "first")
}

func scheduledOp(id, projectID string, at time.Time) contracts.Operation {
	return contracts.Operation{ID: id, ProjectID: projectID, Type: contracts.OperationBackup, Status: contracts.OperationQueued, CreatedAt: at}
}

func TestScheduleRechecksAfterManualBackupCompletesDuringProbe(t *testing.T) {
	s, c, _ := scheduleFixture(t, "first")
	ctx := t.Context()
	now := time.Now().UTC()
	c.beforeProbe = func() {
		op := scheduledOp("manual", "first", now)
		db := s.service.db
		if _, err := db.AdmitBackup(ctx, op); err != nil {
			t.Fatal(err)
		}
		req, err := db.BackupRequest(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		if err = db.StartBackup(ctx, req, now); err != nil {
			t.Fatal(err)
		}
		if err = db.PublishBackup(ctx, req, proof(req), now); err != nil {
			t.Fatal(err)
		}
	}
	s.tick(ctx, now)
	s.tick(ctx, now.Add(time.Hour))
	jobs, err := s.service.db.BackupHistory(ctx, "first")
	if err != nil || len(jobs) != 1 || jobs[0].OperationID != "manual" || jobs[0].Backup == nil || c.probes.Load() != 1 {
		t.Fatalf("scheduled duplicate after successful manual backup: %v", err)
	}
}

func TestScheduleIgnoresLocalPointsAndHistoryPageLimit(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first")
	ctx := t.Context()
	now := time.Now().UTC()
	s.tick(ctx, now)
	req := receiveBackup(t, c, "first")
	c.release <- nil
	waitWorkers(t, s.service)
	for range 51 {
		op := scheduledOp(rand.Text(), "first", time.Now().UTC())
		if _, err := s.service.db.AdmitBackupWithScope(ctx, op, "local"); err != nil {
			t.Fatal(err)
		}
		if err := s.service.ops.Start(ctx, op.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.service.ops.Fail(ctx, op.ID, "local", errors.New("do not count")); err != nil {
			t.Fatal(err)
		}
	}
	ui, err := s.service.db.BackupHistory(ctx, "first")
	if err != nil || len(ui) != 50 || ui[49].Scope != "local" {
		t.Fatalf("unexpected UI history: %v", err)
	}
	buf.Reset()
	if previous, due := s.due(ctx, now.Add(time.Hour), "first"); due || previous != req.BackupID || buf.Len() != 0 {
		t.Fatal("local points hid a recent successful base backup")
	}
	if _, due := s.due(ctx, now.Add(25*time.Hour), "first"); !due || !strings.Contains(buf.String(), "BACKUP_OVERDUE") {
		t.Fatal("recent recovery point masked an overdue database backup")
	}
}

func TestScheduleRepositoryFailureBackoffAndShutdown(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first")
	ctx := t.Context()
	c.disabled = true
	now := time.Now()
	s.tick(ctx, now)
	s.tick(ctx, now.Add(10*time.Minute))
	if c.probes.Load() != 1 || !strings.Contains(buf.String(), "BACKUP_REPOSITORY_UNAVAILABLE") {
		t.Fatal("probe repeated without backoff")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	s.service.RunSchedule(cancelled, s.BackupSchedule)
	s.tick(cancelled, now.Add(time.Hour))
	if c.probes.Load() != 1 {
		t.Fatal("work was launched after cancellation")
	}
	c.disabled = false
	s.tick(ctx, now.Add(16*time.Minute))
	receiveBackup(t, c, "first")
}

func TestScheduledWorkNeverCoordinatesObjectsOrBypassesActiveProjectOperations(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first")
	ctx := t.Context()
	previous := ""
	for _, o := range []store.BackupOptions{{Scope: "local"}, {Scope: "local", CoordinateStorage: true}} {
		if _, err := s.service.queue(ctx, "first", o, &previous); !errors.Is(err, contracts.ErrBackupInvalid) {
			t.Fatal("scheduler accepted a scoped recovery point")
		}
	}
	if c.probes.Load() != 0 {
		t.Fatal("scoped request reached provisioner")
	}
	if _, err := s.service.ops.Create(ctx, "first", contracts.OperationUpdateConfig); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx, time.Now())
	if !strings.Contains(buf.String(), "BACKUP_SOURCE_NOT_READY") {
		t.Fatal("active operation was not reported")
	}
	if jobs, err := s.service.db.BackupHistory(ctx, "first"); err != nil || len(jobs) != 0 {
		t.Fatal("scheduled during active configuration")
	}
}

func TestScheduleRejectsIncompleteSuccessHistory(t *testing.T) {
	s, c, buf := scheduleFixture(t, "first")
	ctx := t.Context()
	op := scheduledOp("corrupt", "first", time.Now().Add(-48*time.Hour))
	if _, err := s.service.db.AdmitBackup(ctx, op); err != nil {
		t.Fatal(err)
	}
	if err := s.service.ops.Start(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate an invalid terminal row with no matching manifest.
	if err := s.service.ops.Succeed(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	s.tick(ctx, time.Now())
	if c.probes.Load() != 0 || !strings.Contains(buf.String(), "BACKUP_HISTORY_UNAVAILABLE") {
		t.Fatal("accepted a missing verification manifest")
	}
}
