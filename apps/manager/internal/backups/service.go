// Package backups coordinates PostgreSQL base backups and local recovery
// points. The repository and its key remain on the Provisioner. Manager
// stores public evidence only.
package backups

import (
	"context"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

var ErrUnavailable = errors.New("database backups are unavailable")

type Client interface {
	BackupsEnabled(context.Context) (bool, error)
	DatabaseBackup(context.Context, contracts.DatabaseBackupRequest, bool) (contracts.DatabaseBackup, error)
}

// Older Provisioners advertise only database backups. Never infer support
// for coordinating project assets from a successful database probe.
type capabilityClient interface {
	BackupCapabilities(context.Context) (enabled, localPoints bool, err error)
}

type featureClient interface {
	BackupFeatures(context.Context) (provisioner.BackupFeatures, error)
}

// WAL reporting is independent of the existing base-backup capability.
type walStatusClient interface {
	WALArchiveStatus(ctx context.Context, projectID, slug string) (*contracts.WALArchiveStatus, error)
}

type Service struct {
	db      *store.Store
	ops     *operation.Service
	client  Client
	Nodes   *nodes.Service
	running sync.Map
}

func New(db *store.Store, ops *operation.Service, client Client) *Service {
	return &Service{db: db, ops: ops, client: client}
}

type Overview struct {
	RestoreCopy                bool                        `json:"restoreCopy,omitempty"`
	Recovery                   bool                        `json:"recovery,omitempty"`
	Enabled                    bool                        `json:"enabled"`
	LocalPointEnabled          bool                        `json:"localPointEnabled"`
	StorageCoordinationEnabled bool                        `json:"storageCoordinationEnabled"`
	Reason                     string                      `json:"reason"`
	Jobs                       []store.BackupJob           `json:"jobs"`
	WAL                        *contracts.WALArchiveStatus `json:"wal,omitempty"`
	WALUnavailable             bool                        `json:"walUnavailable,omitempty"`
}

func (s *Service) endpoint(binding deployment.Binding) Client {
	if binding.Client != nil {
		return binding.Client
	}
	return s.client
}

func capabilities(ctx context.Context, endpoint Client) (features provisioner.BackupFeatures, err error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if client, ok := endpoint.(featureClient); ok {
		return client.BackupFeatures(probe)
	}
	if client, ok := endpoint.(capabilityClient); ok {
		features.Enabled, features.LocalPoints, err = client.BackupCapabilities(probe)
	} else {
		features.Enabled, err = endpoint.BackupsEnabled(probe)
	}
	return features, err
}

func availability(ctx context.Context, p contracts.Project, endpoint Client) (string, provisioner.BackupFeatures) {
	if endpoint == nil {
		return "remote", provisioner.BackupFeatures{}
	}
	if p.Status != contracts.ProjectStatusRunning || !p.Services.Database {
		return "not_running", provisioner.BackupFeatures{}
	}
	features, err := capabilities(ctx, endpoint)
	if err != nil {
		return "unavailable", provisioner.BackupFeatures{}
	}
	if !features.Enabled {
		return "disabled", provisioner.BackupFeatures{}
	}
	return "ready", features
}

func (s *Service) List(ctx context.Context, id string) (Overview, error) {
	p, err := s.db.GetProject(ctx, id)
	if err != nil {
		return Overview{}, err
	}
	jobs, err := s.db.BackupHistory(ctx, id)
	if err != nil {
		return Overview{}, err
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	probe, binding, routeErr := deployment.Project(probe, s.db, s.Nodes, p, nil)
	if routeErr != nil {
		reason := "unavailable"
		if s.Nodes == nil && p.Deployment.ValidateLocal() != nil {
			reason = "remote"
		}
		return Overview{Reason: reason, Jobs: jobs}, nil
	}
	endpoint := s.endpoint(binding)
	reason, features := availability(probe, p, endpoint)
	overview := Overview{RestoreCopy: features.RestoreCopy && p.Deployment.ValidateLocal() == nil, Enabled: reason == "ready", Reason: reason, Jobs: jobs}
	if features.LocalPoints {
		storageEnabled, sourceErr := s.db.CheckLocalBackupSource(probe, id, false)
		overview.LocalPointEnabled = sourceErr == nil
		overview.StorageCoordinationEnabled = overview.LocalPointEnabled && storageEnabled && features.StorageCoordination
	}
	if overview.Enabled {
		overview.WAL, err = s.walStatus(probe, p, endpoint)
		overview.WALUnavailable = err != nil
	}
	return overview, nil
}

func (s *Service) walStatus(ctx context.Context, p contracts.Project, endpoint Client) (*contracts.WALArchiveStatus, error) {
	client, ok := endpoint.(walStatusClient)
	if !ok {
		return nil, ErrUnavailable
	}
	status, err := client.WALArchiveStatus(ctx, p.ID, p.Slug)
	if err != nil || status == nil {
		return nil, err
	}
	if err := status.Validate(p.ID, p.Slug); err != nil {
		return nil, err
	}
	// The archive may still be based on a backup older than the 50 jobs
	// in the overview. Check its durable operation directly.
	op, err := s.ops.Get(ctx, status.BackupID)
	if err != nil || op.ProjectID != p.ID || op.Type != contracts.OperationBackup || op.Status != operation.Succeeded {
		return nil, contracts.ErrBackupInvalid
	}
	return status, nil
}

func (s *Service) Queue(ctx context.Context, id string) (string, error) {
	return s.QueueWithScope(ctx, id, "")
}

func (s *Service) QueueWithScope(ctx context.Context, id, scope string) (string, error) {
	return s.QueueWithOptions(ctx, id, store.BackupOptions{Scope: scope})
}

func (s *Service) QueueWithOptions(ctx context.Context, id string, options store.BackupOptions) (string, error) {
	return s.queue(ctx, id, options, nil)
}

func (s *Service) queue(ctx context.Context, id string, options store.BackupOptions, scheduledAfter *string) (string, error) {
	if !options.Valid() || (scheduledAfter != nil && options != (store.BackupOptions{})) {
		return "", contracts.ErrBackupInvalid
	}
	p, err := s.db.GetProject(ctx, id)
	if err != nil {
		return "", err
	}
	// No fallback from a remote Agent to the Manager host's repository.
	ctx, binding, err := deployment.Project(ctx, s.db, s.Nodes, p, nil)
	if err != nil {
		return "", err
	}
	if options.Scope == contracts.BackupScopeLocal {
		if _, err := s.db.CheckLocalBackupSource(ctx, id, options.CoordinateStorage); err != nil {
			return "", err
		}
	}
	reason, features := availability(ctx, p, s.endpoint(binding))
	switch reason {
	case "not_running":
		return "", store.ErrBackupSource
	case "ready":
		if (options.Scope == contracts.BackupScopeLocal && !features.LocalPoints) ||
			(options.CoordinateStorage && !features.StorageCoordination) {
			return "", ErrUnavailable
		}
	default:
		return "", ErrUnavailable
	}
	op, err := s.ops.NewQueuedOperation(id, contracts.OperationBackup)
	if err != nil {
		return "", err
	}
	var accepted string
	if scheduledAfter != nil {
		accepted, err = s.db.AdmitScheduledBackup(ctx, op, *scheduledAfter)
	} else {
		accepted, err = s.db.AdmitBackupWithOptions(ctx, op, options)
	}
	if err != nil {
		return "", err
	}
	if accepted == op.ID {
		s.launch(op, false)
	}
	return accepted, nil
}

func (s *Service) Resume(ctx context.Context) error {
	list, err := s.ops.ListActive(ctx, contracts.OperationBackup)
	if err != nil {
		return err
	}
	for _, op := range list {
		s.launch(op, true)
	}
	return nil
}

func (s *Service) launch(op operation.Operation, resumed bool) {
	if _, loaded := s.running.LoadOrStore(op.ID, true); loaded {
		return
	}
	go func() {
		defer s.running.Delete(op.ID)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
		defer cancel()
		s.run(ctx, op, resumed)
	}()
}

func (s *Service) run(ctx context.Context, op operation.Operation, resumed bool) {
	current, err := s.ops.Get(ctx, op.ID)
	if err != nil || (current.Status != operation.Queued && current.Status != operation.Running) {
		return
	}
	ctx, target, err := deployment.Resolve(ctx, s.db, s.Nodes, current.ProjectID, current.ID)
	if err != nil {
		_, _ = deployment.Reject(ctx, s.ops, current, err)
		return
	}
	req, err := s.db.BackupRequest(ctx, current)
	if err != nil || !req.Valid() || req.Slug != target.Target.Slug {
		_, _ = deployment.Reject(ctx, s.ops, current, contracts.ErrDeploymentUnavailable)
		return
	}
	endpoint := s.endpoint(target)
	recovering := current.Status == operation.Running
	if !recovering {
		if err = s.db.StartBackup(ctx, req, time.Now()); err != nil {
			return
		}
	}
	// A queued job may outlive a Provisioner downgrade. Do not send a
	// scoped request to a peer that might silently take a database backup.
	if resumed && req.Scope == contracts.BackupScopeLocal {
		features, probeErr := capabilities(ctx, endpoint)
		if probeErr != nil || !features.Enabled || !features.LocalPoints || (req.CoordinateStorage && !features.StorageCoordination) {
			err = ErrUnavailable
		} else if !recovering {
			_, err = s.db.CheckLocalBackupSource(ctx, req.ProjectID, req.CoordinateStorage)
		}
	}
	var b contracts.DatabaseBackup
	if err == nil {
		b, err = endpoint.DatabaseBackup(ctx, req, recovering)
	}
	// Commit the outcome even if the worker's network budget expired.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err == nil {
		if err = s.db.PublishBackup(finish, req, b, time.Now()); err == nil {
			return
		}
	}
	var failure *provisioner.ClientError
	message := "Database backup failed. Check the project Provisioner and repository."
	if errors.As(err, &failure) {
		if recovering && failure.Code == "BACKUP_BUSY" {
			return
		}
		// Derive the public message exclusively from the protocol code.
		message = provisioner.BackupErrorMessage(failure.Code)
	} else if errors.Is(err, contracts.ErrBackupInvalid) {
		message = "Database backup evidence did not match this request."
	}
	if recovering && (failure == nil || failure.Code != "BACKUP_COORDINATION") {
		message = "Interrupted backup could not be verified. Inspect the repository before retrying."
	}
	step := "DATABASE_BASE_BACKUP"
	if req.Scope == contracts.BackupScopeLocal {
		step = "LOCAL_RECOVERY_POINT"
		if !recovering && (failure == nil || failure.Code == "BACKUP_INVALID") {
			message = "Local recovery point could not be verified. Check the project Provisioner and repository."
		}
	}
	_ = s.ops.Fail(finish, current.ID, step, errors.New(message))
}

func (s *Service) RestoreCopy(ctx context.Context, id, backup string) (string, error) {
	list, e := s.List(ctx, id)
	if e != nil || !list.RestoreCopy {
		return "", ErrUnavailable
	}
	c, ok := s.client.(interface {
		RestoreCopy(context.Context, contracts.DatabaseBackupRequest) (string, error)
	})
	if !ok {
		return "", ErrUnavailable
	}
	for _, j := range list.Jobs {
		if b := j.Backup; b != nil && b.ProjectID == id && b.BackupID == backup {
			return c.RestoreCopy(ctx, b.DatabaseBackupRequest)
		}
	}
	return "", ErrUnavailable
}
