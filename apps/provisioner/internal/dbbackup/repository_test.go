package dbbackup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

type testEngine struct {
	jwt                             string
	data                            []byte
	captures, verifications, drills int
	captureError, verifyError       error
	beforeCapture                   func()
}

func (e *testEngine) Capture(_ context.Context, _ string, b *contracts.DatabaseBackup, w io.Writer) error {
	e.captures++
	if e.beforeCapture != nil {
		e.beforeCapture()
	}
	b.PostgresVersion = 170006
	b.SystemID = "8652944"
	b.Timeline = 3
	b.StartLSN = "0/2000028"
	b.EndLSN = "0/2000120"
	b.ImageID = "sha256:" + strings.Repeat("1", 64)
	if _, err := w.Write(e.data); err != nil {
		return err
	}
	return e.captureError
}
func (e *testEngine) Verify(_ context.Context, _ contracts.DatabaseBackup, src io.Reader, drill bool) error {
	e.verifications++
	if drill {
		e.drills++
	}
	got, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	if !bytes.Equal(e.data, got) {
		return errInvalid
	}
	return e.verifyError
}

func repositoryFixture(t *testing.T) (*Repository, *testEngine, string, contracts.DatabaseBackupRequest) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "backup.key")
	if err := os.WriteFile(key, []byte(strings.Repeat("12", 32)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	engine := &testEngine{data: []byte("sample-database-contents")}
	r, err := Open(root, key, engine)
	if err != nil {
		t.Fatal(err)
	}
	return r, engine, key, contracts.DatabaseBackupRequest{BackupID: "op-id", ProjectID: "project-id", Slug: "bee", Revision: 2}
}

func TestBackupRepositoryReplayAndRecovery(t *testing.T) {
	r, engine, key, req := repositoryFixture(t)
	ctx := t.Context()
	if _, err := r.Create(ctx, req, "", "", true); !errors.Is(err, ErrStorage) || engine.captures != 0 {
		t.Fatalf("missing recovery recaptured: %v", err)
	}
	another, err := Open(r.root, key, engine)
	if err != nil {
		t.Fatal(err)
	}
	engine.beforeCapture = func() {
		if _, err := another.Create(ctx, req, "", "", false); !errors.Is(err, ErrBusy) {
			t.Fatalf("competing writer got %v", err)
		}
	}
	engine.data = make([]byte, 2*frameSize+67)
	rand.Read(engine.data)
	b, err := r.Create(ctx, req, "project", strings.Repeat("a", 64), false)
	if err != nil || b.Bytes < 2*frameSize || b.Validate(req) != nil {
		t.Fatalf("create %v, size %d", err, b.Bytes)
	}
	for _, checkOnly := range []bool{false, true} {
		replay, err := another.Create(ctx, req, "", "", checkOnly)
		if err != nil || b != replay {
			t.Fatalf("replay mismatch %v", err)
		}
	}
	if _, err := another.Verify(ctx, req.BackupID, true); err != nil {
		t.Fatal(err)
	}
	req.Revision++
	if _, err := another.Create(ctx, req, "", "", false); !errors.Is(err, ErrVerification) {
		t.Fatal("accepted stale evidence")
	}
	if engine.captures != 1 || engine.verifications != 4 || engine.drills != 1 {
		t.Fatalf("captures=%d verifications=%d drills=%d", engine.captures, engine.verifications, engine.drills)
	}
	for _, name := range []string{artifact, manifest} {
		st, err := os.Stat(filepath.Join(r.root, b.BackupID, name))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatalf("unsafe file %s", name)
		}
	}
}

func TestBackupRepositoryFailsClosed(t *testing.T) {
	for _, stage := range []string{"capture", "verify", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			r, e, _, req := repositoryFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch stage {
			case "capture":
				e.captureError = ErrReplication
			case "verify":
				e.verifyError = errInvalid
			case "cancel":
				e.beforeCapture = cancel
			}
			b, err := r.Create(ctx, req, "", strings.Repeat("a", 64), false)
			if err == nil || b.BackupID != "" {
				t.Fatal("published a partial backup")
			}
			list, err := os.ReadDir(r.root)
			if err != nil || len(list) != 1 || list[0].Name() != keyProof {
				t.Fatalf("partial artifacts: %v", list)
			}
		})
	}
}

func TestBackupRepositoryRejectsMixedKeys(t *testing.T) {
	r, e, key, req := repositoryFixture(t)
	if err := os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	// This writer starts before the first capture binds the repository.
	other, err := Open(r.root, key, e)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Create(t.Context(), req, "", strings.Repeat("1", 64), false); err != nil {
		t.Fatal(err)
	}
	req.BackupID = "different"
	if _, err = other.Create(t.Context(), req, "", strings.Repeat("1", 64), false); !errors.Is(err, ErrStorage) || e.captures != 1 {
		t.Fatal("mixed two repository keys")
	}
	if _, err = Open(r.root, key, e); !errors.Is(err, ErrStorage) {
		t.Fatal("accepted wrong repository key on startup")
	}
	if err = os.Remove(filepath.Join(r.root, keyProof)); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Create(t.Context(), req, "", strings.Repeat("1", 64), false); !errors.Is(err, ErrStorage) || e.captures != 1 {
		t.Fatal("unbound nonempty repository was writable")
	}
}

func TestBackupRejectsTamperingAndUnsafeKey(t *testing.T) {
	for _, scenario := range []string{"ciphertext", "truncated", "manifest", "wrong-key", "traversal", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			r, e, key, req := repositoryFixture(t)
			ctx := t.Context()
			b, err := r.Create(ctx, req, "", strings.Repeat("a", 64), false)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(r.root, b.BackupID, artifact)
			data, err := os.ReadFile(file)
			if err != nil || bytes.Contains(data, e.data) {
				t.Fatal("expected ciphertext")
			}
			switch scenario {
			case "ciphertext":
				data[len(data)/2] ^= 1
				err = os.WriteFile(file, data, 0600)
			case "truncated":
				err = os.Truncate(file, b.Bytes-1)
			case "manifest":
				file = filepath.Join(r.root, b.BackupID, manifest)
				raw, readErr := os.ReadFile(file)
				if readErr != nil {
					t.Fatal(readErr)
				}
				err = os.WriteFile(file, bytes.ReplaceAll(raw, []byte("bee"), []byte("ant")), 0600)
			case "wrong-key":
				// A single archive copied for offline verification has no
				// repository marker and must authenticate its own manifest.
				if err = os.Remove(filepath.Join(r.root, keyProof)); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
					t.Fatal(err)
				}
				r, err = Open(r.root, key, e)
			case "traversal":
				req.BackupID = "../" + req.BackupID
			case "symlink":
				if err = os.Rename(file, file+".real"); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink(file+".real", file)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Verify(ctx, req.BackupID, true); err == nil || e.drills != 0 {
				t.Fatal("passed untrusted data to verifier")
			}
			if _, err = r.Create(ctx, req, "", strings.Repeat("b", 64), false); err == nil || e.captures != 1 {
				t.Fatal("overwrote damaged artifact")
			}
		})
	}
	r, e, key, _ := repositoryFixture(t)
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(r.root, key, e); err == nil {
		t.Fatal("accepted world-readable key")
	}
	nested := filepath.Join(r.root, "key")
	if err := os.WriteFile(nested, []byte(strings.Repeat("ab", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(r.root, nested, e); err == nil {
		t.Fatal("accepted key inside backup repository")
	}
}

// Recompute the outer checksum to exercise the independent GCM protections.
func TestAuthenticatedFramesRequireCompleteStreamAndIdentity(t *testing.T) {
	r, e, _, req := repositoryFixture(t)
	e.data = make([]byte, frameSize+65536)
	rand.Read(e.data)
	b, err := r.Create(t.Context(), req, "", strings.Repeat("a", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(r.root, b.BackupID, artifact))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{"different-id": raw, "missing-final": raw[:len(raw)-32], "appended": append(bytes.Clone(raw), 1), "flipped": bytes.Clone(raw), "missing-first": append(bytes.Clone(raw[:32]), raw[32+frameSize+32:]...)}
	cases["flipped"][82] ^= 1
	for scenario, data := range cases {
		t.Run(scenario, func(t *testing.T) {
			altered := b
			if scenario == "different-id" {
				altered.BackupID = "other"
			}
			sum := sha256.Sum256(data)
			altered.SHA256 = hex.EncodeToString(sum[:])
			altered.Bytes = int64(len(data))
			file, err := os.CreateTemp(t.TempDir(), "frame")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err = file.Write(data); err != nil {
				t.Fatal(err)
			}
			if _, err = file.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			if err = r.keys.withArchive(file, altered, func(io.Reader) error { return nil }); err == nil {
				t.Fatal("accepted invalid frame stream")
			}
		})
	}
}

func TestBackupRejectsUnsafeTarAndMultipleTimelines(t *testing.T) {
	for _, name := range []string{"../config/pgsodium_root.key", "/outside", "a/../file", "standby.signal", "recovery.signal", "postmaster.pid", "link"} {
		var src bytes.Buffer
		w := tar.NewWriter(&src)
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg}
		if name == "link" {
			h.Typeflag = tar.TypeSymlink
			h.Linkname = "/outside"
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := copyTree(&src, tar.NewWriter(io.Discard), "data", &contracts.DatabaseBackup{}); !errors.Is(err, errInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := manifestTail(`{"WAL-Ranges":[{"Timeline":1},{"Timeline":2}]}`).ranges(&contracts.DatabaseBackup{}); err == nil {
		t.Fatal("accepted multiple timelines")
	}
}
