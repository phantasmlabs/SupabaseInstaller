//go:build integration

package hawitness

import (
	"context"
	"encoding/json/v2"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/hamanagement"
)

// Executed only by the isolated Linux fixture in test-ha-management-wire.sh.
// Both ends use their deployed TLS and wire code, including the executable
// boundary. Only the physical interlock and volume are simulated.
func TestManagementWire(t *testing.T) {
	if os.Getenv("HA_MANAGEMENT_WIRE_CHILD") != "1" {
		t.Skip("isolated fixture only")
	}
	dir, state, d, api := fixture(t)
	server := t.TempDir()
	if e := os.Chmod(server, 0700); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
		put(t, server, "management-"+name, api.Members[0].Etcd[name])
	}
	raw, e := json.Marshal(map[string]any{"address": d.Management.Address, "target": d.Target, "expiresAt": d.ExpiresAt, "clientSHA256": fingerprint(api.Probe["client.crt"])})
	if e != nil {
		t.Fatal(e)
	}
	put(t, server, "management.json", raw)
	if e = hamanagement.Check(server); e != nil {
		t.Fatal(e)
	}
	c, e := load(dir, state)
	if e != nil {
		t.Fatal(e)
	}
	fd, _, e := private(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer unix.Close(fd)
	cred, e := c.tls(fd, "management", false)
	if e != nil {
		t.Fatal(e)
	}
	m, e := newManagement(d.Management, cred)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- hamanagement.Serve(ctx, server) }()
	for {
		power, err := m.Inspect(ctx, d.Target)
		if err == nil {
			if !power.Off || !power.RestartBlocked || !power.VolumeFenced || power.Target != d.Target || power.HoldID != "hold1" {
				t.Fatal("invalid power reply")
			}
			break
		}
		select {
		case e := <-done:
			t.Fatal("server", e)
		case <-ctx.Done():
			t.Fatal(err)
		case <-time.After(40 * time.Millisecond):
		}
	}
	wal, e := m.ReadFinalWAL(ctx, d.Target, "hold1")
	if e != nil || wal.Target != d.Target || wal.Timeline != 2 || wal.LSN != 0x20000000000001 || wal.HoldID != "hold1" {
		t.Fatal("invalid WAL reply", e)
	}
	if _, e = m.ReadFinalWAL(ctx, d.Target, "wrong"); e == nil {
		t.Fatal("wrong lock accepted")
	}
	other := d.Target
	other.Previous.Lease++
	if _, e = m.Inspect(ctx, other); e == nil {
		t.Fatal("wrong lease accepted")
	}
	cancel()
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}
