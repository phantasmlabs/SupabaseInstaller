package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/socialstate"
	"supabase-manager/apps/manager/internal/store"
)

func TestWorkerOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.db")
	first, err := acquireWorker(t.Context(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if other, err := acquireWorker(t.Context(), path, false); err == nil {
		other.Close()
		t.Fatal("second worker")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := acquireWorker(ctx, path, true); !errors.Is(err, context.Canceled) {
		t.Fatal("standby did not cancel")
	}
	first.Close()
	other, err := acquireWorker(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	other.Close()
}

func TestArchiveExcludesGrantsAndPreservesEncryptedProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manager.db")
	t.Setenv("MANAGER_DATABASE_PATH", path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, _ := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	e, _ := c.Encrypt("p", "social:wechat", []byte("private-app-secret"))
	_, err = s.DB().Exec(`INSERT INTO projects(id,name,slug,domain,site_url,status,health,supabase_version,preset,services_json,created_at,updated_at)
 VALUES('p','project','project','p.example.test','https://p.example.test','RUNNING','OK','1','test','{}','now','now');
 INSERT INTO social_login VALUES('p','social:wechat',?,?,?)`, e.Version, e.Nonce, e.Ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	live, err := socialstate.Open(filepath.Join(dir, "social-grants.db"), c)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	key, err := live.Issue(t.Context(), "scope", "one-time", time.Minute)
	if err != nil || key == "" {
		t.Fatal("issue", err)
	}
	bundle, target := filepath.Join(dir, "sealed"), filepath.Join(dir, "offline")
	recovery := func() *bytes.Buffer {
		return bytes.NewBufferString(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	}
	if err = controlPlane([]string{"backup-control-plane", bundle}, recovery()); err != nil {
		t.Fatal(err)
	}
	if v, err := live.Take(t.Context(), "scope", key); err != nil || v != "one-time" {
		t.Fatal("consume", err)
	}
	if err = controlPlane([]string{"restore-control-plane", bundle, target}, recovery()); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(target, "social-grants.db")
	if _, err = os.Stat(restored); !os.IsNotExist(err) {
		t.Fatal("grant ledger included in archive")
	}
	empty, err := socialstate.Open(restored, c)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if v, err := empty.Take(t.Context(), "scope", key); err != nil || v != "" {
		t.Fatal("replayed after restore")
	}
	db, err := catalog(filepath.Join(target, "manager.db"), "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var saved secrets.Envelope
	if err = db.QueryRow("SELECT envelope_version,nonce,ciphertext FROM social_login WHERE project_id='p'").Scan(&saved.Version, &saved.Nonce, &saved.Ciphertext); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Decrypt("p", "social:wechat", saved); err != nil || string(v) != "private-app-secret" {
		t.Fatal("provider lost")
	}
	wrong, _ := secrets.NewCipher(bytes.Repeat([]byte{2}, 32))
	if _, err = wrong.Decrypt("p", "social:wechat", saved); err == nil {
		t.Fatal("wrong master key")
	}
}

func TestRejectFutureManagerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.DB().Exec("INSERT INTO schema_migrations VALUES(999999,'future')")
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	if db, err := store.Open(path); err == nil {
		db.Close()
		t.Fatal("future schema admitted")
	}
}
