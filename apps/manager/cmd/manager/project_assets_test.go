package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestProjectAssetsBoundAndIsolated(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dbpath := filepath.Join(root, "manager.db")
	db, err := store.Open(dbpath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cfg contracts.ProjectConfiguration
	cfg.General.Domain = "bee.example.com"
	if err := db.CreateProject(t.Context(), contracts.Project{ID: "p", Slug: "bee", Name: "Bee"}, cfg); err != nil {
		t.Fatal(err)
	}
	master := bytes.Repeat([]byte{1}, 32)
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(master))
	t.Setenv("MANAGER_DATABASE_PATH", dbpath)
	key, _ := secrets.NewCipher(master)
	e, err := key.Encrypt("p", "not_deployed", []byte("undistributed password"))
	if err != nil || db.PutSecret(t.Context(), "p", "not_deployed", e) != nil {
		t.Fatal("secret fixture")
	}
	digest := strings.Repeat("3", 64)
	b := contracts.DatabaseBackup{DatabaseBackupRequest: contracts.DatabaseBackupRequest{ProjectID: "p", Slug: "bee", BackupID: "point", Revision: 1, Scope: "local"}, Format: contracts.DatabaseBackupFormat, CreatedAt: time.Now().UTC(), PostgresVersion: 170006, ImageID: "sha256:" + digest, TemplateSHA256: digest, SystemID: "123", Timeline: 1, StartLSN: "0/100", EndLSN: "0/200", Bytes: 42, SHA256: digest, Assets: contracts.LocalBackupAssets{SHA256: digest, Bytes: 51, Files: 2}}
	raw, _ := json.Marshal(b)
	sql, err := catalog(dbpath, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer sql.Close()
	if _, err := sql.Exec(`INSERT INTO operations(id,project_id,type,status,progress,created_at)VALUES('point','p','BACKUP','SUCCEEDED',100,'now')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sql.Exec(`INSERT INTO database_backups(operation_id,project_id,slug,revision,scope,manifest_json,created_at)VALUES('point','p','bee',1,'local',?,'2038-01-01T00:00:00Z')`, string(raw)); err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"bee.example.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, private)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"cert.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "key.pem": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}), "ingress.conf": []byte("server_name bee.example.com;\n")} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	recovery := func(value byte) *strings.Reader {
		return strings.NewReader(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{value}, 32)))
	}
	bundle := filepath.Join(root, "assets.enc")
	save := []string{"backup-project-assets", "p", "point", root, bundle}
	if projectAssetCommand(save, recovery(1)) == nil {
		t.Fatal("reused master key")
	}
	if err := projectAssetCommand(save, recovery(2)); err != nil {
		t.Fatal(err)
	}
	if projectAssetCommand(save, recovery(2)) == nil {
		t.Fatal("replaced bundle")
	}
	data, err := os.ReadFile(bundle)
	if err != nil || bytes.Contains(data, []byte("bee.example.com")) || bytes.Contains(data, keyBytes) {
		t.Fatal("leak")
	}
	t.Setenv("MASTER_ENCRYPTION_KEY", "")
	t.Setenv("MANAGER_DATABASE_PATH", filepath.Join(root, "absent.db"))
	target := filepath.Join(root, "isolated")
	restore := []string{"restore-project-assets", "p", "point", bundle, target}
	if projectAssetCommand(restore, recovery(3)) == nil {
		t.Fatal("wrong key")
	}
	restore[2] = "other"
	if projectAssetCommand(restore, recovery(2)) == nil {
		t.Fatal("wrong point")
	}
	restore[2] = "point"
	if err := projectAssetCommand(restore, recovery(2)); err != nil {
		t.Fatal(err)
	}
	if projectAssetCommand(restore, recovery(2)) == nil {
		t.Fatal("replaced recovery")
	}
	var values map[string][]byte
	raw, err = os.ReadFile(filepath.Join(target, "project-secrets.json"))
	if err != nil || json.Unmarshal(raw, &values) != nil || string(values["not_deployed"]) != "undistributed password" {
		t.Fatal("lost project secret")
	}
}
