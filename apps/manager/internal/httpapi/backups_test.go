package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

const backupRoute = "/api/projects/p/backups"
const coordinatedPoint = `{"scope":"local","coordinateStorage":true}`

type backupStub struct {
	enabled bool
	call    func(contracts.DatabaseBackupRequest, bool) (contracts.DatabaseBackup, error)
}

func (s *backupStub) BackupsEnabled(context.Context) (bool, error) { return s.enabled, nil }
func (s *backupStub) DatabaseBackup(_ context.Context, req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
	return s.call(req, check)
}

func backupEvidence(req contracts.DatabaseBackupRequest) contracts.DatabaseBackup {
	b := contracts.DatabaseBackup{DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, CreatedAt: time.Now().UTC(), ImageID: "sha256:" + strings.Repeat("2", 64), TemplateSHA256: strings.Repeat("4", 64), SHA256: strings.Repeat("5", 64), Bytes: 324, SystemID: "1234", PostgresVersion: 170006, Timeline: 1, StartLSN: "0/100", EndLSN: "0/300"}
	if req.Scope == contracts.BackupScopeLocal {
		b.Assets = contracts.LocalBackupAssets{SHA256: strings.Repeat("a", 64), Files: 7, Bytes: 4096, Objects: 2, ObjectBytes: 1500, Functions: 1}
	}
	if req.CoordinateStorage {
		b.StorageLockMS = 42
	}
	return b
}

func backupFixture(t *testing.T, stub backups.Client) (*store.Store, *operation.Service, *backups.Service) {
	t.Helper()
	return backupFixtureWithStorage(t, stub, false)
}

func backupFixtureWithStorage(t *testing.T, stub backups.Client, storage bool) (*store.Store, *operation.Service, *backups.Service) {
	t.Helper()
	db := deploymentDatabase(t)
	draft := projectDraftFixture()
	draft.Configuration.Services.Storage = storage
	p := contracts.Project{ID: "p", Name: draft.Name, Slug: draft.Slug, Status: contracts.ProjectStatusRunning, Health: contracts.HealthHealthy, Preset: draft.Preset, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := db.CreateProject(t.Context(), p, draft.Configuration); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(db, rand.Text, time.Now)
	return db, ops, backups.New(db, ops, stub)
}

type backupWALStub struct {
	backupStub
	status               *contracts.WALArchiveStatus
	probeErr, walErr     error
	probeCalls, walCalls int
}

type backupPointStub struct {
	backupStub
	points bool
	probes atomic.Int32
}

func (s *backupPointStub) BackupCapabilities(context.Context) (bool, bool, error) {
	s.probes.Add(1)
	return s.enabled, s.points, nil
}

type backupCoordinationStub struct {
	backupPointStub
	coordination bool
}

func (s *backupCoordinationStub) BackupFeatures(context.Context) (provisioner.BackupFeatures, error) {
	s.probes.Add(1)
	return provisioner.BackupFeatures{Enabled: s.enabled, LocalPoints: s.points, StorageCoordination: s.coordination}, nil
}

func backupAdmin(t *testing.T, db *store.Store, svc *backups.Service) nodeHTTPClient {
	t.Helper()
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	return authenticatedHTTPClient(t, NewRouter(RouterOptions{Auth: AuthOptions{
		Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true,
	}, Backups: svc}))
}

func TestBackupScopeAdmissionAndHistory(t *testing.T) {
	for _, tc := range []struct {
		name, scope            string
		coordinate             bool
		body, repeat, conflict any
	}{
		{"database", "", false, nil, "{}", `{"scope":"local"}`},
		{"local", contracts.BackupScopeLocal, false, `{"scope":"local"}`, `{"scope":"local","coordinateStorage":false}`, nil},
		{"coordinated", contracts.BackupScopeLocal, true, coordinatedPoint, `{"coordinateStorage":true,"scope":"local"}`, `{"scope":"local"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan contracts.DatabaseBackupRequest, 2)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			stub := &backupCoordinationStub{coordination: true}
			stub.enabled, stub.points = true, true
			stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
				if check {
					t.Error("new request sent to recovery endpoint")
				}
				started <- req
				<-release
				return backupEvidence(req), nil
			}
			db, _, svc := backupFixtureWithStorage(t, stub, true)
			admin := backupAdmin(t, db, svc)
			noCSRF := admin
			noCSRF.csrf = ""
			noCSRF.request(t, "POST", backupRoute, tc.body, 403, "INVALID_CSRF")
			for _, raw := range []string{`{"scope":"local","scope":""}`, `{"Scope":"local"}`, `{"scope":null}`, `{"scope":true}`, `{"scope":"s3"}`, `{"scope":"local","path":"/"}`, `{"scope":"local"}{}`, strings.Repeat(" ", 1025)} {
				admin.request(t, "POST", backupRoute, raw, 400, "INVALID_REQUEST")
			}
			submit := func(body any) string {
				t.Helper()
				r := admin.request(t, "POST", backupRoute, body, 202, "")
				var result struct{ OperationID string }
				if json.Unmarshal(r.Body.Bytes(), &result) != nil || result.OperationID == "" {
					t.Fatal("missing operation id")
				}
				return result.OperationID
			}
			id := submit(tc.body)
			var req contracts.DatabaseBackupRequest
			select {
			case req = <-started:
			case <-time.After(4 * time.Second):
				t.Fatal("worker did not start")
			}
			if req.Scope != tc.scope || req.CoordinateStorage != tc.coordinate || req.BackupID != id || submit(tc.repeat) != id {
				t.Fatal("incorrect capture scope or duplicate operation")
			}
			admin.request(t, "POST", backupRoute, tc.conflict, 409, "PROJECT_BUSY")
			if !tc.coordinate {
				admin.request(t, "POST", backupRoute, coordinatedPoint, 409, "PROJECT_BUSY")
			}
			active, err := svc.List(t.Context(), "p")
			if err != nil || !active.LocalPointEnabled || !active.StorageCoordinationEnabled || len(active.Jobs) != 1 ||
				active.Jobs[0].Scope != tc.scope || active.Jobs[0].CoordinateStorage != tc.coordinate || active.Jobs[0].Backup != nil {
				t.Fatal("incorrect pending scope")
			}
			unblock()
			job := awaitBackup(t, db, id, contracts.OperationSucceeded)
			if job.Backup == nil || job.Backup.Validate(req) != nil || job.Backup.Assets != backupEvidence(req).Assets || len(started) != 0 {
				t.Fatal("backup was duplicated or assets were lost")
			}
			response := admin.request(t, "GET", backupRoute, nil, 200, "")
			raw := response.Body.String()
			var history backups.Overview
			if json.Unmarshal(response.Body.Bytes(), &history) != nil || !history.LocalPointEnabled || len(history.Jobs) != 1 ||
				history.Jobs[0].Scope != tc.scope || history.Jobs[0].Backup == nil || history.Jobs[0].Backup.Scope != tc.scope ||
				!history.StorageCoordinationEnabled || history.Jobs[0].CoordinateStorage != tc.coordinate || history.Jobs[0].Backup.CoordinateStorage != tc.coordinate ||
				history.Jobs[0].Backup.StorageLockMS != backupEvidence(req).StorageLockMS ||
				strings.Contains(raw, `"coordinateStorage":`) != tc.coordinate || strings.Contains(raw, `"storageLockMs":`) != tc.coordinate ||
				strings.Contains(raw, `"assets":`) != (tc.scope != "") || (tc.scope == "" && strings.Contains(raw, `"scope":`)) {
				t.Fatal("scope or assets missing from history, or legacy fields changed")
			}
		})
	}
}

func TestBackupLocalPointEligibility(t *testing.T) {
	ctx := t.Context()
	stub := &backupPointStub{points: true}
	stub.enabled = true
	stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		if req.Scope != "" || check {
			t.Error("disallowed local recovery request reached the Provisioner")
		}
		return backupEvidence(req), nil
	}
	db, ops, svc := backupFixture(t, stub)
	admin := backupAdmin(t, db, svc)
	legacy := backups.New(db, ops, &stub.backupStub)
	if overview, err := legacy.List(ctx, "p"); err != nil || !overview.Enabled || overview.LocalPointEnabled {
		t.Fatal("legacy Provisioner advertised coordinated recovery")
	}
	if _, err := legacy.QueueWithScope(ctx, "p", contracts.BackupScopeLocal); !errors.Is(err, backups.ErrUnavailable) {
		t.Fatal("legacy Provisioner accepted local recovery")
	}
	stub.points = false
	admin.request(t, "POST", backupRoute, `{"scope":"local"}`, 503, "BACKUP_UNAVAILABLE")
	stub.points = true
	for _, backend := range []string{"local", "s3", "aws-s3", "r2"} {
		if _, err := db.DB().Exec(`UPDATE project_configuration SET config_json=json_set(config_json,'$.storage.backend',?,'$.storage.s3CompatibleApi',json('true')) WHERE project_id='p'`, backend); err != nil {
			t.Fatal(err)
		}
		overview, err := svc.List(ctx, "p")
		if err != nil || !overview.Enabled || overview.LocalPointEnabled != (backend == "local") {
			t.Fatalf("incorrect capabilities for %s", backend)
		}
		if backend != "local" {
			admin.request(t, "POST", backupRoute, `{"scope":"local"}`, 409, "BACKUP_STORAGE_BACKEND")
			op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
			if _, err := db.AdmitBackupWithScope(ctx, op, contracts.BackupScopeLocal); !errors.Is(err, store.ErrBackupStorageBackend) {
				t.Fatal("storage backend was not checked in the admission transaction")
			}
		}
	}
	id, err := svc.Queue(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	awaitBackup(t, db, id, contracts.OperationSucceeded)
	if _, err := db.DB().Exec(`UPDATE project_deployments SET node_id='remote' WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	before := stub.probes.Load()
	overview, err := svc.List(ctx, "p")
	if err != nil || overview.LocalPointEnabled || overview.Reason != "remote" {
		t.Fatal("remote project advertised local recovery")
	}
	if _, err := svc.QueueWithScope(ctx, "p", contracts.BackupScopeLocal); !errors.Is(err, contracts.ErrDeploymentUnavailable) || stub.probes.Load() != before {
		t.Fatal("remote project reached local repository")
	}
}

func TestBackupCoordinationEligibility(t *testing.T) {
	ctx := t.Context()
	stub := &backupCoordinationStub{coordination: true}
	stub.enabled, stub.points = true, true
	stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		t.Error("ineligible coordination request reached the Provisioner")
		return contracts.DatabaseBackup{}, contracts.ErrBackupInvalid
	}
	db, ops, svc := backupFixture(t, stub)
	admin := backupAdmin(t, db, svc)
	for _, raw := range []string{
		`{"coordinateStorage":true}`, `{"scope":"","coordinateStorage":true}`,
		`{"scope":"local","coordinateStorage":null}`, `{"scope":"local","CoordinateStorage":true}`,
		`{"scope":"local","coordinateStorage":"true"}`, `{"scope":"local","coordinateStorage":1}`,
		`{"scope":"local","coordinateStorage":false,"coordinateStorage":true}`,
		`{"scope":"local","coordinateStorage":true,"scope":"local"}`,
		`{"scope":"local","coordinateStorage":true,"storageLockMs":50}`,
	} {
		admin.request(t, "POST", backupRoute, raw, 400, "INVALID_REQUEST")
	}
	check := func(wantLocal, wantCoordination bool) {
		t.Helper()
		body := admin.request(t, "GET", backupRoute, nil, 200, "").Body
		var got backups.Overview
		if json.Unmarshal(body.Bytes(), &got) != nil || got.LocalPointEnabled != wantLocal ||
			got.StorageCoordinationEnabled != wantCoordination || !strings.Contains(body.String(), `"storageCoordinationEnabled":`) || len(got.Jobs) != 0 {
			t.Fatal("incorrect Storage coordination eligibility")
		}
	}
	check(true, false)
	admin.request(t, "POST", backupRoute, coordinatedPoint, 409, "BACKUP_STORAGE_DISABLED")
	options := store.BackupOptions{Scope: contracts.BackupScopeLocal, CoordinateStorage: true}
	op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
	if _, err := db.AdmitBackupWithOptions(ctx, op, options); !errors.Is(err, store.ErrBackupStorageDisabled) {
		t.Fatal("admission bypassed disabled Storage")
	}
	if _, err := db.DB().Exec(`UPDATE project_configuration SET config_json=json_set(config_json,'$.services.storage',json('true')) WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	legacy := backups.New(db, ops, &stub.backupPointStub)
	if _, err := legacy.QueueWithOptions(ctx, "p", options); !errors.Is(err, backups.ErrUnavailable) {
		t.Fatal("a local-point-only Provisioner accepted coordination")
	}
	stub.coordination = false
	check(true, false)
	admin.request(t, "POST", backupRoute, coordinatedPoint, 503, "BACKUP_UNAVAILABLE")
	stub.coordination, stub.points = true, false
	check(false, false)
	admin.request(t, "POST", backupRoute, coordinatedPoint, 503, "BACKUP_UNAVAILABLE")
	stub.points = true
	if _, err := db.DB().Exec(`UPDATE projects SET config_revision=2 WHERE id='p'`); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	admin.request(t, "POST", backupRoute, coordinatedPoint, 409, "BACKUP_SOURCE")
	if _, err := db.DB().Exec(`UPDATE projects SET config_revision=1 WHERE id='p';
 UPDATE project_configuration SET config_json=json_set(config_json,'$.storage.backend','r2') WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	admin.request(t, "POST", backupRoute, coordinatedPoint, 409, "BACKUP_STORAGE_BACKEND")
	if _, err := db.DB().Exec(`UPDATE project_deployments SET node_id='remote' WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	before := stub.probes.Load()
	check(false, false)
	if _, err := svc.QueueWithOptions(ctx, "p", options); !errors.Is(err, contracts.ErrDeploymentUnavailable) || stub.probes.Load() != before {
		t.Fatal("remote project reached the local Provisioner")
	}
}

func TestBackupCoordinationResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
		status  contracts.OperationStatus
	}{
		{"queued", false, contracts.OperationSucceeded},
		{"running", true, contracts.OperationSucceeded},
		{"downgraded", false, contracts.OperationFailed},
		{"coordination failure", false, contracts.OperationFailed},
		{"coordination failure during check", true, contracts.OperationFailed},
		{"missing lock", true, contracts.OperationFailed},
		{"wrong flag", false, contracts.OperationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stub := &backupCoordinationStub{coordination: tc.name != "downgraded"}
			stub.enabled, stub.points = true, true
			stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
				if !req.CoordinateStorage || check != tc.running || !stub.coordination {
					t.Error("resumed with missing coordination or incorrect recovery mode")
				}
				switch tc.name {
				case "coordination failure", "coordination failure during check":
					return contracts.DatabaseBackup{}, &provisioner.ClientError{Code: "BACKUP_COORDINATION", Message: "private-token /secret/path"}
				case "missing lock":
					proof := backupEvidence(req)
					proof.StorageLockMS = 0
					return proof, nil
				case "wrong flag":
					req.CoordinateStorage = false
				}
				return backupEvidence(req), nil
			}
			db, ops, svc := backupFixtureWithStorage(t, stub, true)
			op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
			opts := store.BackupOptions{Scope: contracts.BackupScopeLocal, CoordinateStorage: true}
			if _, err := db.AdmitBackupWithOptions(ctx, op, opts); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB().Exec(`UPDATE database_backups SET coordinate_storage=0 WHERE operation_id=?`, op.ID); err == nil {
				t.Fatal("mutable storage coordination")
			}
			req, err := db.BackupRequest(ctx, op)
			if err != nil || !req.CoordinateStorage {
				t.Fatal("coordination not persisted")
			}
			plain := req
			plain.CoordinateStorage = false
			if err := db.StartBackup(ctx, plain, time.Now()); err == nil {
				t.Fatal("started a different backup request")
			}
			if tc.running {
				if err := db.StartBackup(ctx, req, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := db.PublishBackup(ctx, plain, backupEvidence(plain), time.Now()); !errors.Is(err, contracts.ErrBackupInvalid) {
					t.Fatal("published evidence for an uncoordinated backup")
				}
			}
			if err := svc.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			job := awaitBackup(t, db, op.ID, tc.status)
			if !job.CoordinateStorage || (job.Backup != nil) != (tc.status == contracts.OperationSucceeded) ||
				(job.Backup != nil && job.Backup.StorageLockMS != 42) {
				t.Fatal("incorrect coordination history")
			}
			if strings.HasPrefix(tc.name, "coordination failure") && (job.Failure != provisioner.BackupErrorMessage("BACKUP_COORDINATION") ||
				!strings.Contains(job.Failure, "No recovery point was published") || !strings.Contains(job.Failure, "drain")) {
				t.Fatal("missing safe coordination failure or remediation")
			}
		})
	}
}

func TestBackupLocalPointResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
		status  contracts.OperationStatus
	}{
		{"queued", false, contracts.OperationSucceeded},
		{"running", true, contracts.OperationSucceeded},
		{"downgraded", false, contracts.OperationFailed},
		{"missing assets", true, contracts.OperationFailed},
		{"wrong scope", false, contracts.OperationFailed},
		{"private diagnostic", false, contracts.OperationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stub := &backupPointStub{points: tc.name != "downgraded"}
			stub.enabled = true
			stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
				if check != tc.running || req.Scope != contracts.BackupScopeLocal || !stub.points {
					t.Error("incorrect resumed backup request")
				}
				switch tc.name {
				case "wrong scope":
					req.Scope = ""
				case "missing assets":
					b := backupEvidence(req)
					b.Assets = contracts.LocalBackupAssets{}
					return b, nil
				case "private diagnostic":
					return contracts.DatabaseBackup{}, &provisioner.ClientError{Code: "BACKUP_STORAGE", Message: "private-token /secret/path"}
				}
				return backupEvidence(req), nil
			}
			db, ops, svc := backupFixture(t, stub)
			op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
			if _, err := db.AdmitBackupWithScope(ctx, op, contracts.BackupScopeLocal); err != nil {
				t.Fatal(err)
			}
			req, err := db.BackupRequest(ctx, op)
			if err != nil || req.Scope != contracts.BackupScopeLocal {
				t.Fatal("scope missing from admission record")
			}
			other := req
			other.Scope = ""
			if err := db.StartBackup(ctx, other, time.Now()); err == nil {
				t.Fatal("started a different backup scope")
			}
			if tc.running {
				if err = db.StartBackup(ctx, req, time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := db.PublishBackup(ctx, other, backupEvidence(other), time.Now()); !errors.Is(err, contracts.ErrBackupInvalid) {
					t.Fatal("published a different backup scope")
				}
			}
			if err = svc.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			job := awaitBackup(t, db, op.ID, tc.status)
			if job.Scope != req.Scope || (job.Backup != nil) != (tc.status == contracts.OperationSucceeded) ||
				strings.Contains(job.Failure, "private-token") || strings.Contains(job.Failure, "/secret/") {
				t.Fatal("lost scope, published unverified evidence or exposed a diagnostic")
			}
		})
	}
}

func (s *backupWALStub) BackupsEnabled(context.Context) (bool, error) {
	s.probeCalls++
	return s.enabled, s.probeErr
}

func (s *backupWALStub) WALArchiveStatus(ctx context.Context, projectID, slug string) (*contracts.WALArchiveStatus, error) {
	s.walCalls++
	if _, bounded := ctx.Deadline(); !bounded || projectID != "p" || slug != "bee" {
		return nil, errors.New("expected bounded probe for project p/bee")
	}
	return s.status, s.walErr
}

func TestBackupWALOverview(t *testing.T) {
	stub := &backupWALStub{walErr: errors.New("private-token /secret/path")}
	stub.enabled = true
	stub.call = func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		return backupEvidence(req), nil
	}
	db, ops, svc := backupFixture(t, stub)
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	admin := authenticatedHTTPClient(t, NewRouter(RouterOptions{Auth: AuthOptions{
		Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true,
	}, Backups: svc}))
	get := func(t *testing.T, wantWAL, unavailable bool) backups.Overview {
		t.Helper()
		body := admin.request(t, "GET", backupRoute, nil, 200, "").Body
		var overview backups.Overview
		if err := json.Unmarshal(body.Bytes(), &overview); err != nil || !overview.Enabled || overview.Reason != "ready" ||
			(overview.WAL != nil) != wantWAL || overview.WALUnavailable != unavailable ||
			strings.Contains(body.String(), `"wal":`) != wantWAL || strings.Contains(body.String(), `"walUnavailable":`) != unavailable ||
			strings.Contains(body.String(), `"retention":`) != (overview.WAL != nil && overview.WAL.Retention != nil) ||
			strings.Contains(body.String(), "private-token") || strings.Contains(body.String(), "/secret/") {
			t.Fatal("unexpected or unsafe WAL overview")
		}
		return overview
	}
	get(t, false, true)
	response := admin.request(t, "POST", backupRoute, "{}", 202, "")
	var queued struct{ OperationID string }
	if json.Unmarshal(response.Body.Bytes(), &queued) != nil || queued.OperationID == "" || stub.walCalls != 1 {
		t.Fatal("creating a base backup must not depend on a WAL query")
	}
	awaitBackup(t, db, queued.OperationID, contracts.OperationSucceeded)
	stub.walErr = nil
	get(t, false, false) // An enabled repository may have no WAL archive yet.

	now := time.Now().UTC()
	valid := contracts.WALArchiveStatus{ProjectID: "p", Slug: "bee", BackupID: queued.OperationID,
		State: "archived", Timeline: 1, Segments: 1, StartLSN: "0/3000000", EndLSN: "0/4000000", CheckedAt: now, LastArchivedAt: &now}
	stub.status = &valid
	if got := get(t, true, false).WAL; got.BackupID != queued.OperationID || got.State != "archived" || got.Segments != 1 || got.Retention != nil {
		t.Fatal("missing verified archive")
	}
	zero := int64(0)
	withRetention := valid
	withRetention.Retention = &contracts.WALRetention{State: "at_risk", LimitBytes: 1 << 20, SafeBytes: &zero, RestartLSN: "0/30ABC00"}
	stub.status = &withRetention
	if got := get(t, true, false).WAL.Retention; got == nil || got.State != "at_risk" || got.LimitBytes != 1<<20 ||
		got.SafeBytes == nil || *got.SafeBytes != 0 || got.RestartLSN != "0/30ABC00" {
		t.Fatal("retention warning or zero remaining budget was lost")
	}
	withRetention.Retention.State = "reserved"
	get(t, false, true) // An exhausted budget cannot be reserved.
	withRetention.Retention = &contracts.WALRetention{State: "lost", RestartLSN: "private-token"}
	get(t, false, true)
	stub.status = &valid
	stub.walErr = errors.New("private-token") // Discard even a valid response when the probe failed.
	get(t, false, true)
	stub.walErr = nil

	draft := projectDraftFixture()
	draft.Configuration.General.Domain = "other.example.org"
	if err := db.CreateProject(t.Context(), contracts.Project{ID: "other", Slug: "other", CreatedAt: now, UpdatedAt: now}, draft.Configuration); err != nil {
		t.Fatal(err)
	}
	for _, op := range []contracts.Operation{
		{ID: "foreign", ProjectID: "other", Type: contracts.OperationBackup, Status: contracts.OperationSucceeded, CreatedAt: now},
		{ID: "restart", ProjectID: "p", Type: contracts.OperationRestart, Status: contracts.OperationSucceeded, CreatedAt: now},
		{ID: "failed", ProjectID: "p", Type: contracts.OperationBackup, Status: contracts.OperationFailed, CreatedAt: now},
	} {
		if err := db.CreateOperation(t.Context(), op, "OPERATION_QUEUED", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"foreign", "restart", "failed", "missing"} {
		t.Run(id, func(t *testing.T) {
			status := valid
			status.BackupID = id
			stub.status = &status
			get(t, false, true)
		})
	}
	invalid := valid
	invalid.State = "private-token"
	stub.status = &invalid
	get(t, false, true)

	// Fifty later attempts must not hide the base of a running archive.
	for range 50 {
		op, err := ops.NewQueuedOperation("p", contracts.OperationBackup)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.AdmitBackup(t.Context(), op); err != nil {
			t.Fatal(err)
		}
		if err = ops.Start(t.Context(), op.ID); err != nil {
			t.Fatal(err)
		}
		if err = ops.Fail(t.Context(), op.ID, "DATABASE_BASE_BACKUP", errors.New("interrupted")); err != nil {
			t.Fatal(err)
		}
	}
	stub.status = &valid
	result := get(t, true, false)
	if len(result.Jobs) != 50 || result.Jobs[49].OperationID == queued.OperationID || result.WAL.BackupID != queued.OperationID {
		t.Fatal("archive lookup was limited to recent history")
	}
}

func TestBackupWALSkipsIneligibleProjects(t *testing.T) {
	stub := &backupWALStub{}
	db, _, svc := backupFixture(t, stub)
	check := func(reason string) {
		t.Helper()
		got, err := svc.List(t.Context(), "p")
		if err != nil || got.Enabled || got.Reason != reason || got.WAL != nil || got.WALUnavailable || stub.walCalls != 0 {
			t.Fatalf("unexpected probe for %s", reason)
		}
	}
	check("disabled")
	stub.enabled, stub.probeErr = true, errors.New("unreachable")
	check("unavailable")
	stub.probeErr = nil
	if err := db.UpdateProjectStatus(t.Context(), "p", contracts.ProjectStatusStopped, contracts.HealthStopped); err != nil {
		t.Fatal(err)
	}
	check("not_running")
	if err := db.UpdateProjectStatus(t.Context(), "p", contracts.ProjectStatusRunning, contracts.HealthHealthy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE project_deployments SET node_id='remote-node' WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	check("remote")
	if _, err := svc.Queue(t.Context(), "p"); !errors.Is(err, contracts.ErrDeploymentUnavailable) || stub.probeCalls != 2 || stub.walCalls != 0 {
		t.Fatal("remote backup reached the local Provisioner")
	}
}

func awaitBackup(t *testing.T, db *store.Store, id string, status contracts.OperationStatus) store.BackupJob {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		items, err := db.BackupHistory(t.Context(), "p")
		if err != nil || len(items) != 1 || items[0].OperationID != id {
			t.Fatalf("backup history: %+v %v", items, err)
		}
		if items[0].Status == status && items[0].FinishedAt != nil {
			return items[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected backup state %+v", items[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBackupAdmissionAndHistory(t *testing.T) {
	ctx := t.Context()
	started := make(chan contracts.DatabaseBackupRequest, 2)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	stub := &backupStub{call: func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		if check {
			t.Error("new job requested verification only")
		}
		started <- req
		<-release
		return backupEvidence(req), nil
	}}
	db, ops, svc := backupFixture(t, stub)
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	handler := NewRouter(RouterOptions{Auth: AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, SecureCookies: true}, Backups: svc})
	admin := authenticatedHTTPClient(t, handler)
	nodeHTTPClient{handler: handler}.request(t, "GET", backupRoute, nil, 401, "UNAUTHENTICATED")
	noCSRF := admin
	noCSRF.csrf = ""
	noCSRF.request(t, "POST", backupRoute, "{}", 403, "INVALID_CSRF")
	for _, raw := range []string{"null", `{"path":"other"}`, `{"backupId":"client"}`, "{}{}"} {
		admin.request(t, "POST", backupRoute, raw, 400, "INVALID_REQUEST")
	}
	admin.request(t, "POST", backupRoute, "{}", 503, "BACKUP_UNAVAILABLE")
	stub.enabled = true
	unlock, err := db.BeginInlineDelete(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	admin.request(t, "POST", backupRoute, "{}", 409, "PROJECT_BUSY")
	unlock()
	submit := func() string {
		response := admin.request(t, "POST", backupRoute, "{}", 202, "")
		var job struct {
			OperationID string `json:"operationId"`
		}
		if json.Unmarshal(response.Body.Bytes(), &job) != nil || job.OperationID == "" {
			t.Fatal("missing operation id")
		}
		return job.OperationID
	}
	id := submit()
	var req contracts.DatabaseBackupRequest
	select {
	case req = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("backup never started")
	}
	if req.ProjectID != "p" || req.Slug != "bee" || req.Revision != 1 || req.BackupID != id || submit() != id {
		t.Fatalf("unexpected request or duplicate job: %+v", req)
	}
	if _, err := ops.Create(ctx, "p", contracts.OperationRestart); !errors.Is(err, store.ErrBackupBusy) {
		t.Fatalf("restart during backup: %v", err)
	}
	if _, err := db.BeginInlineDelete(ctx, "p"); !errors.Is(err, store.ErrBackupBusy) {
		t.Fatalf("delete during backup: %v", err)
	}
	op, _ := ops.NewQueuedOperation("p", contracts.OperationUpdateConfig)
	if _, _, err := db.AdmitConfiguration(ctx, store.ConfigurationAdmission{ProjectID: "p", Operation: op, Owner: op.ID}); !errors.Is(err, store.ErrBackupBusy) {
		t.Fatalf("configuration during backup: %v", err)
	}
	close(release)
	job := awaitBackup(t, db, id, contracts.OperationSucceeded)
	if job.Backup == nil || job.Backup.Validate(req) != nil || len(started) != 0 {
		t.Fatal("missing or duplicated backup")
	}
	response := admin.request(t, "GET", backupRoute, nil, 200, "")
	var overview backups.Overview
	if response.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(response.Body.Bytes(), &overview) != nil || !overview.Enabled || overview.Reason != "ready" || len(overview.Jobs) != 1 || overview.Jobs[0].Backup == nil {
		t.Fatal("invalid backup history")
	}
	if err := db.PublishBackup(ctx, req, *job.Backup, time.Now()); err == nil {
		t.Fatal("published twice")
	}
	if _, err := ops.Create(ctx, "p", contracts.OperationRestart); err != nil {
		t.Fatal(err)
	}
	admin.request(t, "POST", backupRoute, "{}", 409, "PROJECT_BUSY")
}

func TestBackupConcurrentAdmission(t *testing.T) {
	const workers = 32
	var captures atomic.Int32
	release := make(chan struct{})
	stub := &backupStub{enabled: true, call: func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		captures.Add(1)
		<-release
		return backupEvidence(req), nil
	}}
	db, _, svc := backupFixture(t, stub)
	start := make(chan struct{})
	var wg sync.WaitGroup
	ids := make([]string, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			<-start
			ids[i], errs[i] = svc.Queue(t.Context(), "p")
		})
	}
	close(start)
	wg.Wait()
	close(release)
	for i, id := range ids {
		if errs[i] != nil || id == "" || id != ids[0] {
			t.Fatalf("request %d received %q, %v; expected %q", i, id, errs[i], ids[0])
		}
	}
	awaitBackup(t, db, ids[0], contracts.OperationSucceeded)
	if captures.Load() != 1 {
		t.Fatalf("started %d captures", captures.Load())
	}
}

func TestBackupResumeWaitsForOriginalWriter(t *testing.T) {
	ctx := t.Context()
	var attempts atomic.Int32
	stub := &backupStub{enabled: true, call: func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
		if !check {
			t.Error("restarted capture")
		}
		if attempts.Add(1) == 1 {
			return contracts.DatabaseBackup{}, &provisioner.ClientError{Code: "BACKUP_BUSY", Status: 409}
		}
		return backupEvidence(req), nil
	}}
	db, ops, svc := backupFixture(t, stub)
	op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
	if _, err := db.AdmitBackup(ctx, op); err != nil {
		t.Fatal(err)
	}
	req, err := db.BackupRequest(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.StartBackup(ctx, req, time.Now()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) && attempts.Load() < 2 {
		if err = svc.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	awaitBackup(t, db, op.ID, contracts.OperationSucceeded)
	if attempts.Load() != 2 {
		t.Fatalf("checks=%d", attempts.Load())
	}
}

func TestBackupRestartAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
		status  contracts.OperationStatus
	}{
		{"queued", false, contracts.OperationSucceeded}, {"running", true, contracts.OperationSucceeded}, {"mismatch", false, contracts.OperationFailed}, {"diagnostic", false, contracts.OperationFailed}, {"missing", true, contracts.OperationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stub := &backupStub{enabled: true, call: func(req contracts.DatabaseBackupRequest, check bool) (contracts.DatabaseBackup, error) {
				if check != tc.running {
					t.Errorf("recovery only=%v", check)
				}
				if tc.name == "mismatch" {
					req.ProjectID = "other"
				}
				if tc.name == "diagnostic" || tc.name == "missing" {
					return contracts.DatabaseBackup{}, &provisioner.ClientError{Code: "BACKUP_STORAGE", Message: "private-token /secret/directory"}
				}
				return backupEvidence(req), nil
			}}
			db, ops, svc := backupFixture(t, stub)
			op, _ := ops.NewQueuedOperation("p", contracts.OperationBackup)
			if _, err := db.AdmitBackup(ctx, op); err != nil {
				t.Fatal(err)
			}
			req, err := db.BackupRequest(ctx, op)
			if err != nil {
				t.Fatal(err)
			}
			if tc.running {
				if err = db.StartBackup(ctx, req, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err = svc.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			job := awaitBackup(t, db, op.ID, tc.status)
			if tc.status == contracts.OperationFailed && (job.Backup != nil || job.Failure == "" || strings.Contains(job.Failure, "private-token") || strings.Contains(job.Failure, "/secret/")) {
				t.Fatal("failed backup leaked evidence or diagnostics")
			}
			if err = db.DeleteProject(ctx, "p"); err != nil {
				t.Fatal(err)
			}
			if items, err := db.BackupHistory(ctx, "p"); err != nil || len(items) != 1 || items[0].Status != tc.status {
				t.Fatalf("lost backup after deletion: %v", err)
			}
		})
	}
}
