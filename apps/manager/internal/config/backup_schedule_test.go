package config

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestBackupScheduleIsExplicitAndStrict(t *testing.T) {
	t.Setenv("MASTER_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("PROVISIONER_TOKEN", strings.Repeat("b", 32))
	t.Setenv("MANAGER_BACKUP_SCHEDULE", "")
	if c, err := Load(); err != nil || c.BackupSchedule != nil {
		t.Fatalf("default schedule %v %v", c.BackupSchedule, err)
	}
	for _, m := range []int{60, 1440, 43200} {
		t.Setenv("MANAGER_BACKUP_SCHEDULE", fmt.Sprintf(`{"projectIds":["p-a","B_2"],"intervalMinutes":%d}`, m))
		c, err := Load()
		if err != nil || c.BackupSchedule == nil || strings.Join(c.BackupSchedule.ProjectIDs, ",") != "p-a,B_2" || c.BackupSchedule.Interval != time.Duration(m)*time.Minute {
			t.Fatalf("parse: %v %v", c.BackupSchedule, err)
		}
	}
	ids := []string{}
	for i := range 65 {
		ids = append(ids, fmt.Sprintf(`"id%d"`, i))
	}
	for _, v := range []string{" ", "null", "{}", `{"projectIds":[],"intervalMinutes":60}`, `{"projectIds":["p","p"],"intervalMinutes":60}`,
		`{"projectIds":[null],"intervalMinutes":60}`, `{"projectIds":["*"],"intervalMinutes":60}`, `{"projectIds":["../p"],"intervalMinutes":60}`,
		`{"projectIds":["p"],"intervalMinutes":59}`, `{"projectIds":["p"],"intervalMinutes":43201}`, `{"projectIds":["p"],"intervalMinutes":90.2}`,
		`{"projectIds":["p"],"intervalMinutes":null}`, `{"projectIds":["p"],"intervalMinutes":"60"}`, `{"projectIds":["p"]}`,
		`{"projectIds":["p"],"intervalMinutes":60,"scope":"local"}`, `{"projectIds":["p"],"intervalMinutes":60,"intervalMinutes":90}`,
		`{"projectIds":["p"],"projectIds":["a"],"intervalMinutes":60}`, `{"projectIds":["p"],"IntervalMinutes":60}`,
		`{"projectIds":["p"],"intervalMinutes":60} {}`, `{"projectIds":["never-log-this-secret"],"delete":true}`,
		`{"projectIds":[` + strings.Join(ids, ",") + `],"intervalMinutes":60}`, strings.Repeat(" ", 1<<15),
	} {
		t.Setenv("MANAGER_BACKUP_SCHEDULE", v)
		if c, err := Load(); err == nil || c.BackupSchedule != nil || !strings.Contains(err.Error(), "MANAGER_BACKUP_SCHEDULE") || strings.Contains(err.Error(), "never-log-this-secret") {
			t.Fatalf("unsafe schedule accepted or disclosed: %v", err)
		}
	}
}
