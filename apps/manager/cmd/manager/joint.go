package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"supabase-manager/apps/manager/internal/config"
	"supabase-manager/apps/manager/internal/secrets"
)

// Local operator only. The caller owns private staging and publishes the result
// only after exit status zero (including authentication of the terminal frame).
func jointArchive(args []string, in io.Reader, out io.Writer) error {
	if len(args) < 2 || !filepath.IsAbs(args[1]) || filepath.Clean(args[1]) != args[1] {
		return errArchive
	}
	key, err := io.ReadAll(io.LimitReader(in, 33))
	defer clear(key)
	if err != nil || len(key) != 32 || string(key) == string(make([]byte, 32)) {
		return errArchive
	}
	if args[0] == "joint-check-manager" && len(args) == 3 {
		return jointManager(args[1], args[2], key)
	}
	if len(args) != 2 || (args[0] != "joint-seal" && args[0] != "joint-open") {
		return errArchive
	}
	derived, err := hkdf.Key(sha256.New, key, nil, "sbi/v3/joint-archive/v1", 32)
	if err != nil {
		return errArchive
	}
	defer clear(derived)
	block, err := aes.NewCipher(derived)
	if err != nil {
		return errArchive
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return errArchive
	}
	f, err := os.Open(args[1])
	if err != nil {
		return errArchive
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return errArchive
	}
	return transfer(box, out, f, args[0] == "joint-seal")
}

// Only inspect an isolated Manager restore. Never create a binding or replace
// an envelope to make it agree with the supplied master key.
func jointManager(path, project string, key []byte) error {
	if !regexp.MustCompile(`^ha\.k3s-[a-f0-9]{32}$`).MatchString(project) {
		return errArchive
	}
	db, err := catalog(path, "ro")
	if err != nil {
		return errArchive
	}
	defer db.Close()
	var id string
	if db.QueryRow(`SELECT id FROM k3s_social_bindings,region_recovery_isolation WHERE isolated=1 AND id=?`, project).Scan(&id) != nil {
		return errArchive
	}
	staged, err := stagePresent(db)
	if err != nil || staged && !verifyStage(db, config.Config{Mode: "cluster", MasterEncryptionKey: key}) {
		return errArchive
	}
	box, err := secrets.NewCipher(key)
	if err != nil {
		return errArchive
	}
	rows, err := db.Query(`SELECT provider,envelope_version,nonce,ciphertext FROM k3s_social_login WHERE project_id=?`, id)
	if err != nil {
		return errArchive
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var e secrets.Envelope
		if rows.Scan(&kind, &e.Version, &e.Nonce, &e.Ciphertext) != nil {
			return errArchive
		}
		plain, err := box.Decrypt(id, kind, e)
		clear(plain)
		if err != nil {
			return errArchive
		}
	}
	if rows.Err() != nil || rows.Close() != nil {
		return errArchive
	}
	return checkJointFactors(db, box)
}

// Migration 066 introduced per-account TOTP envelopes. A social provider can
// use the correct key while a restored account belongs to another catalog.
func checkJointFactors(db *sql.DB, box *secrets.Cipher) error {
	var version, columns int
	if db.QueryRow("SELECT max(version) FROM schema_migrations").Scan(&version) != nil ||
		db.QueryRow("SELECT count(*) FROM pragma_table_info('admins') WHERE name IN ('mfa','pending_mfa','role','rescue')").Scan(&columns) != nil {
		return errArchive
	}
	if version < 66 && columns == 0 {
		return nil
	}
	if version < 66 || columns != 4 {
		return errArchive
	}
	if version >= 68 && checkProjectAccess(db, box) != nil {
		return errArchive
	}
	rows, err := db.Query("SELECT id,role,mfa,pending_mfa,rescue,mfa IS NOT NULL,pending_mfa IS NOT NULL,rescue IS NOT NULL FROM admins")
	if err != nil {
		return errArchive
	}
	defer rows.Close()
	for rows.Next() {
		var id, role string
		var active, pending, rescue []byte
		var enrolled, proposed, backup bool
		if rows.Scan(&id, &role, &active, &pending, &rescue, &enrolled, &proposed, &backup) != nil || id == "" ||
			(role != "admin" && role != "auditor" && role != "viewer" && role != "disabled") ||
			backup && (!enrolled || len(rescue) != 32) {
			return errArchive
		}
		if enrolled && !validJointFactor(box, id, active) || proposed && !validJointFactor(box, id, pending) {
			return errArchive
		}
	}
	return rows.Err()
}

// No grant may outlive its project, cross project kinds or exceed the
// directory role. Encrypted notification targets are part of the same backup.
func checkProjectAccess(db *sql.DB, box *secrets.Cipher) error {
	var conflict bool
	if db.QueryRow(`SELECT EXISTS(
	SELECT 1 FROM manager_project_access g LEFT JOIN admins a ON a.id=g.admin_id
	LEFT JOIN projects p ON p.id=g.project LEFT JOIN k3s_social_bindings b ON b.id=g.project
	WHERE a.id IS NULL OR a.role NOT IN ('viewer','auditor') OR g.role='auditor' AND a.role!='auditor'
	OR g.kind='cluster' AND (b.id IS NULL OR length(b.fingerprint)!=32 OR p.id IS NOT NULL)
	OR g.kind='compose' AND (p.id IS NULL OR b.id IS NOT NULL))
	OR EXISTS(SELECT 1 FROM pragma_foreign_key_check)`).Scan(&conflict) != nil || conflict {
		return errArchive
	}
	rows, err := db.Query("SELECT project,revision,envelope_version,nonce,ciphertext FROM cluster_alert_delivery WHERE enabled=1")
	if err != nil {
		return errArchive
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var revision int64
		var envelope secrets.Envelope
		if rows.Scan(&id, &revision, &envelope.Version, &envelope.Nonce, &envelope.Ciphertext) != nil {
			return errArchive
		}
		if _, err := box.OpenDelivery(id, revision, envelope); err != nil {
			return errArchive
		}
	}
	return rows.Err()
}

func validJointFactor(box *secrets.Cipher, id string, data []byte) bool {
	var envelope secrets.Envelope
	if json.Unmarshal(data, &envelope) != nil {
		return false
	}
	plain, err := box.Decrypt(id, "manager-totp", envelope)
	defer clear(plain)
	if err != nil || len(plain) != 32 {
		return false
	}
	var seed [20]byte
	defer clear(seed[:])
	n, err := base32.StdEncoding.WithPadding(base32.NoPadding).Decode(seed[:], plain)
	return err == nil && n == len(seed)
}
