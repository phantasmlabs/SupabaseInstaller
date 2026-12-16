package config

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type BackupSchedule struct {
	ProjectIDs []string
	Interval   time.Duration
}

// Decode exactly the two documented keys. Never treat malformed or empty
// lists as "all projects", and never include the input in a startup error.
func parseBackupSchedule(raw string) (*BackupSchedule, error) {
	if raw == "" {
		return nil, nil
	}
	invalid := errors.New("MANAGER_BACKUP_SCHEDULE requires 1–64 unique projectIds and intervalMinutes between 60 and 43200")
	if len(raw) > 16<<10 {
		return nil, invalid
	}
	d := json.NewDecoder(strings.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, invalid
	}
	var ids []string
	var minutes int
	var haveIDs, haveInterval bool
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, invalid
		}
		switch k {
		case "projectIds":
			if haveIDs || d.Decode(&ids) != nil || len(ids) < 1 || len(ids) > 64 {
				return nil, invalid
			}
			haveIDs = true
		case "intervalMinutes":
			if haveInterval || d.Decode(&minutes) != nil || minutes < 60 || minutes > 43200 {
				return nil, invalid
			}
			haveInterval = true
		default:
			return nil, invalid
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || !haveIDs || !haveInterval {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !contracts.ValidBackupID(id) || seen[id] {
			return nil, invalid
		}
		seen[id] = true
	}
	return &BackupSchedule{ProjectIDs: ids, Interval: time.Duration(minutes) * time.Minute}, nil
}
