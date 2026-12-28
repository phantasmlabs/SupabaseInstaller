package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"supabase-manager/apps/manager/internal/secrets"
	"testing"
)

func TestManagerFactors(t *testing.T) {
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
	exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY);
 INSERT INTO schema_migrations VALUES(65);
 CREATE TABLE admins(id TEXT PRIMARY KEY);
 INSERT INTO admins VALUES('admin');`)
	check := func(valid bool) {
		t.Helper()
		if (checkManagerFactors(db, box) == nil) != valid {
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
	wrong, err := secrets.NewCipher(bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if checkManagerFactors(db, wrong) == nil {
		t.Fatal("wrong master accepted without a social provider")
	}
	exec("UPDATE admins SET mfa=?", seal("another"))
	check(false)
	exec("UPDATE admins SET mfa=NULL")
	check(false)
}
