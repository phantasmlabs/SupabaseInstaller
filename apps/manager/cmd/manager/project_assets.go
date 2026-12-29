package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

const maxAssetBundle = 16 << 20

type projectAssets struct {
	Backup      contracts.DatabaseBackup `json:"backup"`
	Domain      string                   `json:"domain"`
	Secrets     map[string][]byte        `json:"secrets"`
	Certificate []byte                   `json:"certificate"`
	PrivateKey  []byte                   `json:"privateKey"`
	Ingress     []byte                   `json:"ingress"`
}

func (a projectAssets) valid(project, id string) bool {
	b := a.Backup
	if b.Validate(b.DatabaseBackupRequest) != nil || b.Scope != contracts.BackupScopeLocal || b.ProjectID != project || b.BackupID != id || len(a.Secrets) == 0 || a.Domain == "" {
		return false
	}
	keys, err := tls.X509KeyPair(a.Certificate, a.PrivateKey)
	if err != nil {
		return false
	}
	cert, err := x509.ParseCertificate(keys.Certificate[0])
	if err != nil || cert.VerifyHostname(a.Domain) != nil {
		return false
	}
	matched := false
	for _, line := range strings.Split(string(a.Ingress), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "server_name" {
			if len(fields) != 2 || fields[1] != a.Domain+";" {
				return false
			}
			matched = true
		}
	}
	return matched
}

// Read the manifest and all committed secrets from the same SQLite snapshot.
// Operation-scoped candidates, other projects and the master key never leave it.
func collectAssets(project, id, dir string) (projectAssets, error) {
	var a projectAssets
	master, err := base64.StdEncoding.Strict().DecodeString(os.Getenv("MASTER_ENCRYPTION_KEY"))
	defer clear(master)
	if err != nil {
		return a, errArchive
	}
	key, err := secrets.NewCipher(master)
	if err != nil {
		return a, errArchive
	}
	path := os.Getenv("MANAGER_DATABASE_PATH")
	if path == "" {
		path = "/var/lib/supabase-manager/manager.db"
	}
	if !filepath.IsAbs(path) {
		return a, errArchive
	}
	db, err := catalog(path, "ro")
	if err != nil {
		return a, errArchive
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return a, errArchive
	}
	defer tx.Rollback()
	var raw []byte
	var slug string
	var revision int64
	err = tx.QueryRow(`SELECT b.manifest_json,p.domain,p.slug,p.config_revision FROM projects p
 JOIN database_backups b ON b.project_id=p.id AND b.slug=p.slug AND b.revision=p.config_revision
 JOIN operations o ON o.id=b.operation_id AND o.project_id=p.id AND o.type='BACKUP' AND o.status='SUCCEEDED'
 WHERE p.id=? AND b.operation_id=? AND b.scope='local' AND p.config_revision=p.last_good_revision
 AND julianday(b.created_at) IS NOT NULL
 AND NOT EXISTS (SELECT 1 FROM project_secrets s WHERE s.project_id=p.id
                 AND (julianday(s.updated_at) IS NULL OR julianday(s.updated_at)>julianday(b.created_at)))
 AND NOT EXISTS (SELECT 1 FROM operations busy WHERE busy.project_id=p.id AND busy.status IN ('RUNNING','QUEUED','ROLLING_BACK'))`, project, id).Scan(&raw, &a.Domain, &slug, &revision)
	if err != nil || json.Unmarshal(raw, &a.Backup) != nil || a.Backup.Slug != slug || a.Backup.Revision != revision {
		return a, errArchive
	}
	rows, err := tx.Query("SELECT kind,envelope_version,nonce,ciphertext FROM project_secrets WHERE project_id=?", project)
	if err != nil {
		return a, errArchive
	}
	defer rows.Close()
	a.Secrets = map[string][]byte{}
	total := 0
	for rows.Next() {
		var kind string
		var env secrets.Envelope
		if rows.Scan(&kind, &env.Version, &env.Nonce, &env.Ciphertext) != nil || kind == "" {
			return a, errArchive
		}
		value, err := key.Decrypt(project, kind, env)
		total += len(value) + len(kind)
		if err != nil || total > 8<<20 {
			return a, errArchive
		}
		a.Secrets[kind] = value
	}
	if rows.Err() != nil {
		return a, errArchive
	}
	input, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return a, errArchive
	}
	defer unix.Close(input)
	var st unix.Stat_t
	if unix.Fstat(input, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		return a, errArchive
	}
	for name, target := range map[string]*[]byte{"cert.pem": &a.Certificate, "key.pem": &a.PrivateKey, "ingress.conf": &a.Ingress} {
		*target, err = haagentfs.ReadFile(input, name, 1<<20)
		if err != nil || len(*target) == 0 {
			return a, errArchive
		}
	}
	if !a.valid(project, id) {
		return a, errArchive
	}
	return a, nil
}

func projectAssetCommand(args []string, input io.Reader) error {
	if len(args) != 5 || !contracts.ValidBackupID(args[1]) || !contracts.ValidBackupID(args[2]) || !filepath.IsAbs(args[3]) || !filepath.IsAbs(args[4]) || filepath.Clean(args[3]) != args[3] || filepath.Clean(args[4]) != args[4] {
		return errArchive
	}
	raw, err := io.ReadAll(io.LimitReader(input, 128))
	defer clear(raw)
	key, e := base64.StdEncoding.Strict().DecodeString(string(bytes.TrimSpace(raw)))
	defer clear(key)
	master, _ := base64.StdEncoding.DecodeString(os.Getenv("MASTER_ENCRYPTION_KEY"))
	defer clear(master)
	if err != nil || e != nil || len(raw) >= 128 || len(key) != 32 || bytes.Equal(key, make([]byte, 32)) || bytes.Equal(key, master) {
		return errArchive
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return errArchive
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return errArchive
	}
	aad := []byte("sbi-project-assets-v1\x00" + args[1] + "\x00" + args[2])
	out, err := haagentfs.OpenRoot(filepath.Dir(args[4]))
	if err != nil {
		return errArchive
	}
	defer unix.Close(out)
	name := filepath.Base(args[4])
	switch args[0] {
	case "backup-project-assets":
		a, err := collectAssets(args[1], args[2], args[3])
		if err != nil {
			return errArchive
		}
		plain, err := json.Marshal(a)
		defer clear(plain)
		if err != nil || len(plain)+box.Overhead() > maxAssetBundle {
			return errArchive
		}
		return haagentfs.PublishFile(out, out, name, box.Seal(nil, nil, plain, aad))
	case "restore-project-assets":
		dir, err := haagentfs.OpenRoot(filepath.Dir(args[3]))
		if err != nil {
			return errArchive
		}
		defer unix.Close(dir)
		blob, err := haagentfs.ReadFile(dir, filepath.Base(args[3]), maxAssetBundle)
		if err != nil || len(blob) < box.Overhead() {
			return errArchive
		}
		plain, err := box.Open(nil, nil, blob, aad)
		defer clear(plain)
		var a projectAssets
		if err != nil || json.Unmarshal(plain, &a) != nil || !a.valid(args[1], args[2]) {
			return errArchive
		}
		return publishAssets(out, name, a)
	default:
		return errArchive
	}
}

func publishAssets(out int, name string, a projectAssets) error {
	manifest, err := json.Marshal(a.Backup)
	if err != nil {
		return errArchive
	}
	keys, err := json.Marshal(a.Secrets)
	defer clear(keys)
	if err != nil {
		return errArchive
	}
	tmp := ".project-assets-" + rand.Text()
	if unix.Mkdirat(out, tmp, 0700) != nil {
		return errArchive
	}
	stage, err := haagentfs.PrivateDir(out, tmp, false)
	if err != nil {
		return errArchive
	}
	defer unix.Close(stage)
	files := map[string][]byte{"cert.pem": a.Certificate, "key.pem": a.PrivateKey, "ingress.conf": a.Ingress, "project-secrets.json": keys, "backup.json": manifest}
	published := false
	defer func() {
		if !published {
			for n := range files {
				_ = unix.Unlinkat(stage, n, 0)
			}
			_ = unix.Unlinkat(out, tmp, unix.AT_REMOVEDIR)
		}
	}()
	for n, raw := range files {
		if haagentfs.WriteNew(stage, n, raw) != nil {
			return errArchive
		}
	}
	if unix.Fsync(stage) != nil || haagentfs.PublishExclusive(out, tmp, out, name) != nil {
		return errArchive
	}
	published = true
	return unix.Fsync(out)
}
