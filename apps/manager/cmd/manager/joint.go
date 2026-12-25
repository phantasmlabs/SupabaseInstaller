package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"regexp"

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
	return rows.Err()
}
