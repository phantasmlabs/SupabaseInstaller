package contracts

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DatabaseBackupRequest is internal. No client may select a filesystem path,
// container, image or key. BackupID is the durable Manager operation ID.
type DatabaseBackupRequest struct {
	BackupID          string `json:"backupId"`
	ProjectID         string `json:"projectId"`
	Slug              string `json:"slug"`
	Revision          int64  `json:"revision"`
	Scope             string `json:"scope,omitempty"`
	CoordinateStorage bool   `json:"coordinateStorage,omitempty"`
}

// The empty scope is the original database-only request on the wire and
// in previously signed manifests. Local points are discrete snapshots.
const BackupScopeLocal = "local"

// The live PostgreSQL transaction enforces the same upper bound even if
// the Provisioner or its Docker connection disappears.
const MaxStorageLockMS = 300_000

type LocalBackupAssets struct {
	SHA256      string `json:"sha256"`
	Bytes       int64  `json:"bytes"`
	Files       int64  `json:"files"`
	Objects     int64  `json:"objects"`
	ObjectBytes int64  `json:"objectBytes"`
	Functions   int64  `json:"functions"`
}

func (a LocalBackupAssets) Valid() bool {
	return sha256Pattern.MatchString(a.SHA256) && a.Bytes > 0 && a.Files > 0 && a.Objects >= 0 && a.Objects <= a.Files &&
		a.Functions >= 0 && a.Functions <= a.Files-a.Objects && a.ObjectBytes >= 0 && (a.Objects > 0 || a.ObjectBytes == 0)
}

// DatabaseBackup contains public evidence for one verified base backup.
// The bounded WAL range belongs to this backup only. It is not a PITR window.
type DatabaseBackup struct {
	DatabaseBackupRequest
	Format          string            `json:"format"`
	CreatedAt       time.Time         `json:"createdAt"`
	PostgresVersion int               `json:"postgresVersion"`
	ImageID         string            `json:"imageId"`
	TemplateSHA256  string            `json:"templateSha256"`
	SystemID        string            `json:"systemId"`
	Timeline        uint32            `json:"timeline"`
	StartLSN        string            `json:"startLsn"`
	EndLSN          string            `json:"endLsn"`
	Bytes           int64             `json:"bytes"`
	SHA256          string            `json:"sha256"`
	Assets          LocalBackupAssets `json:"assets,omitzero"`
	StorageLockMS   int64             `json:"storageLockMs,omitempty"`
}

const DatabaseBackupFormat = "postgres17-base-v1"

var (
	backupID         = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")
	backupSlug       = regexp.MustCompile("^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")
	sha256Pattern    = regexp.MustCompile("^[a-f0-9]{64}$")
	backupLSN        = regexp.MustCompile("^[0-9A-F]{1,8}/[0-9A-F]{1,8}$")
	ErrBackupInvalid = errors.New("invalid database backup evidence")
)

func ValidBackupID(id string) bool     { return backupID.MatchString(id) }
func ValidBackupSlug(slug string) bool { return backupSlug.MatchString(slug) }
func (r DatabaseBackupRequest) Valid() bool {
	return ValidBackupID(r.BackupID) && backupID.MatchString(r.ProjectID) && ValidBackupSlug(r.Slug) && r.Revision > 0 &&
		(r.Scope == BackupScopeLocal || r.Scope == "" && !r.CoordinateStorage)
}

func (b DatabaseBackup) Validate(r DatabaseBackupRequest) error {
	if b.StorageLockMS < 0 || b.StorageLockMS > MaxStorageLockMS || r.CoordinateStorage != (b.StorageLockMS > 0) {
		return ErrBackupInvalid
	}
	if r.Scope == BackupScopeLocal && !b.Assets.Valid() || r.Scope == "" && b.Assets != (LocalBackupAssets{}) {
		return ErrBackupInvalid
	}
	id, err := strconv.ParseUint(b.SystemID, 10, 64)
	if b.DatabaseBackupRequest != r || !r.Valid() || err != nil || id == 0 || b.Format != DatabaseBackupFormat ||
		b.CreatedAt.IsZero() || b.PostgresVersion/10000 != 17 || !strings.HasPrefix(b.ImageID, "sha256:") ||
		!sha256Pattern.MatchString(strings.TrimPrefix(b.ImageID, "sha256:")) || !sha256Pattern.MatchString(b.SHA256) ||
		!sha256Pattern.MatchString(b.TemplateSHA256) || b.Bytes <= 0 || b.Timeline == 0 ||
		!backupLSN.MatchString(b.StartLSN) || !backupLSN.MatchString(b.EndLSN) || lsnNumber(b.EndLSN) <= lsnNumber(b.StartLSN) {
		return ErrBackupInvalid
	}
	return nil
}
func lsnNumber(value string) uint64 {
	hi, lo, _ := strings.Cut(value, "/")
	a, _ := strconv.ParseUint(hi, 16, 32)
	b, _ := strconv.ParseUint(lo, 16, 32)
	return a<<32 | b
}
