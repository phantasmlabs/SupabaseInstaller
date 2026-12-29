package dbbackup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func TestSeatSnapshotEncryptedIsolatedRestore(t *testing.T) {
	_, _, key, _ := repositoryFixture(t)
	q := seatFixtureRequest(t)
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	var dirs [3]string
	for i, name := range seatNames {
		dirs[i] = filepath.Join(root, name)
		fixtureWrite(t, filepath.Join(dirs[i], "member", "data"), "private-"+name)
	}
	read := func(_ context.Context, _ contracts.HAPurgeRequest, f func(string, string, string) error) error {
		return f(dirs[0], dirs[1], dirs[2])
	}
	check := func(_ context.Context, paths [3]string, id string) error {
		if id != "234" {
			return ErrSource
		}
		for i, dir := range paths {
			data, e := os.ReadFile(filepath.Join(dir, "member", "data"))
			if e != nil || string(data) != "private-"+seatNames[i] {
				return ErrSource
			}
		}
		return nil
	}
	archive, target := filepath.Join(root, "offline.enc"), filepath.Join(root, "restored")
	got, e := backupSeat(t.Context(), read, q, key, archive, check)
	if e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(archive)
	if e != nil || bytes.Contains(data, []byte("private-")) {
		t.Fatal("archive exposed data")
	}
	if _, e := backupSeat(t.Context(), read, q, key, archive, check); e == nil {
		t.Fatal("replaced backup")
	}
	if e := os.Symlink(root, filepath.Join(dirs[0], "bad")); e != nil {
		t.Fatal(e)
	}
	if _, e := backupSeat(t.Context(), read, q, key, archive+".bad", check); e == nil {
		t.Fatal("accepted link")
	}
	changed := q
	changed.RunID = strings.Repeat("4", 32)
	if _, e := restoreSeat(t.Context(), changed, key, archive, got.SHA256, target, check); e == nil {
		t.Fatal("wrong run")
	}
	if _, e := restoreSeat(t.Context(), q, key, archive, strings.Repeat("0", 64), target, check); e == nil {
		t.Fatal("wrong digest")
	}
	if _, e := restoreSeat(t.Context(), q, key, archive, got.SHA256, target, checkStoppedData); e == nil {
		t.Fatal("no valid control data")
	}
	if current, e := restoreSeat(t.Context(), q, key, archive, got.SHA256, target, check); e != nil || current != got {
		t.Fatal(current, e)
	}
	if _, e := restoreSeat(t.Context(), q, key, archive, got.SHA256, target, check); e == nil {
		t.Fatal("replaced existing directory")
	}
}

func seatFixtureRequest(t *testing.T) contracts.HAPurgeRequest {
	t.Helper()
	server := strings.Repeat("b", 32)
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("a", 32), ServerID: server, Scope: "sbi-ha-" + server, Seat: "B", NodeID: "b", Generation: 9, ManifestSHA256: strings.Repeat("c", 64), Replication: "strict_sync", MaxConnections: 64, Action: "check", Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 5432}, {NodeID: "b", WriterPort: 5432}, {NodeID: "c"}}}
	files, e := w.Files()
	if e != nil {
		t.Fatal(e)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	return contracts.HAPurgeRequest{Workspace: w, Action: "probe", RunID: strings.Repeat("1", 32), HoldID: strings.Repeat("2", 32), SeedID: strings.Repeat("3", 32), SystemID: "234"}
}
