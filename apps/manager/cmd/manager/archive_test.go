package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/apps/manager/internal/store"
)

func TestControlPlaneRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	live, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE local_fixture (k BLOB); INSERT INTO local_fixture VALUES(randomblob(2300000));
 INSERT INTO admins(id,username,password_hash,must_change_password,created_at,updated_at) VALUES ('one','operator','secret-hash',0,'now','now');
 INSERT INTO sessions(id_hash,admin_id,csrf_hash,last_seen_at,expires_at,created_at) VALUES(x'01','one',x'02','now','later','now')`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANAGER_DATABASE_PATH", path)
	key := func(b byte) *bytes.Buffer {
		return bytes.NewBufferString(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) + "\n")
	}
	bundle := filepath.Join(dir, "manager.bundle")
	if err = controlPlane([]string{"backup-control-plane", bundle}, key(8)); err != nil {
		t.Fatal(err)
	}
	if err = controlPlane([]string{"backup-control-plane", bundle}, key(8)); err == nil {
		t.Fatal("overwrite")
	}
	data, err := os.ReadFile(bundle)
	if err != nil || bytes.Contains(data, []byte("secret-hash")) || len(data) < 2*chunk {
		t.Fatal("unsafe snapshot", err)
	}
	t.Setenv("MANAGER_DATABASE_PATH", "")
	target := filepath.Join(dir, "offline")
	recover := func(b byte) error { return controlPlane([]string{"restore-control-plane", bundle, target}, key(b)) }
	if recover(9) == nil {
		t.Fatal("accepted wrong key")
	}
	for _, bad := range [][]byte{data[:len(data)-1], append(bytes.Clone(data), 1), bytes.Clone(data)} {
		bad[48] ^= 1
		if len(bad) != len(data) {
			bad[48] ^= 1
		}
		if err = os.WriteFile(bundle, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if recover(8) == nil {
			t.Fatal("accepted altered bundle")
		}
		if _, err = os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("partial recovery left behind")
		}
	}
	if err = os.WriteFile(bundle, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = recover(8); err != nil {
		t.Fatal(err)
	}
	if recover(8) == nil {
		t.Fatal("overwrote recovery")
	}
	inventory, err := os.ReadFile(filepath.Join(target, "inventory.json"))
	var report map[string]any
	if err != nil || json.Unmarshal(inventory, &report) != nil || report["isolated"] != true {
		t.Fatal("inventory", err)
	}
	restored := filepath.Join(target, "manager.db")
	if s, err := store.Open(restored); err == nil {
		s.Close()
		t.Fatal("started isolated store")
	}
	offline, err := catalog(restored, "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer offline.Close()
	for d, want := range map[*sql.DB]int{db: 1, offline: 0} {
		var count int
		if err = d.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != want {
			t.Fatal(count, err)
		}
	}
}
