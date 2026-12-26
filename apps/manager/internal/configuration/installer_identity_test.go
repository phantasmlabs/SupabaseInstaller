package configuration

import (
	"testing"

	"supabase-manager/internal/contracts"
)

func TestInstallerStoppedProofDoesNotAuthorizeEnrollment(t *testing.T) {
	o, _, p := migrationFixture(t, "paused-app")
	ctx := t.Context()
	if err := o.store.UpdateProjectStatus(ctx, p.ID, contracts.ProjectStatusStopped, contracts.HealthStopped); err != nil {
		t.Fatal(err)
	}
	if _, err := o.InstallerProof(ctx, p); err == nil {
		t.Fatal("accepted stale RUNNING admission")
	}
	p.Status, p.Health = contracts.ProjectStatusStopped, contracts.HealthStopped
	if proof, err := o.InstallerProof(ctx, p); err != nil || proof == "" {
		t.Fatal("valid cold inspection denied", err)
	}
	if ready, err := o.store.BackupIdentityReady(ctx, p); err != nil || ready {
		t.Fatal("admitted offline migration", err)
	}
	p.Health = contracts.HealthUnhealthy
	if _, err := o.InstallerProof(ctx, p); err == nil {
		t.Fatal("ambiguous state")
	}
	p.Health = contracts.HealthStopped
	if _, err := o.store.DB().Exec("UPDATE projects SET last_good_revision=0 WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := o.InstallerProof(ctx, p); err == nil {
		t.Fatal("accepted stale revision")
	}
}
