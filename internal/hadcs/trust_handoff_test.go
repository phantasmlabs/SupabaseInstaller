package hadcs

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
)

func TestHandoffRetainsEtcdMemberAndRebindsTLS(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	old := sample(t)
	w := old.Workspace
	w.Action = "prepare"
	must(haworkspace.Apply(ctx, root, w))
	issue := func(id string, now time.Time) contracts.HATrustRequest {
		r := old.Trust
		bundle, e := hapki.IssueMembers(w.Scope, now)
		must(e)
		defer bundle.Clear()
		pg, e := hapki.IssuePostgres(w.Scope, now)
		must(e)
		r.Files = maps.Clone(bundle.Members[1].Etcd)
		maps.Copy(r.Files, bundle.Members[1].Patroni)
		maps.Copy(r.Files, pg[1])
		r.ID, r.ExpiresAt, r.SHA256, r.Action = id, hapki.ExpiresAt(now), contracts.HATrustDigest(r.Files), "install"
		must(hatruststore.Apply(ctx, root, r))
		r.Files, r.Action = nil, "check"
		return r
	}
	old.Trust = issue(old.Trust.ID, time.Now().UTC().Add(-time.Hour))
	next := old
	next.ID = strings.Repeat("8", 32)
	next.Trust = issue(strings.Repeat("9", 32), time.Now().UTC())
	engine := &engine{t: t}
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64)}
	call := func(d contracts.HADCSRequest, act string) error {
		d.Action = act
		return haworkspace.WithDCS(ctx, root, d.Workspace, act, d.ID, func() error {
			return hatruststore.WithDCS(ctx, root, d.Trust, act, d.ID, func() error { return r.apply(ctx, root, d, engine.run) })
		})
	}
	must(call(old, "start"))
	original := engine.c.HostConfig.Mounts[0]
	path := filepath.Join(original.Source, "member")
	must(os.WriteFile(path, []byte("retained"), 0600))
	if call(next, "start") == nil {
		t.Fatal("replacement started before shutdown")
	}
	must(call(old, "stop"))
	retired := old.Trust
	retired.Action = "remove"
	must(hatruststore.Apply(ctx, root, retired))
	must(call(next, "probe"))
	must(call(next, "start"))
	must(call(next, "check"))
	if engine.c.HostConfig.Mounts[0] != original {
		t.Fatal("changed etcd data mount")
	}
	for _, m := range engine.c.HostConfig.Mounts[1:] {
		if !m.ReadOnly || !strings.Contains(m.Source, "/"+next.Trust.ID+"/") {
			t.Fatal("stale member credentials")
		}
	}
	data, e := os.ReadFile(path)
	must(e)
	if string(data) != "retained" || call(old, "check") == nil || call(old, "stop") == nil {
		t.Fatal("lost member state or accepted retired operation")
	}
}
