package main

import (
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"supabase-manager/apps/manager/internal/secrets"
)

// Migration 066 introduced per-account TOTP envelopes. A social provider can
// use the correct key while a restored account belongs to another catalog.
func checkManagerFactors(db *sql.DB, box *secrets.Cipher) error {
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
		if enrolled && !validManagerFactor(box, id, active) || proposed && !validManagerFactor(box, id, pending) {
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
	OR g.kind!='compose' OR p.id IS NULL OR b.id IS NOT NULL
	)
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

func validManagerFactor(box *secrets.Cipher, id string, data []byte) bool {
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
