package dbbackup

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"supabase-manager/internal/contracts"
)

type walFixture struct {
	*testEngine
	closed, missing uint64
	reads, switches int
	fail            error
	recycled        bool
}

func (w *walFixture) inspectWAL(_ context.Context, _ string, _ contracts.DatabaseBackup, force bool) (string, uint64, error) {
	if force {
		w.switches++
	}
	return "fixed", w.closed, w.fail
}
func fixtureHeader(n uint64) []byte {
	h := make([]byte, walHeaderSize)
	u := binary.LittleEndian
	u.PutUint16(h, 0xD116)
	u.PutUint16(h[2:], 2)
	u.PutUint32(h[4:], 3)
	u.PutUint64(h[8:], n*segmentSize)
	u.PutUint64(h[24:], 8652944)
	u.PutUint32(h[32:], segmentSize)
	u.PutUint32(h[36:], 8192)
	return h
}

type zeroBytes struct{}

func (zeroBytes) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func (w *walFixture) streamWAL(_ context.Context, token string, names []string, consume func(io.Reader) error) error {
	if token != "fixed" {
		return ErrSource
	}
	for _, name := range names {
		n, _ := strconv.ParseUint(name[16:], 16, 32)
		if n == w.missing {
			return ErrWALGap
		}
		if n >= w.closed || name != walName(3, n) {
			return ErrSource
		}
		h := fixtureHeader(n)
		again := h
		if w.recycled {
			again = fixtureHeader(n + 1)
		}
		w.reads++
		if err := consume(io.MultiReader(bytes.NewReader(h), io.LimitReader(zeroBytes{}, segmentSize-walHeaderSize), bytes.NewReader(again))); err != nil {
			return err
		}
	}
	return nil
}
func walRepository(t *testing.T) (*Repository, *walFixture, contracts.DatabaseBackup) {
	t.Helper()
	repo, e, _, req := repositoryFixture(t)
	w := &walFixture{testEngine: e, closed: 3}
	repo.engine = w
	b, err := repo.Create(t.Context(), req, "", strings.Repeat("5", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	return repo, w, b
}
func TestWALCollectionPersistsAndNeverSkipsGaps(t *testing.T) {
	r, source, b := walRepository(t)
	ctx := t.Context()
	admin := func(action string) (*contracts.WALArchiveStatus, error) {
		return r.ArchiveWAL(ctx, "", b.BackupID, action)
	}
	r.pollWAL(ctx, "")
	if status, err := r.WALStatus(b.ProjectID); err != nil || status != nil {
		t.Fatal("collection enabled by default")
	}
	if _, err := admin("switch"); err == nil || source.switches != 0 {
		t.Fatal("forced an unconfigured switch")
	}
	status, err := admin("enable")
	if err != nil || status.State != "waiting" || status.StartLSN != "0/3000000" || status.EndLSN != "" {
		t.Fatalf("initial: %+v %v", status, err)
	}
	source.closed = 6
	source.missing = 4
	status, err = admin("sync")
	if !errors.Is(err, ErrWALGap) || status.State != "gap" || status.Segments != 1 || status.EndLSN != "0/4000000" || source.reads != 1 {
		t.Fatalf("gap %+v %v", status, err)
	}
	if _, err := os.Stat(filepath.Join(r.walDir(b), walName(3, 5)+".enc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("skipped missing segment")
	}
	source.missing = 0
	r.pollWAL(ctx, "")
	status, err = admin("status")
	if err != nil || status.State != "archived" || status.Segments != 3 || source.switches != 0 || source.reads != 3 {
		t.Fatalf("resume: %+v %v", status, err)
	}
	if _, err = admin("switch"); err != nil || source.switches != 1 || source.reads != 3 {
		t.Fatal("unexpected reread or switch count")
	}
	if _, err := r.VerifyWAL(ctx, b.BackupID, nil); err != nil {
		t.Fatal(err)
	}
	source.fail = ErrSource
	status, err = admin("sync")
	if !errors.Is(err, ErrSource) || status.State != "unavailable" || status.Segments != 3 {
		t.Fatalf("source changed: %+v %v", status, err)
	}
	source.fail = nil
	source.closed = 4
	if status, err = admin("sync"); !errors.Is(err, ErrWALGap) || status.State != "gap" {
		t.Fatal("accepted source rewind")
	}
	if _, err = admin("disable"); err != nil {
		t.Fatal(err)
	}
	if status, err = r.WALStatus(b.ProjectID); err != nil || status != nil {
		t.Fatal("archive enabled after disable")
	}
	if report, err := r.VerifyWAL(ctx, b.BackupID, nil); err != nil || report.Segments != 3 {
		t.Fatal("lost backup on disable")
	}
	source.closed = 6
	for _, name := range []string{walName(3, 4) + ".enc", walHead} {
		if err := os.Remove(filepath.Join(r.walDir(b), name)); err != nil {
			t.Fatal(err)
		}
		if _, err := admin("enable"); !errors.Is(err, ErrWALGap) {
			t.Fatalf("accepted incomplete archive after losing %s: %v", name, err)
		}
		if status, err := r.WALStatus(b.ProjectID); err != nil || status != nil {
			t.Fatal("reactivated incomplete chain")
		}
	}
}

func TestWALInterruptedSegmentIsNeverPublished(t *testing.T) {
	r, source, b := walRepository(t)
	if _, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	c, err := r.readChain(b)
	if err != nil {
		t.Fatal(err)
	}
	input := io.MultiReader(bytes.NewReader(fixtureHeader(3)), io.LimitReader(zeroBytes{}, 128<<10), iotest.ErrReader(syscall.EIO))
	if _, err := r.storeWAL(input, b, c); !errors.Is(err, ErrStorage) {
		t.Fatalf("interrupted write: %v", err)
	}
	files, err := os.ReadDir(r.walDir(b))
	if err != nil || len(files) != 1 || files[0].Name() != walHead {
		t.Fatal("partial segment left behind")
	}
	source.closed = 4
	if status, err := r.ArchiveWAL(t.Context(), "", b.BackupID, "sync"); err != nil || status.Segments != 1 {
		t.Fatal("failed to resume at interrupted segment")
	}
}

func TestWALOnlyOneBaseAndWriterPerProject(t *testing.T) {
	r, source, b := walRepository(t)
	ctx := t.Context()
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "enable"); err != nil {
		t.Fatal(err)
	}
	req := b.DatabaseBackupRequest
	req.BackupID += "-new"
	if _, err := r.Create(ctx, req, "", b.TemplateSHA256, false); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"enable", "disable", "switch"} {
		if _, err := r.ArchiveWAL(ctx, "", req.BackupID, action); !errors.Is(err, ErrBusy) {
			t.Fatalf("another base could change active collection: %s %v", action, err)
		}
	}
	lock, err := os.Open(filepath.Join(r.root, walPrefix+b.ProjectID))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "switch"); !errors.Is(err, ErrBusy) || source.switches != 0 {
		t.Fatal("a competing writer reached the source")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ArchiveWAL(ctx, "", b.BackupID, "disable"); err != nil {
		t.Fatal(err)
	}
	if s, err := r.ArchiveWAL(ctx, "", req.BackupID, "enable"); err != nil || s.BackupID != req.BackupID {
		t.Fatal("could not explicitly rotate base")
	}
}

func TestWALProjectIdentityBeforeContactingDocker(t *testing.T) {
	_, _, b := walRepository(t)
	root := t.TempDir()
	dir := filepath.Join(root, b.Slug)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(dir, "project.json")
	for _, change := range []string{"recreated", "renamed", "rewound", "current"} {
		req := b.DatabaseBackupRequest
		switch change {
		case "recreated":
			req.ProjectID += "-different"
		case "renamed":
			req.Slug += "-different"
		case "rewound":
			req.Revision--
		case "current":
			req.Revision++
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(meta, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if (checkWALProject(root, b) == nil) != (change == "current") {
			t.Fatalf("source metadata check failed: %s", change)
		}
	}
	if err := os.Rename(meta, meta+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(meta+".old", meta); err != nil {
		t.Fatal(err)
	}
	if checkWALProject(root, b) == nil {
		t.Fatal("accepted a linked metadata file")
	}
}

func TestWALReplayEvidence(t *testing.T) {
	b := contracts.DatabaseBackup{Timeline: 3, EndLSN: "0/2000120"}
	const valid = "SBI_PITR|0/4000070|4|1797098929000001"
	var p ReplayEvidence
	for _, s := range []string{"", valid + "\n" + valid, "SBI_PITR|0/4000070|4", "SBI_PITR|0/4000070|3|1", "SBI_PITR|0/0|4|1", "SBI_PITR|0/4000070|4|abc"} {
		if p.parse(s, b) == nil {
			t.Fatalf("accepted malformed replay evidence %q", s)
		}
	}
	if p.parse("backup verified\n"+valid+"\nstopped\n", b) != nil || p.ReplayLSN != "0/4000070" || p.RecoveryTimeline != 4 || p.LastTransactionAt == nil || p.LastTransactionAt.UnixMicro() != 1797098929000001 {
		t.Fatalf("unexpected result: %+v", p)
	}
	if p.parse("SBI_PITR|0/4000070|4|", b) != nil || p.LastTransactionAt != nil {
		t.Fatal("invalid no-transaction result")
	}
}

func TestWALHeaderIdentityAndPosition(t *testing.T) {
	_, _, b := walRepository(t)
	for _, idx := range []int{0, 2, 4, 8, 24, 32, 36} {
		h := fixtureHeader(3)
		if idx == 2 {
			h[idx] = 0
		} else {
			h[idx] ^= 1
		}
		if err := checkWALHeader(h, b, 3); !errors.Is(err, ErrWALGap) {
			t.Fatalf("accepted header mismatch at %d", idx)
		}
	}
	if walName(3, 255) != "0000000300000000000000FF" || walName(3, 256) != "000000030000000100000000" {
		t.Fatal("segment filename rollover")
	}
	b.EndLSN = "1/0"
	if firstSegment(b) != 256 {
		t.Fatal("aligned base end skipped a segment")
	}
}

func TestWALAuthAndCrashRecovery(t *testing.T) {
	r, w, b := walRepository(t)
	ctx := t.Context()
	w.closed = 4
	w.recycled = true
	if status, err := r.ArchiveWAL(ctx, "", b.BackupID, "enable"); !errors.Is(err, ErrWALGap) || status.Segments != 0 {
		t.Fatal("accepted recycled header")
	}
	pending, err := r.readChain(b)
	if err != nil {
		t.Fatal(err)
	}
	w.recycled = false
	if _, err = r.ArchiveWAL(ctx, "", b.BackupID, "sync"); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the directory entry was synced but before the
	// updated header was published, followed by recycling of the source WAL.
	if err = r.writeRecord(r.walDir(b), walHead, pending); err != nil {
		t.Fatal(err)
	}
	w.missing = 3
	if s, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); err != nil || s.Segments != 1 || w.reads != 2 {
		t.Fatalf("lost a committed segment: %+v %v", s, err)
	}
	chain, err := r.readChain(b)
	if err != nil {
		t.Fatal(err)
	}
	chain.CheckedAt = time.Now().UTC().Add(-2 * time.Minute)
	if err = r.writeRecord(r.walDir(b), walHead, chain); err != nil {
		t.Fatal(err)
	}
	if s, err := r.WALStatus(b.ProjectID); err != nil || s.State != "stale" {
		t.Fatal("did not report collector timeout")
	}
	path := filepath.Join(r.walDir(b), walName(3, 3)+".enc")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, fixtureHeader(3)) {
		t.Fatal("plaintext WAL")
	}
	raw[len(raw)/2] ^= 1
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = r.VerifyWAL(ctx, b.BackupID, nil); !errors.Is(err, ErrWALGap) {
		t.Fatal("accepted changed segment")
	}
	if s, err := r.ArchiveWAL(ctx, "", b.BackupID, "sync"); !errors.Is(err, ErrWALGap) || s.State != "gap" {
		t.Fatal("extended damaged chain")
	}
	head := filepath.Join(r.walDir(b), walHead)
	raw, err = os.ReadFile(head)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(head, bytes.ReplaceAll(raw, []byte("gap"), []byte("archived")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = r.WALStatus(b.ProjectID); err == nil {
		t.Fatal("trusted edited archive header")
	}
}

func TestWALRecoveryTargets(t *testing.T) {
	c := walChain{WALArchiveStatus: contracts.WALArchiveStatus{Timeline: 1, Segments: 1, StartLSN: "0/3000000", EndLSN: "0/4000000"}}
	for _, bad := range []RecoveryTarget{
		{}, {Time: "2026-12-13T02:00:00"}, {Time: "2026-12-13T02:00:00.1234567Z"}, {Time: "2026-12-13T02:00:00Z'"},
		{Time: "2026-12-13T02:00:00Z", LSN: "0/3000028"}, {LSN: "0/2FFFFFF"}, {LSN: "0/4000000"}, {LSN: "0/3;pwd"},
	} {
		if _, err := bad.arguments(c); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for target, want := range map[RecoveryTarget]string{
		{Time: "2026-12-13T02:00:00.123456+08:00"}: "2026-12-12 18:00:00.123456+00:00",
		{LSN: "0/30000ab"}:                         "0/30000AB",
	} {
		args, err := target.arguments(c)
		if err != nil || args[2] != want {
			t.Fatalf("target %+v args=%v err=%v", target, args, err)
		}
	}
}
