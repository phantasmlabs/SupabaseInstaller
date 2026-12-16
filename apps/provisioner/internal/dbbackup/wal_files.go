package dbbackup

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

const (
	segmentSize   = contracts.WALSegmentSize
	walHeaderSize = 40
	walHead       = "head.json"
	walActive     = "active.json"
	walBatch      = 16
)

var ErrWALGap = errors.New("WAL chain is incomplete or invalid")
var ErrWALInactive = errors.New("WAL archive is not active for this backup")

type walChain struct {
	contracts.WALArchiveStatus
	BaseSHA256 string `json:"baseSha256"`
	TipSHA256  string `json:"tipSha256"`
}

type walBinding struct {
	BackupID   string   `json:"backupId"`
	ProjectID  string   `json:"projectId"`
	BaseSHA256 string   `json:"baseSha256"`
	Slot       *walSlot `json:"slot,omitempty"`
}

func lsnValue(lsn string) (uint64, error) {
	hi, lo, ok := strings.Cut(lsn, "/")
	if !ok || len(hi) > 8 || len(lo) > 8 {
		return 0, errInvalid
	}
	a, err := strconv.ParseUint(hi, 16, 32)
	b, err2 := strconv.ParseUint(lo, 16, 32)
	if err != nil || err2 != nil {
		return 0, errInvalid
	}
	return a<<32 | b, nil
}
func formatLSN(n uint64) string { return fmt.Sprintf("%X/%X", n>>32, uint32(n)) }

// pg_basebackup -X fetch includes the file containing the last byte of
// the base backup. PostgreSQL switches segments at the end of the backup.
func firstSegment(b contracts.DatabaseBackup) uint64 {
	end, _ := lsnValue(b.EndLSN)
	return (end-1)/segmentSize + 1
}
func walName(timeline uint32, number uint64) string {
	return fmt.Sprintf("%08X%08X%08X", timeline, number>>8, number&255)
}
func (c walChain) name(b contracts.DatabaseBackup) string {
	return walName(b.Timeline, firstSegment(b)+c.Segments)
}

// The previous ciphertext digest authenticates file order and the whole
// prefix. Use a distinct AAD domain from the base archive.
func (c walChain) aad(b contracts.DatabaseBackup) string {
	return "wal-v1/" + b.BackupID + "/" + b.SHA256 + "/" + c.name(b) + "/" + c.TipSHA256
}

func checkedDir(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0700); err == nil {
			return syncDir(filepath.Dir(dir))
		} else if !errors.Is(err, os.ErrExist) {
			return ErrStorage
		}
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return ErrStorage
	}
	return nil
}

// Signed, domain-specific records. Write with a private same-directory
// temporary file and publish only after fsync. A reader sees one generation.
func (r *Repository) writeRecord(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return errInvalid
	}
	tag := r.keys.sign(append([]byte("wal-v1/"+name+"/"), data...))
	raw, err := json.Marshal(struct {
		Data json.RawMessage `json:"data"`
		Tag  []byte          `json:"tag"`
	}{data, tag})
	if err != nil {
		return errInvalid
	}
	f, err := os.CreateTemp(dir, ".partial-")
	if err != nil {
		return ErrStorage
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if errors.Join(err, f.Sync(), f.Close()) != nil || os.Rename(f.Name(), filepath.Join(dir, name)) != nil || syncDir(dir) != nil {
		return ErrStorage
	}
	return nil
}
func (r *Repository) readRecord(dir, name string, v any) error {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return errInvalid
	}
	raw, err := os.ReadFile(path)
	var obj struct {
		Data json.RawMessage `json:"data"`
		Tag  []byte          `json:"tag"`
	}
	if err != nil || json.Unmarshal(raw, &obj) != nil || !hmac.Equal(obj.Tag, r.keys.sign(append([]byte("wal-v1/"+name+"/"), obj.Data...))) || json.Unmarshal(obj.Data, v) != nil {
		return errInvalid
	}
	return nil
}

func (r *Repository) readChain(b contracts.DatabaseBackup) (walChain, error) {
	var c walChain
	dir := r.walDir(b)
	if err := checkedDir(dir, false); err != nil {
		return c, err
	}
	if err := r.readRecord(dir, walHead, &c); err != nil {
		return c, err
	}
	if c.Validate(b.ProjectID, b.Slug) != nil || c.BackupID != b.BackupID || c.Timeline != b.Timeline || c.BaseSHA256 != b.SHA256 ||
		c.StartLSN != formatLSN(firstSegment(b)*segmentSize) || !dockerID.MatchString(c.TipSHA256) || c.Segments == 0 && c.TipSHA256 != b.SHA256 {
		return c, ErrWALGap
	}
	return c, nil
}

func (r *Repository) walDir(b contracts.DatabaseBackup) string {
	return filepath.Join(r.root, b.BackupID, "wal")
}

// PG17, little-endian 64-bit builds with the default WAL block and segment
// sizes. Reject stale, recycled or foreign files before encrypting them.
func checkWALHeader(h []byte, b contracts.DatabaseBackup, segment uint64) error {
	sys, err := strconv.ParseUint(b.SystemID, 10, 64)
	u := binary.LittleEndian
	if len(h) != walHeaderSize || err != nil || sys == 0 || u.Uint16(h) != 0xD116 || u.Uint16(h[2:])&2 == 0 ||
		u.Uint32(h[4:]) != b.Timeline || u.Uint64(h[8:]) != segment*segmentSize || u.Uint64(h[24:]) != sys ||
		u.Uint32(h[32:]) != segmentSize || u.Uint32(h[36:]) != 8192 {
		return ErrWALGap
	}
	return nil
}

func copyWAL(src io.Reader, dst io.Writer, b contracts.DatabaseBackup, segment uint64) ([]byte, error) {
	header := make([]byte, walHeaderSize)
	if _, err := io.ReadFull(src, header); err != nil || checkWALHeader(header, b, segment) != nil {
		return nil, ErrWALGap
	}
	if _, err := dst.Write(header); err != nil {
		return nil, err
	}
	if _, err := io.CopyN(dst, src, segmentSize-walHeaderSize); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrWALGap
		}
		return nil, err
	}
	return header, nil
}

// The reader supplies a complete segment followed by the header reread
// from the same path. The primary may recycle the file during this copy.
func (r *Repository) storeWAL(src io.Reader, b contracts.DatabaseBackup, c walChain) (string, error) {
	dir := r.walDir(b)
	f, err := os.CreateTemp(dir, ".partial-")
	if err != nil {
		return "", ErrStorage
	}
	defer os.Remove(f.Name())
	hash := sha256.New()
	err = r.keys.writeArchive(io.MultiWriter(f, hash), c.aad(b), func(w io.Writer) error {
		header, err := copyWAL(src, w, b, firstSegment(b)+c.Segments)
		if err != nil {
			return err
		}
		var again [walHeaderSize]byte
		if _, err := io.ReadFull(src, again[:]); err != nil || !bytes.Equal(header, again[:]) {
			return ErrWALGap
		}
		return nil
	})
	if err != nil {
		f.Close()
		if errors.Is(err, ErrWALGap) {
			return "", err
		}
		return "", ErrStorage
	}
	if errors.Join(f.Sync(), f.Close()) != nil {
		return "", ErrStorage
	}
	path := filepath.Join(dir, c.name(b)+".enc")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", ErrWALGap
	}
	if err := os.Rename(f.Name(), path); err != nil || syncDir(dir) != nil {
		return "", ErrStorage
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (r *Repository) readWAL(b contracts.DatabaseBackup, c walChain, dst io.Writer) (string, error) {
	return r.readWALAt(r.walDir(b), b, c, dst)
}
func (r *Repository) readWALAt(dir string, b contracts.DatabaseBackup, c walChain, dst io.Writer) (string, error) {
	path := filepath.Join(dir, c.name(b)+".enc")
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 2*segmentSize {
		return "", ErrWALGap
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ErrWALGap
	}
	defer f.Close()
	hash := sha256.New()
	err = r.keys.readArchive(io.TeeReader(f, hash), c.aad(b), func(src io.Reader) error {
		if _, err := copyWAL(src, dst, b, firstSegment(b)+c.Segments); err != nil {
			return err
		}
		var extra [1]byte
		if n, err := src.Read(extra[:]); n != 0 || err != io.EOF {
			return ErrWALGap
		}
		return nil
	})
	if err != nil {
		return "", ErrWALGap
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
