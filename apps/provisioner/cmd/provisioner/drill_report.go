package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// Never re-emit a free-form message or arbitrary target from an imported
// summary. A report is operator history, not a signed recovery receipt.
type drillReportRow struct {
	Node     string    `json:"node"`
	BackupID string    `json:"backupId"`
	Started  time.Time `json:"startedAt"`
	Elapsed  int64     `json:"elapsedMs"`
	Verified bool      `json:"verified"`
	Identity bool      `json:"checkIdentity"`
	Extract  bool      `json:"extractAssets"`
	Targeted bool      `json:"targeted"`
}

var drillName = regexp.MustCompile(`^[A-Z2-7]{26}\.json$`)

func readDrills(node, path string, rows *[]drillReportRow) error {
	fd, err := haagentfs.OpenRoot(path)
	if err != nil {
		return dbbackup.ErrStorage
	}
	dir := os.NewFile(uintptr(fd), path)
	defer dir.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		return dbbackup.ErrStorage
	}
	for {
		names, err := dir.Readdirnames(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return dbbackup.ErrStorage
		}
		for _, name := range names {
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			if !drillName.MatchString(name) || len(*rows) >= 100000 {
				return contracts.ErrBackupInvalid
			}
			raw, err := haagentfs.ReadFile(fd, name, 4096)
			if err != nil {
				return dbbackup.ErrStorage
			}
			var record struct {
				Backup   string                   `json:"backupId"`
				Started  time.Time                `json:"startedAt"`
				Elapsed  *int64                   `json:"elapsedMs"`
				Verified *bool                    `json:"verified"`
				Identity *bool                    `json:"checkIdentity"`
				Extract  *bool                    `json:"extractAssets"`
				Targeted bool                     `json:"targeted"`
				Target   *dbbackup.RecoveryTarget `json:"target"`
				Error    string                   `json:"error"`
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if dec.Decode(&record) != nil || dec.Decode(&struct{}{}) != io.EOF || !contracts.ValidBackupID(record.Backup) || record.Started.IsZero() || record.Elapsed == nil || *record.Elapsed < 0 || record.Verified == nil || record.Identity == nil || record.Extract == nil ||
				*record.Verified != (record.Error == "") || (record.Target != nil) != (record.Targeted && *record.Verified) || record.Targeted && (*record.Identity || *record.Extract) {
				return contracts.ErrBackupInvalid
			}
			*rows = append(*rows, drillReportRow{node, record.Backup, record.Started.UTC(), *record.Elapsed, *record.Verified, *record.Identity, *record.Extract, record.Targeted})
		}
	}
}

func drillReport(args []string, out io.Writer) error {
	if len(args) == 0 || len(args)%2 != 0 || len(args) > 256 {
		return contracts.ErrBackupInvalid
	}
	nodes := map[string]bool{}
	rows := []drillReportRow{}
	for i := 0; i < len(args); i += 2 {
		node, path, ok := strings.Cut(args[i+1], "=")
		if args[i] != "--source" || !ok || !contracts.ValidBackupID(node) || nodes[node] {
			return contracts.ErrBackupInvalid
		}
		nodes[node] = true
		if err := readDrills(node, path, &rows); err != nil {
			return err
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Started.Equal(rows[j].Started) {
			if rows[i].Node == rows[j].Node {
				return rows[i].BackupID < rows[j].BackupID
			}
			return rows[i].Node < rows[j].Node
		}
		return rows[i].Started.After(rows[j].Started)
	})
	return json.NewEncoder(out).Encode(rows)
}
