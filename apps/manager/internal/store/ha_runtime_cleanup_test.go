package store

import (
	"path/filepath"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestHARuntimeCleanup(t *testing.T) {
	for _, startAfterStop := range []bool{false, true} {
		name := "running"
		if startAfterStop {
			name = "already stopped"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			must := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			file := filepath.Join(t.TempDir(), "runtime.db")
			open := func() *Store { s, e := Open(file); must(e); return s }
			s := open()
			defer func() { s.Close() }()
			d, trust, workspace := readyDCS(t, s)
			seed, run := readySeed(t, s, d)
			must(s.BeginHASeed(ctx, seed))
			final := seed
			final.State, final.SystemID, final.UpdatedAt = "initialized", "123", time.Now().UTC()
			must(s.CompleteHASeed(ctx, seed, final))
			must(s.HoldHA(ctx, d.ServerID, d.ID))
			inv, e := s.HAMaintenanceStatus(ctx)
			must(e)
			j := HAShutdown{Server: d.ServerID, Hold: inv.Holds[d.ServerID], Run: d.ID}
			if inv.Runs[j.Server] != j.Run || len(inv.RuntimeCleanups) != 0 {
				t.Fatal(inv)
			}
			for _, bad := range []HAShutdown{{j.Server, j.Server, j.Run}, {j.Server, j.Hold, j.Hold}, {j.Hold, j.Hold, j.Run}} {
				requireHAConflict(t, s.RequestHARuntimeCleanup(ctx, bad))
			}
			check := func(kind, id string) {
				t.Helper()
				next, op, e := s.NextHAShutdown(ctx, j)
				must(e)
				if next != kind || op != id {
					t.Fatal(next, op)
				}
			}
			if startAfterStop {
				must(s.RequestHAShutdown(ctx, j))
			} else {
				must(s.RequestHARuntimeCleanup(ctx, j))
				requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
			}
			check("dcs", j.Run)
			requireHAConflict(t, s.UpdateHATrust(ctx, trust, trustTransition(trust, "removing", "")))
			stopping := dcsTransition(run, "stopping", "")
			must(s.UpdateHADCS(ctx, run, stopping))
			must(s.UpdateHADCS(ctx, stopping, dcsTransition(stopping, "stopped", "stopped")))
			if startAfterStop {
				check("done", j.Run)
			}
			must(s.RequestHARuntimeCleanup(ctx, j))
			// A duplicate shutdown cannot downgrade the earlier cleanup.
			must(s.RequestHAShutdown(ctx, j))
			check("trust", trust.ID)
			rotation := contracts.HATrustRotation{CurrentID: trust.ID, Next: trust}
			rotation.Next.ID = strings.Repeat("e", 32)
			rotation.Next.CreatedAt = time.Now().UTC()
			rotation.Next = trustTransition(rotation.Next, "installing", "pending")
			rotation.Next.ExpiresAt = trust.ExpiresAt.Add(time.Hour)
			requireHAConflict(t, s.BeginHATrustRotation(ctx, rotation))
			removing := moveTrust(t, s, trust, "removing", "")
			partial := removing
			partial.Members[0].State = "removed"
			partial.UpdatedAt = time.Now().UTC()
			must(s.UpdateHATrust(ctx, removing, partial))
			must(s.Close())
			s = open()
			check("trust", trust.ID)
			inv, e = s.HAMaintenanceStatus(ctx)
			must(e)
			if len(inv.Shutdowns) != 0 || inv.RuntimeCleanups[j.Server] != j.Run || inv.Holds[j.Server] != j.Hold {
				t.Fatal(inv)
			}
			jobs, e := s.PendingHAShutdowns(ctx)
			must(e)
			if len(jobs) != 1 || jobs[0] != j {
				t.Fatal(jobs)
			}
			requireHAConflict(t, s.ReleaseHAHold(ctx, j.Server, j.Hold))
			moveTrust(t, s, partial, "removed", "removed")
			check("done", j.Run)
			must(s.RequestHARuntimeCleanup(ctx, j))
			jobs, e = s.PendingHAShutdowns(ctx)
			must(e)
			if len(jobs) != 0 {
				t.Fatal(jobs)
			}
			requireHAConflict(t, s.RetireHAServer(ctx, j.Server))
			must(s.ReleaseHAHold(ctx, j.Server, j.Hold))
			requireHAConflict(t, s.RequestHARuntimeCleanup(ctx, j))
			_, _, e = s.NextHAShutdown(ctx, j)
			requireHAConflict(t, e)
			if v, e := s.HASeed(ctx, j.Server); e != nil || v != final {
				t.Fatal(v, e)
			}
			if w, e := s.HAWorkspace(ctx, workspace.ID); e != nil || w != workspace {
				t.Fatal(w, e)
			}
			server, e := s.HAServer(ctx, j.Server)
			must(e)
			_, e = s.HAServerEnvelope(ctx, server)
			must(e)
		})
	}
}

func TestHARuntimeCleanupRefusesRotation(t *testing.T) {
	ctx := t.Context()
	s, e := Open(filepath.Join(t.TempDir(), "cleanup.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	d, trust, _ := readyDCS(t, s)
	_, _ = readySeed(t, s, d)
	if e = s.HoldHA(ctx, d.ServerID, d.ID); e != nil {
		t.Fatal(e)
	}
	holds, e := s.HAMaintenance(ctx)
	if e != nil {
		t.Fatal(e)
	}
	rotation := contracts.HATrustRotation{CurrentID: trust.ID, Next: trust}
	rotation.Next.ID = strings.Repeat("e", 32)
	rotation.Next.CreatedAt = time.Now().UTC()
	rotation.Next = trustTransition(rotation.Next, "installing", "pending")
	rotation.Next.ExpiresAt = trust.ExpiresAt.Add(time.Hour)
	if e = s.BeginHATrustRotation(ctx, rotation); e != nil {
		t.Fatal(e)
	}
	requireHAConflict(t, s.RequestHARuntimeCleanup(ctx, HAShutdown{Server: d.ServerID, Hold: holds[d.ServerID], Run: d.ID}))
	if jobs, e := s.PendingHAShutdowns(ctx); e != nil || len(jobs) > 0 {
		t.Fatal(jobs, e)
	}
}
