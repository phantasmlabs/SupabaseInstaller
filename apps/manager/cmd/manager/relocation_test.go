package main

import (
	"bytes"
	"strings"
	"testing"

	managerconfig "supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/store"
)

func TestVolumeBinding(t *testing.T) {
	path := t.TempDir() + "/manager.db"
	cfg := managerconfig.Config{DatabasePath: path, Mode: "cluster", MasterEncryptionKey: bytes.Repeat([]byte{1}, 32)}
	id := strings.Repeat("ac", 16)
	t.Setenv("MANAGER_VOLUME_ID", id)
	t.Setenv("MANAGER_FAILOVER", "")
	if checkVolume(cfg, true) == nil {
		t.Fatal("missing catalog")
	}
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if checkVolume(cfg, true) == nil {
		t.Fatal("uninitialized catalog")
	}
	if _, err = s.DB().Exec("INSERT INTO admins(id,username,password_hash,must_change_password,created_at,updated_at) VALUES ('one','operator','secret-hash',0,'now','now')"); err != nil {
		t.Fatal(err)
	}
	if err = sealVolume(cfg); err != nil {
		t.Fatal(err)
	}
	if checkVolume(cfg, false) != nil || sealVolume(cfg) == nil {
		t.Fatal("volume verification or reseal")
	}
	if _, err = store.Open(path); err == nil {
		t.Fatal("plain mode opened sealed catalog")
	}
	verified, err := store.OpenRelocatable(path)
	if err != nil {
		t.Fatal(err)
	}
	verified.Close()
	cfg.MasterEncryptionKey[0]++
	if checkVolume(cfg, false) == nil {
		t.Fatal("wrong key")
	}
	cfg.MasterEncryptionKey[0]--
	t.Setenv("MANAGER_VOLUME_ID", strings.Repeat("be", 16))
	if checkVolume(cfg, false) == nil {
		t.Fatal("wrong volume")
	}
	t.Setenv("MANAGER_VOLUME_ID", id)
	if _, err = s.DB().Exec("CREATE TABLE region_recovery_isolation(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if checkVolume(cfg, false) == nil {
		t.Fatal("isolated volume")
	}
}

func TestPairTargets(t *testing.T) {
	if _, err := relocationTargets("10.1.1.1,192.168.1.2"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", "10.0.0.1,10.0.0.1", "10.0.0.1,127.0.0.1", "10.0.0.1,8.8.8.8", "10.0.0.1,host"} {
		if _, err := relocationTargets(raw); err == nil {
			t.Fatal(raw)
		}
	}
}
