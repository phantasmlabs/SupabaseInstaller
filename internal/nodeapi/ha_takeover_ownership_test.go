package nodeapi

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

func ownershipRequest(t *testing.T) contracts.HASwitchRequest {
	t.Helper()
	id := func(s string) string { return strings.Repeat(s, 32) }
	w := contracts.HAWorkspaceRequest{ID: id("2"), ServerID: id("1"), ManifestSHA256: strings.Repeat("c", 64), Scope: "sbi-ha-" + id("1"), Seat: "B", NodeID: "b", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80, Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c", WriterPort: 6202}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: id("3"), ServerID: w.ServerID, ManifestSHA256: w.ManifestSHA256, Scope: w.Scope, Seat: w.Seat, NodeID: w.NodeID, Generation: w.Generation, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: hapki.ExpiresAt(time.Now())}
	d := contracts.HADCSRequest{ID: id("4"), Action: "check", Workspace: w, Trust: trust}
	return contracts.HASwitchRequest{ID: id("8"), Epoch: time.Now().UnixNano(), PrimaryID: id("5"), SeedID: id("6"), StandbyID: id("7"), SystemID: "123", DCS: d, Action: "inspect", Leader: "A", Target: "A"}
}

func TestTakeoverOwnershipPreflight(t *testing.T) {
	q := ownershipRequest(t)
	root := t.TempDir()
	const pg = "NODE_HA_STANDBY_IMAGE"
	const etcd = "NODE_HA_ETCD_IMAGE"
	image := "sha256:" + strings.Repeat("a", 64)
	t.Setenv(pg, image)
	t.Setenv(etcd, image)
	r, check, err := takeoverOwnership(root, q)
	if err != nil || check == nil || r.Root != root || r.Image != image {
		t.Fatal("preflight rejected valid standby", err)
	}
	if check(t.Context(), func() error { t.Fatal("accepted absent pins"); return nil }) == nil {
		t.Fatal("missing pins")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("preflight mutated storage")
	}
	reject := func(path string, bad contracts.HASwitchRequest) {
		t.Helper()
		if _, fn, err := takeoverOwnership(path, bad); err == nil || fn != nil {
			t.Fatal("bad takeover accepted")
		}
	}
	reject("/", q)
	reject("relative", q)
	bad := q
	bad.Action = "ready"
	reject(root, bad)
	bad = q
	bad.Leader, bad.Target = "B", "B"
	reject(root, bad)
	for _, name := range []string{pg, etcd} {
		t.Setenv(name, "postgres:latest")
		reject(root, q)
		t.Setenv(name, image)
	}
}

func TestTakeoverOwnershipLocksAndClaims(t *testing.T) {
	q := ownershipRequest(t)
	root := t.TempDir()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w := q.DCS.Workspace
	w.Action = "prepare"
	must(haworkspace.Apply(ctx, root, w))
	w.Action = "check"
	now := time.Now().UTC().Truncate(time.Second)
	bundle, err := hapki.Issue(w.Scope, now)
	must(err)
	defer bundle.Clear()
	trust := q.DCS.Trust
	trust.ExpiresAt = hapki.ExpiresAt(now)
	trust.Action = "install"
	trust.Files = maps.Clone(bundle.Members[1].Etcd)
	maps.Copy(trust.Files, bundle.Members[1].Patroni)
	trust.SHA256 = contracts.HATrustDigest(trust.Files)
	must(hatruststore.Apply(ctx, root, trust))
	trust.Files = nil
	trust.Action = "check"
	q.DCS.Trust = trust
	d := q.DCS
	node := ".ha-work-" + w.NodeID
	ok := func() error { return nil }
	must(haworkspace.WithDCS(ctx, root, w, "start", d.ID, ok))
	must(hatruststore.WithDCS(ctx, root, trust, "start", d.ID, ok))
	verify := func(_ context.Context, path string, req contracts.HADCSRequest) error {
		if req.ID != d.ID || req.Action != "check" || path != root {
			t.Fatal("wrong DCS check")
		}
		return nil
	}
	own := standbyOwnershipCheck(root, q, verify)
	reject := func(e error) {
		t.Helper()
		if e == nil {
			t.Fatal("missing or stale identity accepted")
		}
	}
	unexpected := func() error { t.Fatal("unexpected sample"); return nil }
	reject(own(ctx, unexpected))
	_, op, proof := standbyPin(contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: d, Action: "check"})
	must(haworkspace.WithDCS(ctx, root, w, "check", d.ID, func() error {
		return haagentfs.WithPrimary(ctx, root, node, w.ID, "start", op, proof[:], ok)
	}))
	sentinel := errors.New("remote sample rejected")
	if e := own(ctx, func() error {
		for _, try := range []func(context.Context) error{
			func(c context.Context) error { return haworkspace.WithDCS(c, root, w, "check", d.ID, ok) },
			func(c context.Context) error { return hatruststore.WithDCS(c, root, trust, "check", d.ID, ok) },
			func(c context.Context) error {
				return haagentfs.WithPrimary(c, root, node, w.ID, "stop", op, proof[:], unexpected)
			},
		} {
			timed, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			err := try(timed)
			cancel()
			if err == nil || timed.Err() != context.DeadlineExceeded {
				t.Fatal("maintenance not excluded", err)
			}
		}
		return sentinel
	}); !errors.Is(e, sentinel) {
		t.Fatal("sample failure lost", e)
	}
	must(own(ctx, ok))
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	reject(own(interrupted, func() error { cancel(); return nil }))
	reject(standbyOwnershipCheck(root, q, func(context.Context, string, contracts.HADCSRequest) error { return sentinel })(ctx, unexpected))
	stale := q
	stale.StandbyID = strings.Repeat("9", 32)
	reject(standbyOwnershipCheck(root, stale, verify)(ctx, unexpected))
	must(haagentfs.ClaimSwitch(root, node, w.ID, q.ID, q.Epoch, false))
	reject(own(ctx, unexpected))
	must(haagentfs.ClaimSwitch(root, node, w.ID, q.ID, q.Epoch, true))
	must(own(ctx, ok))
	must(os.Remove(filepath.Join(root, ".ha-trust-"+w.NodeID, trust.ID, "client.key")))
	reject(own(ctx, unexpected))
}
