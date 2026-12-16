// Package dbbackup handles encrypted, database-only recovery artifacts.
// It has no dependencies on Manager, the project encryption key or SQLite.
package dbbackup

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"supabase-manager/internal/contracts"
)

const frameSize = 1 << 20

var errInvalid = contracts.ErrBackupInvalid

type keys struct {
	archive []byte
	mac     []byte
}

func readKeys(file string) (keys, error) {
	if !filepath.IsAbs(file) {
		return keys{}, errInvalid
	}
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || (st.Mode().Perm() != 0600 && st.Mode().Perm() != 0400) || st.Size() > 65 {
		return keys{}, errInvalid
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return keys{}, errInvalid
	}
	key, err := hex.DecodeString(string(bytes.TrimSuffix(data, []byte("\n"))))
	if err != nil || len(key) != 32 || bytes.Equal(key, make([]byte, 32)) {
		return keys{}, errInvalid
	}
	derive := func(role string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(contracts.DatabaseBackupFormat + "/" + role))
		return h.Sum(nil)
	}
	return keys{archive: derive("archive"), mac: derive("manifest")}, nil
}

// Give every archive its own key and nonce budget, including after a failed
// attempt with the same operation ID. The salt is part of the signed digest.
func (k keys) stream(salt []byte) (cipher.AEAD, error) {
	h := hmac.New(sha256.New, k.archive)
	h.Write(salt)
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (k keys) sign(data []byte) []byte {
	h := hmac.New(sha256.New, k.mac)
	h.Write(data)
	return h.Sum(nil)
}

// Each frame authenticates its position and backup ID. An authenticated
// empty frame terminates the archive, including when a gzip stream ends
// exactly at a frame boundary.
type frameWriter struct {
	dst   io.Writer
	aead  cipher.AEAD
	aad   []byte
	index uint64
}

func aad(id string) []byte { return append(make([]byte, 8), id...) }

func (f *frameWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), frameSize)
		if err := f.frame(p[:n]); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (f *frameWriter) frame(p []byte) error {
	// Do not exhaust the per-key nonce budget even on a malformed input.
	if f.index >= 1<<32 {
		return errInvalid
	}
	binary.BigEndian.PutUint64(f.aad, f.index)
	f.index++
	encrypted := f.aead.Seal(nil, nil, p, f.aad)
	if err := binary.Write(f.dst, binary.BigEndian, uint32(len(encrypted))); err != nil {
		return err
	}
	_, err := f.dst.Write(encrypted)
	return err
}

func (k keys) writeArchive(dst io.Writer, id string, emit func(io.Writer) error) error {
	var salt [32]byte
	rand.Read(salt[:])
	key, err := k.stream(salt[:])
	if err != nil {
		return err
	}
	if _, err := dst.Write(salt[:]); err != nil {
		return err
	}
	frames := &frameWriter{dst: dst, aead: key, aad: aad(id)}
	buf := bufio.NewWriterSize(frames, frameSize)
	compressed, err := gzip.NewWriterLevel(buf, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if err = emit(compressed); err != nil {
		return err
	}
	if err = compressed.Close(); err != nil {
		return err
	}
	if err = buf.Flush(); err != nil {
		return err
	}
	return frames.frame(nil)
}

type frameReader struct {
	src   io.Reader
	aead  cipher.AEAD
	aad   []byte
	index uint64
	data  []byte
	done  bool
}

func (r *frameReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	if len(r.data) == 0 {
		var size uint32
		if err := binary.Read(r.src, binary.BigEndian, &size); err != nil || size > frameSize+uint32(r.aead.Overhead()) || size < uint32(r.aead.Overhead()) {
			return 0, errInvalid
		}
		ciphertext := make([]byte, size)
		if _, err := io.ReadFull(r.src, ciphertext); err != nil {
			return 0, errInvalid
		}
		binary.BigEndian.PutUint64(r.aad, r.index)
		r.index++
		plaintext, err := r.aead.Open(ciphertext[:0], nil, ciphertext, r.aad)
		if err != nil {
			return 0, errInvalid
		}
		if len(plaintext) == 0 {
			var extra [1]byte
			if n, err := r.src.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
				return 0, errInvalid
			}
			r.done = true
			return 0, io.EOF
		}
		r.data = plaintext
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// Authenticate the entire ciphertext before passing any of the backup
// to a verifier or an isolated server. Recheck each frame while streaming.
func (k keys) withArchive(file *os.File, b contracts.DatabaseBackup, consume func(io.Reader) error) error {
	return k.withSealedFile(file, b.Bytes, b.SHA256, b.BackupID, consume)
}
func (k keys) withSealedFile(file *os.File, size int64, digest, id string, consume func(io.Reader) error) error {
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, size+1))
	if err != nil || n != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errInvalid
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return k.readArchive(file, id, consume)
}

func (k keys) readArchive(src io.Reader, id string, consume func(io.Reader) error) error {
	var salt [32]byte
	if _, err := io.ReadFull(src, salt[:]); err != nil {
		return errInvalid
	}
	key, err := k.stream(salt[:])
	if err != nil {
		return err
	}
	frames := &frameReader{src: src, aead: key, aad: aad(id)}
	unzipped, err := gzip.NewReader(frames)
	if err != nil {
		return errInvalid
	}
	defer unzipped.Close()
	if err = consume(unzipped); err != nil {
		return err
	}
	if _, err = io.Copy(io.Discard, unzipped); err != nil || !frames.done {
		return errInvalid
	}
	return nil
}
