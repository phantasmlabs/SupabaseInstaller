package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
)

const magic = "SBI-MANAGER-V1\n"
const chunk = 1 << 20

var errArchive = errors.New("invalid or incomplete control-plane archive")

func controlPlane(args []string, input io.Reader) error {
	if len(args) == 0 || !(args[0] == "backup-control-plane" && len(args) == 2 || args[0] == "restore-control-plane" && len(args) == 3) {
		return errors.New("usage: manager backup-control-plane NEW_FILE or manager restore-control-plane FILE NEW_DIRECTORY, with a separate base64 key on stdin")
	}
	raw, err := io.ReadAll(io.LimitReader(input, 128))
	defer clear(raw)
	key, e := base64.StdEncoding.Strict().DecodeString(string(bytes.TrimSpace(raw)))
	defer clear(key)
	if err != nil || len(raw) >= 128 || e != nil || len(key) != 32 || bytes.Equal(key, make([]byte, 32)) || base64.StdEncoding.EncodeToString(key) == os.Getenv("MASTER_ENCRYPTION_KEY") {
		return errors.New("provide a separate random 32-byte recovery key as base64")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	if args[0] == "restore-control-plane" {
		return restoreControl(box, args[1], args[2])
	}
	source := os.Getenv("MANAGER_DATABASE_PATH")
	if source == "" {
		source = "/var/lib/supabase-manager/manager.db"
	}
	return backupControl(box, source, args[1])
}

// Authenticate the stream identity, frame position and size, including the
// final empty frame. Truncation, reordered frames and splicing fail closed.
func transfer(box cipher.AEAD, dst io.Writer, src io.Reader, seal bool) error {
	header := make([]byte, len(magic)+16+8+4)
	prefix := header[:len(magic)+16]
	if seal {
		copy(prefix, magic)
		rand.Read(prefix[len(magic):])
		if _, err := dst.Write(prefix); err != nil {
			return err
		}
	} else if _, err := io.ReadFull(src, prefix); err != nil || string(prefix[:len(magic)]) != magic {
		return errArchive
	}
	size := header[len(header)-4:]
	buf := make([]byte, chunk+box.Overhead())
	defer clear(buf)
	for index := uint64(0); ; index++ {
		binary.BigEndian.PutUint64(header[len(prefix):], index)
		var data []byte
		if seal {
			n, err := io.ReadFull(src, buf[:chunk])
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return err
			}
			binary.BigEndian.PutUint32(size, uint32(n))
			if _, err = dst.Write(size); err != nil {
				return err
			}
			data = box.Seal(nil, nil, buf[:n], header)
		} else {
			if _, err := io.ReadFull(src, size); err != nil {
				return errArchive
			}
			n := binary.BigEndian.Uint32(size)
			if n > chunk {
				return errArchive
			}
			frame := buf[:int(n)+box.Overhead()]
			if _, err := io.ReadFull(src, frame); err != nil {
				return errArchive
			}
			var err error
			data, err = box.Open(nil, nil, frame, header)
			if err != nil {
				return errArchive
			}
		}
		_, err := dst.Write(data)
		clear(data)
		if err != nil {
			return err
		}
		if binary.BigEndian.Uint32(size) == 0 {
			if !seal {
				if _, err := io.ReadFull(src, buf[:1]); err != io.EOF {
					return errArchive
				}
			}
			return nil
		}
	}
}

func catalog(path, mode string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func inspectCatalog(db *sql.DB) (map[string]any, error) {
	var status string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&status); err != nil || status != "ok" {
		return nil, errArchive
	}
	result := map[string]any{}
	for field, q := range map[string]string{
		"schemaVersion":        "SELECT MAX(version) FROM schema_migrations",
		"projects":             "SELECT count(*) FROM projects",
		"clusters":             "SELECT count(*) FROM ha_servers WHERE state='prepared'",
		"nodes":                "SELECT count(*) FROM managed_nodes WHERE state='active'",
		"unfinishedOperations": "SELECT count(*) FROM operations WHERE status IN ('QUEUED','RUNNING','ROLLING_BACK')",
	} {
		var count int
		if err := db.QueryRow(q).Scan(&count); err != nil {
			return nil, errArchive
		}
		result[field] = count
	}
	return result, nil
}

func backupControl(box cipher.AEAD, source, target string) error {
	if !filepath.IsAbs(source) || !filepath.IsAbs(target) {
		return os.ErrInvalid
	}
	dir, err := os.MkdirTemp("", ".manager-snapshot-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	db, err := catalog(source, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	snap := filepath.Join(dir, "manager.db")
	if _, err = db.Exec("VACUUM INTO ?", snap); err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	copyDB, err := catalog(snap, "ro")
	if err != nil {
		return err
	}
	_, err = inspectCatalog(copyDB)
	copyDB.Close()
	if err != nil {
		return err
	}
	f, err := os.Open(snap)
	if err != nil {
		return err
	}
	defer f.Close()
	out, err := os.CreateTemp(filepath.Dir(target), ".manager-bundle-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	err = transfer(box, out, f, true)
	if err == nil {
		err = out.Sync()
	}
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Link(tmp, target)
}

func restoreControl(box cipher.AEAD, source, target string) (err error) {
	if !filepath.IsAbs(source) || !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return os.ErrInvalid
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	if err = os.Mkdir(target, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(target)
		}
	}()
	// Never expose a runnable database under its final name, even if the
	// restore process is interrupted before all frames have authenticated.
	path := filepath.Join(target, ".incoming")
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = transfer(box, out, in, false)
	if err == nil {
		err = out.Sync()
	}
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	db, err := catalog(path, "rw")
	if err != nil {
		return err
	}
	defer db.Close()
	report, err := inspectCatalog(db)
	if err != nil {
		return err
	}
	if _, err = db.Exec(`PRAGMA journal_mode=DELETE;
 BEGIN;
 CREATE TABLE region_recovery_isolation (isolated INTEGER PRIMARY KEY CHECK(isolated=1));
 INSERT INTO region_recovery_isolation VALUES(1);
 DELETE FROM sessions;
 UPDATE managed_nodes SET state='revoked',invitation_digest=NULL,expires_at_ns=NULL WHERE state='pending';
 COMMIT;`); err != nil {
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	if err = os.Rename(path, filepath.Join(target, "manager.db")); err != nil {
		return err
	}
	report["isolated"] = true
	content, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(target, "inventory.json"), content, 0600)
}
