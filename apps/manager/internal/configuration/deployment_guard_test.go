package configuration

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/operation"
	projectservice "supabase-manager/apps/manager/internal/project"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestHAConfigurationQueueDoesNotStageCandidate(t *testing.T) {
	o, database, _, project, _, _ := newHAConfigurationGuardFixture(t, false)
	before, err := database.GetConfiguration(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	changed := before.Configuration.General
	changed.SiteURL = "https://must-not-stage.example.com"
	if _, _, err := o.Queue(context.Background(), project.ID, contracts.ConfigurationPatch{General: &changed}); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
		t.Fatalf("Queue() error = %v", err)
	}
	after, err := database.GetConfiguration(context.Background(), project.ID)
	if err != nil || after.Revision != before.Revision || after.Configuration.General.SiteURL != before.Configuration.General.SiteURL {
		t.Fatalf("configuration changed: before=%#v after=%#v err=%v", before, after, err)
	}
	if o.tryAcquire(project.ID) == false {
		t.Fatal("HA admission acquired the in-process lock")
	}
	o.release(project.ID)
}

func TestHAConfigurationRunAndResumeTerminalizeBeforeRuntimeOrLookup(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "resume"}[resume], func(t *testing.T) {
			o, database, operations, project, op, lease := newHAConfigurationGuardFixture(t, true)
			capture := &captureReconcileProvisioner{}
			o.provisioner = capture
			if !resume {
				if !o.tryAcquire(project.ID) {
					t.Fatal("fixture could not acquire lock")
				}
				o.leaseMu.Lock()
				o.leases[project.ID] = lease
				o.leaseMu.Unlock()
			}
			stale := project
			stale.Deployment = contracts.LocalDeployment()
			lookups := 0
			if resume {
				if err := o.Resume(context.Background(), func(context.Context, string) (contracts.Project, error) { lookups++; return stale, nil }); err != nil {
					t.Fatal(err)
				}
			} else if _, err := o.Run(context.Background(), stale, op, store.ConfigurationSnapshot{}); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
				t.Fatalf("Run() error = %v", err)
			}
			got := waitRecoveryOperation(t, operations, op.ID)
			if got.Status != operation.Failed || capture.request.ProjectID != "" || lookups != 0 {
				t.Fatalf("operation=%s request=%#v lookups=%d", got.Status, capture.request, lookups)
			}
			if owned, err := database.OwnsConfigurationLease(context.Background(), project.ID, op.ID, lease.Fence, time.Now()); err != nil || owned {
				t.Fatalf("lease owned=%v err=%v", owned, err)
			}
			if !o.tryAcquire(project.ID) {
				t.Fatal("deployment rejection leaked in-process lock")
			}
			o.release(project.ID)
		})
	}
}

func TestCancelledDeploymentCheckKeepsDurableLeaseButAllowsResume(t *testing.T) {
	o, db, ops, p, queued, lease := newHAConfigurationGuardFixture(t, true)
	if !o.tryAcquire(p.ID) {
		t.Fatal("could not acquire local lock")
	}
	o.leases[p.ID] = lease
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := o.Run(ctx, p, queued, store.ConfigurationSnapshot{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled routing check: %v", err)
	}
	if got, err := ops.Get(t.Context(), queued.ID); err != nil || got.Status != operation.Queued {
		t.Fatalf("cancelled worker changed durable operation: %+v, %v", got, err)
	}
	if owned, err := db.OwnsConfigurationLease(t.Context(), p.ID, queued.ID, lease.Fence, time.Now()); err != nil || !owned {
		t.Fatalf("lost recoverable lease: owned=%v err=%v", owned, err)
	}
	if !o.tryAcquire(p.ID) {
		t.Fatal("cancelled worker blocked recovery")
	}
	o.release(p.ID)
}

func TestRejectDeploymentDoesNotReleaseReplacementLease(t *testing.T) {
	o, database, operations, project, stale, staleLease := newHAConfigurationGuardFixture(t, true)
	if err := database.ReleaseConfigurationLeaseOwned(context.Background(), project.ID, stale.ID, staleLease.Fence); err != nil {
		t.Fatal(err)
	}
	if err := operations.Start(context.Background(), stale.ID); err != nil {
		t.Fatal(err)
	}
	if err := operations.Fail(context.Background(), stale.ID, "TEST", errors.New("superseded")); err != nil {
		t.Fatal(err)
	}
	other := operation.Operation{ID: "replacement-op", ProjectID: project.ID, Type: operation.TypeUpdateConfig, Status: operation.Queued, CreatedAt: time.Now()}
	current, err := database.GetConfiguration(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, replacement, err := database.AdmitConfiguration(context.Background(), store.ConfigurationAdmission{Operation: other, ProjectID: project.ID, Owner: other.ID, ExpectedRevision: current.Revision, Configuration: current.Configuration, OperationKind: "UPDATE_CONFIG", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = o.rejectDeployment(context.Background(), stale, contracts.ErrDeploymentUnavailable)
	if owned, err := database.OwnsConfigurationLease(context.Background(), project.ID, other.ID, replacement.Fence, time.Now()); err != nil || !owned {
		t.Fatalf("replacement lease owned=%v err=%v", owned, err)
	}
}

func newHAConfigurationGuardFixture(t *testing.T, admit bool) (*Orchestrator, *store.Store, *operation.Service, contracts.Project, operation.Operation, store.ConfigurationLease) {
	t.Helper()
	database, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	cfg := projectservice.DefaultConfiguration(contracts.PresetLightweight)
	cfg.General = contracts.GeneralConfig{Domain: "ha.example.com", SiteURL: "https://ha.example.com", SupabaseVersion: "self-hosted/v0.8.0"}
	p := contracts.Project{ID: "ha-config", Name: "HA", Slug: "ha", Services: cfg.Services, Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA, NodeID: contracts.LocalNodeID, Generation: 2}}
	if err := database.CreateProject(context.Background(), p, cfg); err != nil {
		t.Fatal(err)
	}
	ops := operation.NewService(database, func() string { return "ha-config-op" }, time.Now)
	o := NewOrchestrator(database, ops)
	if !admit {
		return o, database, ops, p, operation.Operation{}, store.ConfigurationLease{}
	}
	op := operation.Operation{ID: "ha-config-op", ProjectID: p.ID, Type: operation.TypeUpdateConfig, Status: operation.Queued, CreatedAt: time.Now()}
	candidate := cfg
	candidate.General.SiteURL = "https://candidate.example.com"
	_, lease, err := database.AdmitConfiguration(context.Background(), store.ConfigurationAdmission{Operation: op, ProjectID: p.ID, Owner: op.ID, ExpectedRevision: 1, Configuration: candidate, OperationKind: "UPDATE_CONFIG", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return o, database, ops, p, op, lease
}

type replaceLeaseProvisioner struct{ replace func() }

func (p replaceLeaseProvisioner) Reconcile(_ context.Context, request contracts.ReconcileProjectRequest) (contracts.ReconcileProjectResponse, error) {
	p.replace()
	return contracts.ReconcileProjectResponse{OperationID: request.OperationID, ProjectID: request.ProjectID, EnabledServices: enabledServices(request.Configuration)}, nil
}

func TestSupersededConfigurationCannotUseOrPublishReplacementPorts(t *testing.T) {
	for _, duringCall := range []bool{false, true} {
		t.Run(map[bool]string{true: "in-flight", false: "before-dispatch"}[duringCall], func(t *testing.T) {
			o, db, _, p, snapshot, lease, stale := newRecoveryFixture(t, "UPDATE_CONFIG")
			ctx := t.Context()
			nextOp := contracts.Operation{ID: "new-owner", ProjectID: p.ID, Type: operation.TypeUpdateConfig, Status: operation.Queued, CreatedAt: time.Now()}
			replace := func() {
				if err := db.ReleaseConfigurationLeaseOwned(ctx, p.ID, stale.ID, lease.Fence); err != nil {
					t.Fatal(err)
				}
				next := snapshot.Configuration
				next.Network.APIPort = 8443
				_, nextLease, err := db.AdmitConfiguration(ctx, store.ConfigurationAdmission{Operation: nextOp, Owner: nextOp.ID, ProjectID: p.ID, Configuration: next, ExpectedDeployment: contracts.LocalDeployment()})
				if err != nil {
					t.Fatal(err)
				}
				if !o.tryAcquire(p.ID) {
					t.Fatal("expected replacement to own local lock")
				}
				o.leases[p.ID] = nextLease
			}
			called := false
			o.provisioner = replaceLeaseProvisioner{replace: func() { called = true; replace() }}
			if !duringCall {
				replace()
			}
			if _, err := o.Run(ctx, p, stale, snapshot); !errors.Is(err, store.ErrStaleConfiguration) {
				t.Fatalf("stale result returned %v", err)
			}
			if called != duringCall {
				t.Fatalf("unexpected provisioning call: %v", called)
			}
			if o.tryAcquire(p.ID) {
				t.Fatal("released replacement's local lock")
			}
			if owned, err := db.OwnsConfigurationLease(ctx, p.ID, nextOp.ID, o.leases[p.ID].Fence, time.Now()); err != nil || !owned {
				t.Fatalf("replacement lost the durable lease: %v", err)
			}
			if _, err := db.ReservedPort(ctx, p.ID, "API"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("stale worker published the new port: %v", err)
			}
			if used, err := db.PortInUse(ctx, 8443); err != nil || !used {
				t.Fatalf("pending port lost: %v", err)
			}
			current, err := db.GetConfiguration(ctx, p.ID)
			if err != nil || current.LastGoodRevision != 1 || current.Configuration.Network.APIPort != 8443 {
				t.Fatalf("replacement configuration changed: %v", err)
			}
		})
	}
}
