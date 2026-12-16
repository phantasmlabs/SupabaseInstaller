package contracts

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBackupLocalPointEvidence(t *testing.T) {
	b := DatabaseBackup{
		DatabaseBackupRequest: DatabaseBackupRequest{BackupID: "point", ProjectID: "id", Slug: "bee", Revision: 1},
		Format:                DatabaseBackupFormat, CreatedAt: time.Unix(100, 0).UTC(), PostgresVersion: 170006,
		ImageID: "sha256:" + strings.Repeat("1", 64), TemplateSHA256: strings.Repeat("2", 64),
		SystemID: "11", Timeline: 1, StartLSN: "0/100", EndLSN: "0/200", Bytes: 1024, SHA256: strings.Repeat("3", 64),
	}
	legacy := b.DatabaseBackupRequest
	raw, err := json.Marshal(b)
	if err != nil || bytes.Contains(raw, []byte(`"scope"`)) || bytes.Contains(raw, []byte(`"assets"`)) ||
		bytes.Contains(raw, []byte(`"coordinateStorage"`)) || bytes.Contains(raw, []byte(`"storageLockMs"`)) || b.Validate(legacy) != nil {
		t.Fatal("the database-only manifest changed shape")
	}
	invalid := legacy
	invalid.CoordinateStorage = true
	if invalid.Valid() {
		t.Fatal("storage coordination on a database-only request")
	}
	b.Scope = BackupScopeLocal
	if b.Validate(b.DatabaseBackupRequest) == nil {
		t.Fatal("accepted a local point with no assets")
	}
	b.Assets = LocalBackupAssets{SHA256: strings.Repeat("4", 64), Bytes: 512, Files: 5, Objects: 1, ObjectBytes: 17, Functions: 1}
	if b.Validate(legacy) == nil || b.Validate(b.DatabaseBackupRequest) != nil {
		t.Fatal("point did not require the original scope")
	}
	raw, err = json.Marshal(b)
	var roundTrip DatabaseBackup
	if err != nil || json.Unmarshal(raw, &roundTrip) != nil || roundTrip != b {
		t.Fatal("lost local point scope or evidence in transit")
	}
	locked := b
	locked.CoordinateStorage = true
	for _, ms := range []int64{1, MaxStorageLockMS} {
		locked.StorageLockMS = ms
		if locked.Validate(locked.DatabaseBackupRequest) != nil || locked.Validate(b.DatabaseBackupRequest) == nil || b.Validate(locked.DatabaseBackupRequest) == nil {
			t.Fatal("storage coordination proof did not match the request")
		}
	}
	for _, ms := range []int64{-1, 0, MaxStorageLockMS + 1} {
		locked.StorageLockMS = ms
		if locked.Validate(locked.DatabaseBackupRequest) == nil {
			t.Fatalf("accepted invalid lock duration %d", ms)
		}
	}
	for _, change := range []func(*DatabaseBackup){
		func(v *DatabaseBackup) { v.StorageLockMS = 1 },
		func(v *DatabaseBackup) { v.StorageLockMS = -1 },
		func(v *DatabaseBackup) { v.Scope = "" },
		func(v *DatabaseBackup) { v.Scope = "external" },
		func(v *DatabaseBackup) { v.Assets.SHA256 = "bad" },
		func(v *DatabaseBackup) { v.Assets.Bytes = 0 },
		func(v *DatabaseBackup) { v.Assets.Files = 1 },
		func(v *DatabaseBackup) { v.Assets.Objects = -1 },
		func(v *DatabaseBackup) { v.Assets.Objects = 0 },
		func(v *DatabaseBackup) { v.Assets.ObjectBytes = -1 },
		func(v *DatabaseBackup) { v.Assets.Functions = -1 },
	} {
		invalid := b
		change(&invalid)
		if invalid.Validate(invalid.DatabaseBackupRequest) == nil {
			t.Fatalf("accepted invalid evidence: %+v", invalid)
		}
	}
}
