package dbbackup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRestorePointSignedReceipt(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "recovered")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	k := f.repo.keys
	rec := Recovery{Format: recoveryFormat, ID: randomSuffix(), Volume: strings.Repeat("d", 64), Target: dir,
		Backup: b, Identity: IdentityEvidence{true, true, "verified"}, CreatedAt: time.Now().UTC()}
	if err = k.writeRecovery(dir, rec); err != nil {
		t.Fatal(err)
	}
	if err = k.writeRecovery(dir, rec); err == nil {
		t.Fatal("overwrote a receipt")
	}
	got, err := k.readRecovery(dir)
	if err != nil || got != rec {
		t.Fatalf("receipt round trip failed: %v", err)
	}
	if _, err = (keys{mac: []byte("wrong")}).readRecovery(dir); err == nil {
		t.Fatal("wrong key accepted")
	}
	path := filepath.Join(dir, recoveryRecord)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(parent, "renamed")
	if os.Rename(dir, other) != nil {
		t.Fatal("move")
	}
	if _, err = k.readRecovery(other); err == nil {
		t.Fatal("replay accepted")
	}
	if os.Symlink(other, dir) != nil {
		t.Fatal("symlink")
	}
	if _, err = k.readRecovery(dir); err == nil {
		t.Fatal("symlink accepted")
	}
	if os.Remove(dir) != nil || os.Rename(other, dir) != nil {
		t.Fatal("reset")
	}
	if os.Chmod(path, 0644) != nil {
		t.Fatal("chmod")
	}
	if _, err = k.readRecovery(dir); err == nil {
		t.Fatal("public receipt accepted")
	}
	if os.Chmod(path, 0600) != nil {
		t.Fatal("chmod")
	}
	for _, edit := range [][]byte{bytes.Replace(data, []byte(rec.Volume), []byte(strings.Repeat("e", 64)), 1), data[:len(data)-1], bytes.Repeat([]byte("0"), 33000)} {
		if os.WriteFile(path, edit, 0600) != nil {
			t.Fatal("edit receipt")
		}
		if _, err := k.readRecovery(dir); err == nil {
			t.Fatal("bad receipt accepted")
		}
	}
	for _, alter := range []func(*Recovery){
		func(r *Recovery) { r.Format = "new" }, func(r *Recovery) { r.ID = "-bad" }, func(r *Recovery) { r.Volume = "existing-data" },
		func(r *Recovery) { r.ConfigSHA256 = "invalid" }, func(r *Recovery) { r.Backup.Scope = "" }, func(r *Recovery) { r.Identity.AsymmetricBundle = "unknown" },
		func(r *Recovery) { r.Identity.DatabaseJWTMatched = false }, func(r *Recovery) { r.Identity.LegacyRolesVerified = false },
	} {
		bad := rec
		alter(&bad)
		if bad.valid(dir) {
			t.Fatal("incomplete or incompatible receipt accepted")
		}
	}
}

func TestRestorePointRejectsExistingPathsAndBusyTarget(t *testing.T) {
	r, _, key, req := repositoryFixture(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "keep")
	if os.WriteFile(file, []byte("original"), 0600) != nil {
		t.Fatal("write")
	}
	for _, target := range []string{dir, file, "/", "", dir + "/../x", filepath.Join(r.root, "new"), "relative"} {
		if _, err := r.RestorePoint(t.Context(), req.BackupID, target); !errors.Is(err, errInvalid) {
			t.Fatalf("unsafe target %q: %v", target, err)
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatal("target changed")
	}
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		t.Fatal("lock")
	}
	if _, err := ManageRecovery(t.Context(), key, dir, "stop"); !errors.Is(err, ErrBusy) {
		t.Fatalf("missing lock: %v", err)
	}
	if _, err := ManageRecovery(t.Context(), key, dir, "delete"); !errors.Is(err, errInvalid) {
		t.Fatal("accepted destructive action")
	}
}

func TestOfflineVolumeInspection(t *testing.T) {
	f := newPointFixture(t)
	b, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(target, 0700); err != nil {
		t.Fatal(err)
	}
	rec := Recovery{Format: recoveryFormat, ID: randomSuffix(), Volume: strings.Repeat("a", 64), Target: target, Backup: b, Identity: IdentityEvidence{true, true, "verified"}, CreatedAt: time.Now().UTC()}
	if !rec.valid(target) {
		t.Fatal("legacy receipt rejected")
	}
	if _, err := rec.verifyArgs(); !errors.Is(err, ErrVerification) {
		t.Fatal("accepted legacy receipt without db-config digest")
	}
	rec.ConfigSHA256 = strings.Repeat("b", 64)
	if err = f.repo.keys.writeRecovery(target, rec); err != nil {
		t.Fatal(err)
	}
	got, err := f.repo.keys.readRecovery(target)
	if err != nil || got != rec {
		t.Fatal("missing signed digest", err)
	}
	args, err := got.verifyArgs()
	if err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(args, " ")
	for _, want := range []string{"--network none", "--cap-drop ALL", "--mount type=volume,source=" + rec.Volume + ",target=/sbi-recovery,volume-nocopy,readonly", "--user postgres", verifyVolume, "verify " + rec.Backup.SystemID + " " + rec.ID + " " + rec.ConfigSHA256} {
		if !strings.Contains(cmd, want) {
			t.Fatal("missing inspection boundary", want)
		}
	}
	if strings.Count(cmd, "--mount") != 1 || strings.Contains(cmd, "exec postgres") || strings.Contains(cmd, "initdb") {
		t.Fatal("inspection would start or mutate database")
	}
	path := filepath.Join(target, recoveryRecord)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(rec.ConfigSHA256), []byte(strings.Repeat("c", 64)), 1)
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = f.repo.keys.readRecovery(target); err == nil {
		t.Fatal("accepted config substitution")
	}
}
