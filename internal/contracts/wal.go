package contracts

import (
	"encoding/json"
	"math"
	"time"
)

// WALArchiveStatus covers closed files after one authenticated base backup.
// EndLSN is exclusive. Wall-clock observations are not recovery timestamps.
type WALArchiveStatus struct {
	BackupID       string        `json:"backupId"`
	ProjectID      string        `json:"projectId"`
	Slug           string        `json:"slug"`
	State          string        `json:"state"`
	Timeline       uint32        `json:"timeline"`
	Segments       uint64        `json:"segments"`
	StartLSN       string        `json:"startLsn"`
	EndLSN         string        `json:"endLsn,omitempty"`
	CheckedAt      time.Time     `json:"checkedAt"`
	LastArchivedAt *time.Time    `json:"lastArchivedAt,omitempty"`
	Retention      *WALRetention `json:"retention,omitempty"`
}

// WALRetention publishes the PostgreSQL retention budget without exposing
// the replication slot name. Zero safe bytes is distinct from an unknown value.
type WALRetention struct {
	State      string `json:"state"`
	LimitBytes int64  `json:"limitBytes,omitempty"`
	SafeBytes  *int64 `json:"safeBytes,omitempty"`
	RestartLSN string `json:"restartLsn,omitempty"`
}

func (r WALRetention) Validate() error {
	switch r.State {
	case "reserved", "at_risk":
		// PG17 expresses max_slot_wal_keep_size in whole MiB. Segment
		// boundaries can make the safe byte count exceed the configured limit.
		const mib = 1 << 20
		if r.LimitBytes <= 0 || r.LimitBytes > math.MaxInt32*mib || r.LimitBytes%mib != 0 ||
			r.SafeBytes == nil || *r.SafeBytes < 0 || (r.State == "reserved" && *r.SafeBytes == 0) ||
			!backupLSN.MatchString(r.RestartLSN) || lsnNumber(r.RestartLSN) == 0 {
			return ErrBackupInvalid
		}
	case "lost", "unavailable":
		if r.LimitBytes != 0 || r.SafeBytes != nil || r.RestartLSN != "" {
			return ErrBackupInvalid
		}
	default:
		return ErrBackupInvalid
	}
	return nil
}

// Enforce the exact field set on the wire. Decoding directly into the
// struct would let a lost slot carry explicit zero or null metrics.
func (r *WALRetention) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	var next WALRetention
	if rejectDuplicateJSONKeys(data) != nil || json.Unmarshal(data, &fields) != nil ||
		json.Unmarshal(fields["state"], &next.State) != nil {
		return ErrBackupInvalid
	}
	if next.State == "reserved" || next.State == "at_risk" {
		if len(fields) != 4 || json.Unmarshal(fields["limitBytes"], &next.LimitBytes) != nil ||
			json.Unmarshal(fields["safeBytes"], &next.SafeBytes) != nil ||
			json.Unmarshal(fields["restartLsn"], &next.RestartLSN) != nil {
			return ErrBackupInvalid
		}
	} else if len(fields) != 1 {
		return ErrBackupInvalid
	}
	if err := next.Validate(); err != nil {
		return err
	}
	*r = next
	return nil
}

// The first archive format supports the default PostgreSQL segment size.
const WALSegmentSize = 16 << 20

func (s WALArchiveStatus) Validate(projectID, slug string) error {
	if s.Retention != nil {
		if err := s.Retention.Validate(); err != nil {
			return err
		}
	}
	if !ValidBackupID(s.BackupID) || !ValidBackupID(projectID) || !ValidBackupSlug(slug) || s.ProjectID != projectID || s.Slug != slug || s.Timeline == 0 || s.CheckedAt.IsZero() || !backupLSN.MatchString(s.StartLSN) || lsnNumber(s.StartLSN)%WALSegmentSize != 0 {
		return ErrBackupInvalid
	}
	switch s.State {
	case "waiting":
		if s.Segments != 0 {
			return ErrBackupInvalid
		}
	case "archived":
		if s.Segments == 0 {
			return ErrBackupInvalid
		}
	case "lagging", "gap", "unavailable", "stale":
	default:
		return ErrBackupInvalid
	}
	if s.Segments == 0 {
		if s.EndLSN != "" || s.LastArchivedAt != nil {
			return ErrBackupInvalid
		}
		return nil
	}
	if !backupLSN.MatchString(s.EndLSN) || s.LastArchivedAt == nil || s.LastArchivedAt.IsZero() {
		return ErrBackupInvalid
	}
	start, end := lsnNumber(s.StartLSN), lsnNumber(s.EndLSN)
	if end <= start || end%WALSegmentSize != 0 || (end-start)/WALSegmentSize != s.Segments {
		return ErrBackupInvalid
	}
	return nil
}
