package haworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestPurgeResumesOnlyBoundStoppedWorkspace(t *testing.T) {
	root, w := t.TempDir(), request(t, "B")
	ctx := t.Context()
	must(t, Apply(ctx, root, w))
	q := contracts.HAPurgeRequest{Workspace: action(w, "check"), RunID: strings.Repeat("1", 32), HoldID: strings.Repeat("2", 32), SeedID: strings.Repeat("3", 32), SystemID: "234", Action: "probe"}
	dcs := func(op, id string) error { return WithDCS(ctx, root, q.Workspace, op, id, func() error { return nil }) }
	must(t, dcs("start", q.RunID))
	calls := 0
	run := func() error {
		return Purge(ctx, root, q, "", "", func(claimed, resume, remove bool) error {
			if claimed {
				t.Fatal("unclaimed seat")
			}
			if remove {
				calls++
				if calls == 1 {
					return errors.New("lost reply")
				}
			}
			return nil
		})
	}
	if run() == nil {
		t.Fatal("running")
	}
	must(t, dcs("stop", q.RunID))
	dir := filepath.Join(location(root, w), "etcd", "member", "snap")
	must(t, os.MkdirAll(dir, 0700))
	db := filepath.Join(dir, "db")
	must(t, os.Symlink(root, db))
	if run() == nil {
		t.Fatal("accepted symlink")
	}
	must(t, os.Remove(db))
	must(t, os.WriteFile(db, []byte("test"), 0600))
	must(t, run())
	if _, e := os.Stat(db); e != nil || calls != 0 {
		t.Fatal("probe changed data")
	}
	q.Action = "purge"
	if run() == nil || calls != 1 || dcs("start", strings.Repeat("4", 32)) == nil {
		t.Fatal("lost intent")
	}
	hold := q.HoldID
	q.HoldID = strings.Repeat("5", 32)
	if run() == nil {
		t.Fatal("different hold")
	}
	q.HoldID = hold
	must(t, run())
	must(t, run())
	if _, e := os.Stat(db); !errors.Is(e, os.ErrNotExist) || calls != 2 {
		t.Fatal("not purged")
	}
	must(t, Apply(ctx, root, action(w, "remove")))
	must(t, run())
	if Apply(context.Background(), root, w) == nil {
		t.Fatal("reused retired workspace")
	}
}
