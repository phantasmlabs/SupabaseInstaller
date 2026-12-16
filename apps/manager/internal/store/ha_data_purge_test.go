package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHAPurgeRequiresReceiptsAcrossRestart(t *testing.T) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	file := filepath.Join(t.TempDir(), "purge.db")
	open := func() *Store { s, e := Open(file); must(e); return s }
	s := open()
	defer func() { s.Close() }()
	d, trust, w := readyDCS(t, s)
	z, run := readySeed(t, s, d)
	must(s.BeginHASeed(ctx, z))
	final := z
	final.State, final.SystemID, final.UpdatedAt = "initialized", "123", time.Now().UTC()
	must(s.CompleteHASeed(ctx, z, final))
	must(s.HoldHA(ctx, d.ServerID, d.ID))
	h, e := s.HAMaintenance(ctx)
	must(e)
	j := HAShutdown{d.ServerID, h[d.ServerID], d.ID}
	_, e = s.HAPurgePlan(ctx, j)
	requireHAConflict(t, e)
	must(s.RequestHARuntimeCleanup(ctx, j))
	stopping := dcsTransition(run, "stopping", "")
	must(s.UpdateHADCS(ctx, run, stopping))
	must(s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")))
	_, e = s.HAPurgePlan(ctx, j)
	requireHAConflict(t, e)
	moving := moveTrust(t, s, trust, "removing", "")
	moveTrust(t, s, moving, "removed", "removed")
	p, e := s.HAPurgePlan(ctx, j)
	must(e)
	if p.Receipts != -1 || p.Workspace != w.ID || p.System != "123" {
		t.Fatal(p)
	}
	bad := p
	bad.Hold = j.Run
	requireHAConflict(t, s.BeginHAPurge(ctx, bad))
	must(s.BeginHAPurge(ctx, p))
	requireHAConflict(t, s.BeginHAPurge(ctx, p))
	requireHAConflict(t, s.AckHAPurge(ctx, bad, 0))
	must(s.AckHAPurge(ctx, p, 0))
	must(s.AckHAPurge(ctx, p, 2))
	must(s.Close())
	s = open()
	p, e = s.HAPurgePlan(ctx, j)
	must(e)
	if p.Receipts != 5 {
		t.Fatal(p)
	}
	status, e := s.HAMaintenanceStatus(ctx)
	must(e)
	if status.DataPurges[j.Server] != j.Run {
		t.Fatal(status)
	}
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	removing := workspaceTransition(w, "removing", "")
	requireHAConflict(t, s.UpdateHAWorkspace(ctx, w, removing))
	must(s.AckHAPurge(ctx, p, 1))
	must(s.UpdateHAWorkspace(ctx, w, removing))
	requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
	must(s.UpdateHAWorkspace(ctx, removing, workspaceTransition(removing, "removed", "removed")))
	jobs, e := s.PendingHAPurges(ctx)
	must(e)
	if len(jobs) != 0 {
		t.Fatal(jobs)
	}
	must(s.ReleaseHAHold(ctx, j.Server, j.Hold))
	must(s.RetireHAServer(ctx, j.Server))
	if seeds, e := s.HASeeds(ctx); e != nil || len(seeds) != 0 {
		t.Fatal(seeds, e)
	}
	if _, e := s.HASeed(ctx, j.Server); e != ErrNotFound {
		t.Fatal(e)
	}
}
