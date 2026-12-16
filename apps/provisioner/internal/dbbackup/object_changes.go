package dbbackup

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"

	"supabase-manager/internal/contracts"
)

// ObjectChanges only describes the net difference between the two specified
// points. A change followed by a rollback between captures is not observable.
type ObjectChanges struct {
	FromID    string `json:"fromId"`
	ToID      string `json:"toId"`
	Added     int    `json:"added"`
	Changed   int    `json:"changed"`
	Deleted   int    `json:"deleted"`
	Unchanged int    `json:"unchanged"`
}

// Bound memory independently of name/attribute length. No hashes of object
// names or contents are exported. The catalog, not the physical path, defines
// the logical name as some older objects have no version suffix.
type objectIndex map[[32]byte][32]byte

func (index objectIndex) add(row storageRow, f pointFile) error {
	key := sha256.Sum256([]byte(row.Bucket + "\x00" + row.Name))
	if _, duplicate := index[key]; duplicate {
		return ErrPointCatalog
	}
	raw, err := json.Marshal(struct {
		Version, SHA256 string
		Attributes      map[string]string
	}{row.Version, f.SHA256, f.Attributes})
	if err != nil {
		return ErrPointCatalog
	}
	index[key] = sha256.Sum256(raw)
	return nil
}

// CompareObjects verifies each encrypted point and its isolated restored
// database before reporting any counts. The caller specifies the direction.
func (r *Repository) CompareObjects(ctx context.Context, fromID, toID string) (ObjectChanges, error) {
	var empty ObjectChanges
	if !contracts.ValidBackupID(fromID) || !contracts.ValidBackupID(toID) || fromID == toID {
		return empty, contracts.ErrBackupInvalid
	}
	var points [2]contracts.DatabaseBackup
	for i, id := range []string{fromID, toID} {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		b, err := r.load(filepath.Join(r.root, id), id)
		if err != nil {
			return empty, ErrVerification
		}
		if b.Scope != contracts.BackupScopeLocal {
			return empty, contracts.ErrBackupInvalid
		}
		points[i] = b
	}
	if points[0].ProjectID != points[1].ProjectID || points[0].SystemID != points[1].SystemID {
		return empty, contracts.ErrBackupInvalid
	}
	indexes := [2]objectIndex{{}, {}}
	for i, b := range points {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		totals, err := r.verifyPointObjects(ctx, filepath.Join(r.root, b.BackupID), b, nil, indexes[i])
		if err != nil {
			return empty, err
		}
		if totals != b.Assets || int64(len(indexes[i])) != totals.Objects {
			return empty, ErrVerification
		}
	}
	changes := ObjectChanges{FromID: fromID, ToID: toID}
	for key, version := range indexes[0] {
		next, found := indexes[1][key]
		switch {
		case !found:
			changes.Deleted++
		case version != next:
			changes.Changed++
		default:
			changes.Unchanged++
		}
	}
	changes.Added = len(indexes[1]) - changes.Unchanged - changes.Changed
	return changes, nil
}
