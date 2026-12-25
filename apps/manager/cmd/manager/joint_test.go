package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
