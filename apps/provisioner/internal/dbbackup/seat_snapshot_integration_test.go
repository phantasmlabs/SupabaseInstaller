//go:build integration

package dbbackup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

// Run as postgres in a disposable Linux PG17 container with the Provisioner
// pg_controldata path. Only the seat lock and etcd payload are fixtures.
func TestStoppedSeatPG17(t *testing.T) {
	if os.Getenv("SBI_TEST_SEAT_PG17") != "1" {
		t.Skip("requires disposable PG17 container")
	}
	root := t.TempDir()
	data, config, work := filepath.Join(root, "pg"), filepath.Join(root, "conf"), filepath.Join(root, "work")
	fixtureWrite(t, filepath.Join(work, "etcd/member/snap/db"), "fixture")
	fixtureWrite(t, filepath.Join(config, "pgsodium_root.key"), strings.Repeat("c", 64))
	fixtureWrite(t, filepath.Join(config, ".ha-jwt-v1"), strings.Repeat("a", 64))
	if out, err := exec.Command("initdb", "--no-locale", "-D", data).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	ctl, err := exec.Command("pg_controldata", data).Output()
	if err != nil {
		t.Fatal(err)
	}
	q := seatFixtureRequest(t)
	q.SystemID = ""
	for _, line := range strings.Split(string(ctl), "\n") {
		if value, ok := strings.CutPrefix(line, "Database system identifier:"); ok {
			q.SystemID = strings.TrimSpace(value)
		}
	}
	if !q.Valid() {
		t.Fatal("missing PG17 system identity")
	}
	read := func(_ context.Context, _ contracts.HAPurgeRequest, fn func(string, string, string) error) error {
		return fn(work, data, config)
	}
	_, _, key, _ := repositoryFixture(t)
	archive, dest := filepath.Join(root, "seat.enc"), filepath.Join(root, "isolated")
	wrong := q
	wrong.SystemID = "234"
	if _, err := backupSeat(t.Context(), read, wrong, key, archive, checkStoppedData); err == nil {
		t.Fatal("foreign database accepted")
	}
	receipt, err := backupSeat(t.Context(), read, q, key, archive, checkStoppedData)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreSeat(t.Context(), wrong, key, archive, receipt.SHA256, dest); err == nil {
		t.Fatal("restored a different system")
	}
	if _, err := RestoreSeat(t.Context(), q, key, archive, receipt.SHA256, dest); err != nil {
		t.Fatal(err)
	}
	marker, err := os.ReadFile(filepath.Join(dest, "config", ".ha-jwt-v1"))
	if err != nil || string(marker) != strings.Repeat("a", 64) {
		t.Fatal("lost signing receipt")
	}
}
