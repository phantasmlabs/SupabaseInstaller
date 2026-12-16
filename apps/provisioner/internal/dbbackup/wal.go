package dbbackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"supabase-manager/internal/contracts"
)

const walPrefix = ".wal-"

func (r *Repository) backup(id string) (contracts.DatabaseBackup, error) {
	if !contracts.ValidBackupID(id) {
		return contracts.DatabaseBackup{}, errInvalid
	}
	b, err := r.load(filepath.Join(r.root, id), id)
	// WAL replay cannot reconstruct later object or function changes.
	if err == nil && b.Scope != "" {
		return contracts.DatabaseBackup{}, errInvalid
	}
	return b, err
}

func (r *Repository) activeWAL(project string) (walBinding, error) {
	var empty walBinding
	if !contracts.ValidBackupID(project) {
		return empty, errInvalid
	}
	dir := filepath.Join(r.root, walPrefix+project)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return empty, ErrWALInactive
	}
	if err := checkedDir(dir, false); err != nil {
		return empty, err
	}
	var active walBinding
	if err := r.readRecord(dir, walActive, &active); errors.Is(err, os.ErrNotExist) {
		return empty, ErrWALInactive
	} else if err != nil || active.ProjectID != project || !contracts.ValidBackupID(active.BackupID) ||
		!dockerID.MatchString(active.BaseSHA256) || active.Slot != nil && !active.Slot.valid() {
		return empty, errInvalid
	}
	return active, nil
}

// WALStatus is a cheap read of the last authenticated collector observation.
// Offline replay separately authenticates every byte of the required chain.
func (r *Repository) WALStatus(project string) (*contracts.WALArchiveStatus, error) {
	active, err := r.activeWAL(project)
	if errors.Is(err, ErrWALInactive) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b, err := r.backup(active.BackupID)
	if err != nil || b.ProjectID != project || active.BaseSHA256 != b.SHA256 {
		return nil, errInvalid
	}
	c, err := r.readChain(b)
	if err != nil {
		return nil, err
	}
	if c.State != "gap" && time.Since(c.CheckedAt) > 90*time.Second {
		c.State = "stale"
	}
	c.Retention = active.observation(c.CheckedAt)
	return &c.WALArchiveStatus, nil
}

func newChain(b contracts.DatabaseBackup) walChain {
	return walChain{WALArchiveStatus: contracts.WALArchiveStatus{
		BackupID: b.BackupID, ProjectID: b.ProjectID, Slug: b.Slug, Timeline: b.Timeline, StartLSN: formatLSN(firstSegment(b) * segmentSize), CheckedAt: time.Now().UTC(), State: "waiting",
	}, BaseSHA256: b.SHA256, TipSHA256: b.SHA256}
}

// ArchiveWAL is a local operator command. HTTP exposes only WALStatus.
// Never hold the base-backup repository lock for continual collection.
func (r *Repository) ArchiveWAL(ctx context.Context, root, id, action string) (*contracts.WALArchiveStatus, error) {
	// Enabling a new WAL dependency must serialize against retention
	// removal, even before the first WAL directory exists.
	if action == "enable" {
		guard, err := os.Open(r.root)
		if err != nil {
			return nil, ErrStorage
		}
		defer guard.Close()
		if syscall.Flock(int(guard.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
			return nil, ErrBusy
		}
	}
	b, err := r.backup(id)
	if err != nil {
		return nil, err
	}
	if action == "status" {
		status, err := r.WALStatus(b.ProjectID)
		if err == nil && (status == nil || status.BackupID != id) {
			return nil, ErrWALInactive
		}
		return status, err
	}
	switch action {
	case "enable", "disable", "sync", "switch", "protect", "unprotect":
	default:
		return nil, errInvalid
	}
	dir := filepath.Join(r.root, walPrefix+b.ProjectID)
	if bound, err := r.checkKey(); err != nil || !bound {
		return nil, ErrStorage
	}
	if err = checkedDir(dir, action == "enable"); err != nil {
		return nil, err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, ErrStorage
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, ErrBusy
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	active, err := r.activeWAL(b.ProjectID)
	if err != nil && !errors.Is(err, ErrWALInactive) {
		return nil, err
	}
	if err == nil && active.BackupID != id {
		return nil, ErrBusy
	}
	activate := errors.Is(err, ErrWALInactive)
	if !activate && active.BaseSHA256 != b.SHA256 {
		return nil, errInvalid
	}
	if activate && action != "enable" {
		return nil, ErrWALInactive
	}
	if (action == "disable" || action == "unprotect") && active.Slot != nil {
		if err := r.releaseSlot(ctx, root, b, &active); err != nil {
			return nil, err
		}
	}
	if action == "unprotect" {
		return r.WALStatus(b.ProjectID)
	}
	if action == "disable" {
		if os.Remove(filepath.Join(dir, walActive)) != nil || syncDir(dir) != nil {
			return nil, ErrStorage
		}
		return nil, nil
	}
	source, ok := r.engine.(walSource)
	if !ok {
		return nil, ErrSource
	}
	if activate {
		if r.verify(ctx, filepath.Join(r.root, id), b, false) != nil {
			return nil, ErrVerification
		}
		if _, _, err = source.inspectWAL(ctx, root, b, false); err != nil {
			return nil, err
		}
		if err = checkedDir(r.walDir(b), true); err != nil {
			return nil, err
		}
		existing, readErr := r.readChain(b)
		if errors.Is(readErr, os.ErrNotExist) {
			// A missing signed head must not silently reset an old archive.
			files, err := os.ReadDir(r.walDir(b))
			if err != nil {
				return nil, ErrStorage
			}
			for _, f := range files {
				if !strings.HasPrefix(f.Name(), ".partial-") {
					return nil, ErrWALGap
				}
			}
			if err = r.writeRecord(r.walDir(b), walHead, newChain(b)); err != nil {
				return nil, err
			}
		} else if readErr != nil {
			return nil, readErr
		} else if err = r.walkWAL(ctx, b, existing, nil); err != nil {
			return nil, err
		}
		active = walBinding{BackupID: id, ProjectID: b.ProjectID, BaseSHA256: b.SHA256}
		if err = r.writeRecord(dir, walActive, active); err != nil {
			return nil, err
		}
	}
	chain, err := r.readChain(b)
	if err != nil {
		return nil, err
	}
	if action == "protect" && active.Slot == nil {
		if r.verify(ctx, filepath.Join(r.root, id), b, false) != nil {
			return nil, ErrVerification
		}
		if err = r.walkWAL(ctx, b, chain, nil); err != nil {
			return nil, err
		}
	}
	var token string
	var closed uint64
	if err = r.checkTip(b, chain); err == nil {
		token, closed, err = source.inspectWAL(ctx, root, b, action == "switch")
	}
	if err == nil {
		err = r.collectWAL(ctx, source, token, closed, b, &chain)
	}
	chain.CheckedAt = time.Now().UTC()
	if errors.Is(err, ErrWALGap) {
		chain.State = "gap"
	} else if err != nil {
		chain.State = "unavailable"
	}
	if chain.Validate(b.ProjectID, b.Slug) != nil {
		return nil, errInvalid
	}
	if saveErr := r.writeRecord(r.walDir(b), walHead, chain); saveErr != nil {
		return nil, saveErr
	}
	// The head and every segment it references must be durable before any
	// confirmation can allow PostgreSQL to recycle the corresponding WAL.
	if err == nil && action == "protect" && active.Slot == nil {
		if chain.State == "lagging" {
			return &chain.WALArchiveStatus, ErrSlotBehind
		}
		err = r.createSlot(ctx, token, b, &active)
	}
	if active.Slot != nil && token != "" && (err == nil || chain.State == "gap") {
		if slotErr := r.confirmSlot(ctx, token, b, &active, chain); slotErr != nil {
			err = errors.Join(err, slotErr)
		}
	}
	chain.Retention = active.observation(chain.CheckedAt)
	return &chain.WALArchiveStatus, err
}

// Ensure the last committed segment still matches before extending the chain.
// This does not substitute for a full read of all segments during recovery.
func (r *Repository) checkTip(b contracts.DatabaseBackup, c walChain) error {
	if c.Segments == 0 {
		return nil
	}
	name := walName(b.Timeline, firstSegment(b)+c.Segments-1)
	path := filepath.Join(r.walDir(b), name+".enc")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2*segmentSize {
		return ErrWALGap
	}
	f, err := os.Open(path)
	if err != nil {
		return ErrWALGap
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil || hex.EncodeToString(h.Sum(nil)) != c.TipSHA256 {
		return ErrWALGap
	}
	return nil
}

func (r *Repository) collectWAL(ctx context.Context, src walSource, token string, closed uint64, b contracts.DatabaseBackup, c *walChain) error {
	next := firstSegment(b) + c.Segments
	if closed < next || closed >= (1<<40) {
		return ErrWALGap
	}
	upper := min(next+walBatch, closed)
	advance := func(tip string) {
		now := time.Now().UTC()
		c.Segments++
		next++
		c.TipSHA256 = tip
		c.LastArchivedAt = &now
		c.EndLSN = formatLSN(next * segmentSize)
	}
	// Recover a fully fsynced prefix left between the file rename and the
	// signed head replacement. Never accept, overwrite or skip a bad file.
	for next < upper {
		if _, err := os.Lstat(filepath.Join(r.walDir(b), c.name(b)+".enc")); errors.Is(err, os.ErrNotExist) {
			break
		}
		tip, err := r.readWAL(b, *c, io.Discard)
		if err != nil {
			return err
		}
		advance(tip)
	}
	if next < upper {
		names := make([]string, 0, upper-next)
		for n := next; n < upper; n++ {
			names = append(names, walName(b.Timeline, n))
		}
		err := src.streamWAL(ctx, token, names, func(data io.Reader) error {
			if next >= upper {
				return ErrWALGap
			}
			tip, err := r.storeWAL(data, b, *c)
			if err != nil {
				return err
			}
			advance(tip)
			return nil
		})
		if err != nil {
			return err
		}
		if next != upper {
			return ErrWALGap
		}
	}
	switch {
	case next < closed:
		c.State = "lagging"
	case c.Segments == 0:
		c.State = "waiting"
	default:
		c.State = "archived"
	}
	return nil
}

// RunWAL resumes explicitly enabled projects after a Provisioner restart.
// A busy repository or a failing project cannot cause unbounded fan-out.
func (r *Repository) RunWAL(ctx context.Context, root string) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		r.pollWAL(ctx, root)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (r *Repository) pollWAL(ctx context.Context, root string) {
	entries, err := os.ReadDir(r.root)
	if err != nil {
		slog.Warn("WAL archive repository unavailable")
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	workers := make(chan struct{}, 2)
	for _, entry := range entries {
		project, ok := strings.CutPrefix(entry.Name(), walPrefix)
		if !ok || !contracts.ValidBackupID(project) {
			continue
		}
		active, err := r.activeWAL(project)
		if errors.Is(err, ErrWALInactive) {
			continue
		}
		if err != nil {
			slog.Warn("WAL archive binding invalid")
			continue
		}
		select {
		case <-ctx.Done():
			return
		case workers <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-workers }()
			for range 4 {
				if ctx.Err() != nil {
					return
				}
				task, cancel := context.WithTimeout(ctx, time.Minute)
				status, err := r.ArchiveWAL(task, root, active.BackupID, "sync")
				cancel()
				if err != nil {
					if !errors.Is(err, ErrBusy) && !errors.Is(err, ErrWALInactive) && ctx.Err() == nil {
						slog.Warn("WAL collection or retention interrupted", "backup_id", active.BackupID, "gap", errors.Is(err, ErrWALGap), "slot_lost", errors.Is(err, ErrSlotLost))
					}
				}
				// A failed slot confirmation does not invalidate a durable
				// batch. Continue catching up while those files still exist.
				if status == nil || status.State != "lagging" {
					return
				}
			}
		})
	}
}
