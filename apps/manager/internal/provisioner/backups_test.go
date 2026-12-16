package provisioner

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestBackupCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name, body                            string
		enabled, local, coordination, invalid bool
	}{
		{"legacy", `{"enabled":true}`, true, false, false, false},
		{"disabled", `{"enabled":false,"localPoints":true,"storageCoordination":true}`, false, false, false, false},
		{"database only", `{"enabled":true,"localPoints":false,"storageCoordination":true}`, true, false, false, false},
		{"local", `{"enabled":true,"localPoints":true}`, true, true, false, false},
		{"coordination", `{"enabled":true,"localPoints":true,"storageCoordination":true}`, true, true, true, false},
		{"invalid coordination", `{"enabled":true,"localPoints":true,"storageCoordination":"true"}`, true, true, false, false},
		{"malformed flag", `{"enabled":true,"localPoints":"true"}`, true, false, false, false},
		{"duplicate flag", `{"enabled":true,"localPoints":false,"localPoints":true}`, false, false, false, true},
		{"duplicate coordination", `{"enabled":true,"localPoints":true,"storageCoordination":false,"storageCoordination":true}`, false, false, false, true},
		{"trailing", `{"enabled":true,"localPoints":true}{}`, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("http://provisioner:9090", "token", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/internal/v1/backups" || r.Header.Get("Authorization") != "Bearer token" {
					t.Fatal("incorrect capability probe")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			enabled, local, err := client.BackupCapabilities(t.Context())
			if enabled != tc.enabled || local != tc.local || (err != nil) != tc.invalid {
				t.Fatalf("unexpected capabilities: %t %t %v", enabled, local, err)
			}
			features, err := client.BackupFeatures(t.Context())
			if features.Enabled != tc.enabled || features.LocalPoints != tc.local || features.StorageCoordination != tc.coordination || (err != nil) != tc.invalid {
				t.Fatalf("unexpected backup features: %+v %v", features, err)
			}
		})
	}
}

func TestBackupLocalPointClient(t *testing.T) {
	req := contracts.DatabaseBackupRequest{BackupID: "base", ProjectID: "p", Slug: "bee", Revision: 3, Scope: contracts.BackupScopeLocal}
	digest := strings.Repeat("c", 64)
	proof := contracts.DatabaseBackup{
		DatabaseBackupRequest: req, Format: contracts.DatabaseBackupFormat, CreatedAt: time.Now().UTC(),
		PostgresVersion: 170006, ImageID: "sha256:" + digest, TemplateSHA256: digest, SystemID: "123",
		Timeline: 1, StartLSN: "0/100", EndLSN: "0/200", Bytes: 42, SHA256: digest,
		Assets: contracts.LocalBackupAssets{SHA256: digest, Files: 4, Bytes: 1024, Objects: 2, ObjectBytes: 200, Functions: 1},
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	valid := string(raw)
	coordinated := proof
	coordinated.CoordinateStorage, coordinated.StorageLockMS = true, 42
	locked, err := json.Marshal(coordinated)
	if err != nil {
		t.Fatal(err)
	}
	missing := proof
	missing.Assets = contracts.LocalBackupAssets{}
	noAssets, err := json.Marshal(missing)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body           string
		recoverOnly, invalid bool
	}{
		{"capture", valid, false, false},
		{"check", valid, true, false},
		{"wrong scope", strings.Replace(valid, `"scope":"local"`, `"scope":""`, 1), true, true},
		{"missing assets", string(noAssets), false, true},
		{"invalid assets", strings.Replace(valid, `"objects":2`, `"objects":9`, 1), false, true},
		{"unsolicited coordination", string(locked), false, true},
		{"duplicate scope", strings.Replace(valid, `"scope":`, `"scope":"","scope":`, 1), true, true},
		{"duplicate assets", strings.Replace(valid, `"files":`, `"files":0,"files":`, 1), false, true},
		{"private fields", strings.Replace(valid, `"files":`, `"key":"private-token","files":`, 1), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("http://provisioner:9090", "token", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				path := "/internal/v1/backups"
				if tc.recoverOnly {
					path += "/check"
				}
				var got contracts.DatabaseBackupRequest
				if r.Method != http.MethodPost || r.URL.RequestURI() != path || r.Header.Get("Authorization") != "Bearer token" ||
					r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&got) != nil || got != req {
					t.Fatal("incorrect scoped request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			got, err := client.DatabaseBackup(t.Context(), req, tc.recoverOnly)
			if tc.invalid {
				if !errors.Is(err, contracts.ErrBackupInvalid) || got != (contracts.DatabaseBackup{}) {
					t.Fatal("unverified evidence returned to Manager")
				}
			} else if err != nil || got != proof {
				t.Fatal("scoped backup result changed")
			}
		})
	}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"coordinated", string(locked), 200},
		{"uncoordinated", valid, 200},
		{"over limit", strings.Replace(string(locked), `"storageLockMs":42`, `"storageLockMs":300001`, 1), 200},
		{"duplicate lock", strings.Replace(string(locked), `"storageLockMs":42`, `"storageLockMs":0,"storageLockMs":42`, 1), 200},
		{"failure", `{"error":{"code":"BACKUP_COORDINATION","message":"private-token"},"diagnostic":"/secret/path"}`, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("http://provisioner:9090", "token", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var got contracts.DatabaseBackupRequest
				if json.NewDecoder(r.Body).Decode(&got) != nil || got != coordinated.DatabaseBackupRequest {
					t.Fatal("coordination missing from private request")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			got, err := client.DatabaseBackup(t.Context(), coordinated.DatabaseBackupRequest, false)
			var failure *ClientError
			switch tc.name {
			case "coordinated":
				if err != nil || got != coordinated {
					t.Fatal("lock evidence not returned")
				}
			case "failure":
				if !errors.As(err, &failure) || failure.Code != "BACKUP_COORDINATION" || failure.Message != BackupErrorMessage(failure.Code) ||
					strings.Contains(err.Error(), "private-token") || strings.Contains(err.Error(), "/secret/") {
					t.Fatal("missing or unredacted coordination failure")
				}
			default:
				if !errors.Is(err, contracts.ErrBackupInvalid) || got != (contracts.DatabaseBackup{}) {
					t.Fatal("invalid lock evidence accepted")
				}
			}
		})
	}
}

func TestBackupWALArchiveStatus(t *testing.T) {
	const status = `{"backupId":"base","projectId":"local_project-1","slug":"bee","state":"archived","timeline":1,"segments":1,"startLsn":"0/3000000","endLsn":"0/4000000","checkedAt":"2026-12-13T00:01:00Z","lastArchivedAt":"2026-12-13T00:00:00Z"}`
	const valid = `{"wal":` + status + `}`
	withRetention := func(value string) string {
		return strings.Replace(valid, `"timeline":`, `"retention":`+value+`,"timeline":`, 1)
	}
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		wantErr bool
	}{
		{"archived", 200, valid, false},
		{"reserved", 200, withRetention(`{"state":"reserved","limitBytes":1048576,"safeBytes":1048577,"restartLsn":"0/ABC"}`), false},
		{"invalid retention", 200, withRetention(`{"state":"reserved","limitBytes":1048576,"safeBytes":0,"restartLsn":"0/ABC"}`), true},
		{"slot name", 200, withRetention(`{"state":"lost","slotName":"private-token"}`), true},
		{"duplicate retention", 200, withRetention(`{"state":"lost"},"retention":{"state":"unavailable"}`), true},
		{"duplicate budget", 200, withRetention(`{"state":"at_risk","limitBytes":1048576,"safeBytes":0,"safeBytes":1,"restartLsn":"0/1"}`), true},
		{"empty", 200, `{"wal":null}`, false},
		{"old Provisioner", 404, `{"error":{"message":"private-token"}}`, true},
		{"unavailable", 503, valid, true},
		{"redirect", 302, valid, true},
		{"missing", 200, `{}`, true},
		{"duplicate", 200, `{"wal":null,"wal":` + status + `}`, true},
		{"trailing", 200, valid + `{}`, true},
		{"unknown field", 200, strings.Replace(valid, `"state"`, `"secret":"private-token","state"`, 1), true},
		{"wrong project", 200, strings.Replace(valid, "local_project-1", "other", 1), true},
		{"wrong slug", 200, strings.Replace(valid, "bee", "other", 1), true},
		{"invalid range", 200, strings.Replace(valid, "0/4000000", "0/5000000", 1), true},
		{"oversize", 200, valid + strings.Repeat(" ", 16<<10), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient("http://provisioner:9090", "token", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/internal/v1/backups/wal/local_project-1" || r.Header.Get("Authorization") != "Bearer token" {
					t.Fatal("incorrect or unauthenticated WAL request")
				}
				return &http.Response{StatusCode: tc.code, Header: http.Header{"Location": {"/unexpected"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})})
			wal, err := client.WALArchiveStatus(t.Context(), "local_project-1", "bee")
			if (err != nil) != tc.wantErr || (err != nil && strings.Contains(err.Error(), "private-token")) {
				t.Fatal("unexpected WAL error or raw diagnostic")
			}
			if tc.wantErr || tc.name == "empty" {
				if wal != nil {
					t.Fatal("returned an unverified archive")
				}
				return
			}
			if wal == nil || wal.BackupID != "base" || wal.State != "archived" || wal.Segments != 1 || wal.LastArchivedAt == nil {
				t.Fatal("missing archive evidence")
			}
			if tc.name == "reserved" {
				r := wal.Retention
				if r == nil || r.State != "reserved" || r.LimitBytes != 1048576 || r.SafeBytes == nil || *r.SafeBytes != 1048577 || r.RestartLSN != "0/ABC" {
					t.Fatal("missing retention evidence")
				}
			} else if wal.Retention != nil {
				t.Fatal("reported retention for a legacy archive")
			}
		})
	}
}

func TestBackupWALRejectsInvalidTargetBeforeRequest(t *testing.T) {
	client := NewClient("http://provisioner:9090", "token", &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("attempted a request for an invalid target")
		return nil, nil
	})})
	for _, target := range [][2]string{{"../other", "bee"}, {"p?foo", "bee"}, {"p", "invalid/slug"}} {
		if wal, err := client.WALArchiveStatus(t.Context(), target[0], target[1]); err == nil || wal != nil {
			t.Fatal("invalid WAL target accepted")
		}
	}
}
