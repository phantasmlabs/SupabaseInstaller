package dbbackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

// A review can only nominate older database-only backups for off-host archival.
// It does not delete, move or make any live backup eligible for automatic purge.
type RetentionReview struct {
	ProjectID  string            `json:"projectId"`
	CheckedAt  time.Time         `json:"checkedAt"`
	Keep       int               `json:"keep"`
	MinAgeDays int               `json:"minAgeDays"`
	Records    []RetentionRecord `json:"records"`
}

type RetentionRecord struct {
	BackupID          string    `json:"backupId"`
	CreatedAt         time.Time `json:"createdAt"`
	Revision          int64     `json:"revision"`
	DatabaseBytes     int64     `json:"databaseBytes"`
	AssetBytes        int64     `json:"assetBytes"`
	Segments          uint64    `json:"segments"`
	Disposition       string    `json:"disposition"`
	PruneConfirmation string    `json:"pruneConfirmation,omitempty"`
}

// Audit ciphertext against the authenticated manifest without Docker, a
// database connection or any plaintext extraction. Always bound the read.
func auditPayload(ctx context.Context, path, digest string, size int64) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrVerification
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return ErrVerification
	}
	h := sha256.New()
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(h, f, min(remaining, 4<<20))
		if err != nil {
			return ErrVerification
		}
		remaining -= n
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return ErrVerification
	}
	return nil
}

func (r *Repository) ReviewRetention(ctx context.Context, project string, keep, days int) (RetentionReview, error) {
	var empty RetentionReview
	if !contracts.ValidBackupID(project) || keep < 1 || keep > 10000 || days < 1 || days > 36500 {
		return empty, errInvalid
	}
	tokens := map[string]string{}
	review := RetentionReview{ProjectID: project, CheckedAt: time.Now().UTC(), Keep: keep, MinAgeDays: days, Records: []RetentionRecord{}}
	active, err := r.activeWAL(project)
	if err != nil && !errors.Is(err, ErrWALInactive) {
		return empty, ErrWALGap
	}
	foundActive := active.BackupID == ""
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return empty, ErrStorage
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		if !contracts.ValidBackupID(entry.Name()) {
			continue
		}
		dir := filepath.Join(r.root, entry.Name())
		b, err := r.load(dir, entry.Name())
		if err != nil {
			return empty, ErrVerification
		}
		if b.ProjectID != project {
			continue
		}
		if err := auditPayload(ctx, filepath.Join(dir, artifact), b.SHA256, b.Bytes); err != nil {
			return empty, err
		}
		record := RetentionRecord{BackupID: b.BackupID, CreatedAt: b.CreatedAt, Revision: b.Revision, DatabaseBytes: b.Bytes, AssetBytes: b.Assets.Bytes}
		if b.Scope == contracts.BackupScopeLocal {
			if err := auditPayload(ctx, filepath.Join(dir, pointArtifact), b.Assets.SHA256, b.Assets.Bytes); err != nil {
				return empty, err
			}
			record.Disposition = "hold_local_point"
		}
		if _, err := os.Lstat(r.walDir(b)); err == nil {
			c, err := r.readChain(b)
			if err != nil || b.Scope != "" || c.State == "gap" || r.walkWAL(ctx, b, c, nil) != nil {
				return empty, ErrWALGap
			}
			record.Segments = c.Segments
			record.Disposition = "hold_wal"
			if active.BackupID == b.BackupID {
				if active.BaseSHA256 != b.SHA256 {
					return empty, ErrWALGap
				}
				record.Disposition = "hold_active_wal"
				foundActive = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return empty, ErrStorage
		}
		tokens[b.BackupID] = r.pruneToken(b, keep, days)
		review.Records = append(review.Records, record)
	}
	if !foundActive {
		return empty, ErrWALGap
	}
	if len(review.Records) == 0 {
		return empty, errInvalid
	}
	sort.Slice(review.Records, func(i, j int) bool {
		a, b := review.Records[i], review.Records[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.BackupID < b.BackupID
		}
		return a.CreatedAt.After(b.CreatedAt)
	})
	// WAL bases and local points never count against the ordinary base floor.
	// Preserve the floor for every revision so a new rollout cannot erase it.
	remaining := map[int64]int{}
	cutoff := review.CheckedAt.AddDate(0, 0, -days)
	for i := range review.Records {
		item := &review.Records[i]
		if item.Disposition != "" {
			continue
		}
		remaining[item.Revision]++
		switch {
		case remaining[item.Revision] <= keep:
			item.Disposition = "hold_latest"
		case !item.CreatedAt.Before(cutoff):
			item.Disposition = "hold_window"
		default:
			item.Disposition = "review_for_export"
			item.PruneConfirmation = tokens[item.BackupID]
		}
	}
	return review, nil
}
