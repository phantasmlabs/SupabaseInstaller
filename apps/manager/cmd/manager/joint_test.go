package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
)

func TestJointFrames(t *testing.T) {
	dir := t.TempDir()
	key := bytes.Repeat([]byte{42}, 32)
	payload := bytes.Repeat([]byte("large"), chunk)
	run := func(action string, data, k []byte) ([]byte, error) {
		src := filepath.Join(dir, "input")
		if err := os.WriteFile(src, data, 0600); err != nil {
			t.Fatal(err)
		}
		var dst bytes.Buffer
		err := jointArchive([]string{action, src}, bytes.NewReader(k), &dst)
		return dst.Bytes(), err
	}
	sealed, err := run("joint-seal", payload, key)
	if err != nil || bytes.Contains(sealed, payload[:512]) {
		t.Fatal("seal")
	}
	got, err := run("joint-open", sealed, key)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatal("roundtrip")
	}
	for _, bad := range [][]byte{sealed[:len(sealed)-1], append(bytes.Clone(sealed), 0)} {
		if _, err := run("joint-open", bad, key); err == nil {
			t.Fatal("bad boundary")
		}
	}
	if _, err := run("joint-open", sealed, bytes.Repeat([]byte{43}, 32)); err == nil {
		t.Fatal("wrong key")
	}
	sealed[chunk+100] ^= 1
	if _, err := run("joint-open", sealed, key); err == nil {
		t.Fatal("tampered")
	}
}

// Called only from the disposable K3s drill with a fresh private directory.
func TestJointLabManager(t *testing.T) {
	dir := os.Getenv("SBI_JOINT_LAB")
	if dir == "" {
		t.Skip("requires disposable lab")
	}
	if filepath.Dir(dir) != "/tmp" && filepath.Dir(dir) != "/private/tmp" {
		t.Fatal("unexpected location")
	}
	path := filepath.Join(dir, "manager.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	master, err := os.ReadFile(filepath.Join(dir, "master"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	admin := authadmin.New(db, box, nil, nil)
	ctx := context.Background()
	if err = admin.BindK3sProject(ctx, filepath.Join(dir, "binding")); err != nil {
		t.Fatal(err)
	}
	id := admin.K3sID()
	env, err := box.Encrypt(id, "social:wechat", []byte("disposable-social-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SaveK3sSocialLogin(ctx, id, "social:wechat", env); err != nil {
		t.Fatal(err)
	}
}

func TestJointManagerFactors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.db")
	db, err := catalog(path, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	key := bytes.Repeat([]byte{7}, 32)
	box, err := secrets.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	project := "ha.k3s-" + strings.Repeat("a", 32)
	exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY);
 INSERT INTO schema_migrations VALUES(65);
 CREATE TABLE region_recovery_isolation(isolated INTEGER);
 INSERT INTO region_recovery_isolation VALUES(1);
 CREATE TABLE k3s_social_bindings(id TEXT PRIMARY KEY);
 CREATE TABLE k3s_social_login(project_id TEXT,provider TEXT,envelope_version INTEGER,nonce BLOB,ciphertext BLOB);
 CREATE TABLE admins(id TEXT PRIMARY KEY);
 INSERT INTO admins VALUES('admin');`)
	exec("INSERT INTO k3s_social_bindings VALUES(?)", project)
	check := func(valid bool) {
		t.Helper()
		if (jointManager(path, project, key) == nil) != valid {
			t.Fatalf("unexpected recovery result, want valid=%v", valid)
		}
	}
	check(true)
	exec("INSERT INTO schema_migrations VALUES(66)")
	check(false)
	exec(`ALTER TABLE admins ADD COLUMN role TEXT DEFAULT 'admin';
 ALTER TABLE admins ADD COLUMN mfa BLOB;
 ALTER TABLE admins ADD COLUMN pending_mfa BLOB;
 ALTER TABLE admins ADD COLUMN rescue BLOB;`)
	seal := func(id string) []byte {
		t.Helper()
		e, err := box.Encrypt(id, "manager-totp", bytes.Repeat([]byte("A"), 32))
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	exec("UPDATE admins SET pending_mfa=?", seal("admin"))
	check(true)
	exec("UPDATE admins SET pending_mfa=?", seal("another"))
	check(false)
	exec("UPDATE admins SET pending_mfa=NULL,mfa=?,rescue=zeroblob(32)", seal("admin"))
	check(true)
	if jointManager(path, project, bytes.Repeat([]byte{8}, 32)) == nil {
		t.Fatal("wrong master accepted without a social provider")
	}
	exec("UPDATE admins SET mfa=?", seal("another"))
	check(false)
	exec("UPDATE admins SET mfa=NULL")
	check(false)
}
