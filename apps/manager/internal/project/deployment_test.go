package project

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestCreateNormalizesDeploymentIndependentlyOfServicePreset(t *testing.T) {
	for _, preset := range []contracts.Preset{contracts.PresetLightweight, contracts.PresetStandard, contracts.PresetFull, contracts.PresetCustom} {
		for _, mode := range []contracts.DeploymentMode{"", contracts.DeploymentModeStandalone} {
			t.Run(string(preset)+"/"+string(mode), func(t *testing.T) {
				db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				draft := validDraft()
				general := draft.Configuration.General
				draft.Configuration = DefaultConfiguration(preset)
				draft.Configuration.General = general
				draft.Preset, draft.Deployment.Mode = preset, mode
				created, err := NewService(db, func() string { return "p" }, time.Now).Create(context.Background(), draft)
				if err != nil {
					t.Fatal(err)
				}
				want := contracts.LocalDeployment()
				if created.Deployment != want || created.Preset != preset || created.Services != draft.Configuration.Services {
					t.Fatalf("unexpected creation: %#v", created)
				}
				persisted, err := db.GetProject(context.Background(), "p")
				if err != nil || persisted.Deployment != want {
					t.Fatalf("persisted=%#v err=%v", persisted.Deployment, err)
				}
			})
		}
	}
}

func TestCreateRejectsUnsupportedModeBeforeIdentityOrSecretGeneration(t *testing.T) {
	for _, tc := range []struct {
		mode contracts.DeploymentMode
		want error
	}{
		{contracts.DeploymentModeHA, contracts.ErrDeploymentUnavailable},
		{"unknown", contracts.ErrInvalidDeploymentMode},
		{"Standalone", contracts.ErrInvalidDeploymentMode},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			draft := validDraft()
			draft.Deployment.Mode = tc.mode
			service := NewService(nil, func() string { t.Fatal("generated an identity for unsupported mode"); return "p" }, time.Now)
			if _, err := service.Create(context.Background(), draft); !errors.Is(err, tc.want) {
				t.Fatalf("error=%v want=%v", err, tc.want)
			}
		})
	}
}

func TestCreateMapsPendingDomainToProjectConflict(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	draft := validDraft()
	first, err := NewService(db, func() string { return "p" }, time.Now).Create(t.Context(), draft)
	if err != nil {
		t.Fatal(err)
	}
	next := draft.Configuration
	next.General.Domain = "other.example.com"
	op := contracts.Operation{ID: "update", ProjectID: first.ID, Type: contracts.OperationUpdateConfig, Status: contracts.OperationQueued, CreatedAt: time.Now()}
	_, _, err = db.AdmitConfiguration(t.Context(), store.ConfigurationAdmission{
		Operation: op, ProjectID: first.ID, Owner: op.ID, Configuration: next,
		ExpectedDeployment: contracts.LocalDeployment(),
	})
	if err != nil {
		t.Fatal(err)
	}
	draft.Slug = "other"
	draft.Name = "Other"
	draft.Configuration.General.Domain = next.General.Domain
	if _, err := NewService(db, func() string { return "second" }, time.Now).Create(t.Context(), draft); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v, want project conflict for a reserved domain", err)
	}
}
