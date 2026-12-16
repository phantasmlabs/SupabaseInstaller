package contracts

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWALRetentionValidation(t *testing.T) {
	const mib int64 = 1 << 20
	zero, one, negative, above := int64(0), int64(1), int64(-1), mib+1
	for _, tc := range []struct {
		name  string
		value WALRetention
		valid bool
	}{
		{"reserved", WALRetention{"reserved", mib, &one, "0/1"}, true},
		{"above limit", WALRetention{"reserved", mib, &above, "1/ABC"}, true},
		{"at risk positive", WALRetention{"at_risk", mib, &one, "0/FF"}, true},
		{"at risk zero", WALRetention{"at_risk", mib, &zero, "0/1"}, true},
		{"maximum", WALRetention{"reserved", math.MaxInt32 * mib, &one, "FFFFFFFF/FFFFFFFF"}, true},
		{"lost", WALRetention{State: "lost"}, true},
		{"unavailable", WALRetention{State: "unavailable"}, true},
		{"missing state", WALRetention{}, false},
		{"unknown state", WALRetention{State: "ok"}, false},
		{"zero limit", WALRetention{"reserved", 0, &one, "0/1"}, false},
		{"negative limit", WALRetention{"at_risk", -mib, &zero, "0/1"}, false},
		{"partial MiB", WALRetention{"reserved", mib + 1, &one, "0/1"}, false},
		{"oversized limit", WALRetention{"reserved", (math.MaxInt32 + 1) * mib, &one, "0/1"}, false},
		{"missing safe bytes", WALRetention{"reserved", mib, nil, "0/1"}, false},
		{"unknown risk budget", WALRetention{"at_risk", mib, nil, "0/1"}, false},
		{"negative safe bytes", WALRetention{"at_risk", mib, &negative, "0/1"}, false},
		{"exhausted reservation", WALRetention{"reserved", mib, &zero, "0/1"}, false},
		{"missing restart", WALRetention{"reserved", mib, &one, ""}, false},
		{"zero restart", WALRetention{"at_risk", mib, &zero, "00000000/00000000"}, false},
		{"lowercase restart", WALRetention{"reserved", mib, &one, "0/Ab"}, false},
		{"oversized restart", WALRetention{"reserved", mib, &one, "1/100000000"}, false},
		{"lost limit", WALRetention{State: "lost", LimitBytes: mib}, false},
		{"lost budget", WALRetention{State: "lost", SafeBytes: &zero}, false},
		{"unavailable restart", WALRetention{State: "unavailable", RestartLSN: "0/1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := WALArchiveStatus{BackupID: "base", ProjectID: "p", Slug: "bee", State: "waiting",
				Timeline: 1, StartLSN: "0/3000000", CheckedAt: time.Now().UTC(), Retention: &tc.value}
			for _, err := range []error{tc.value.Validate(), status.Validate("p", "bee")} {
				if tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrBackupInvalid) {
					t.Fatalf("valid=%v, got %v", tc.valid, err)
				}
			}
			if !tc.valid {
				return
			}
			data, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			var decoded WALArchiveStatus
			if json.Unmarshal(data, &decoded) != nil || !reflect.DeepEqual(status, decoded) {
				t.Fatal("retention changed during JSON round trip")
			}
		})
	}
}

func TestWALRetentionLegacyArchive(t *testing.T) {
	const old = `{"backupId":"base","projectId":"p","slug":"bee","state":"waiting","timeline":1,"segments":0,"startLsn":"0/3000000","checkedAt":"2026-12-13T00:01:00Z"}`
	var status WALArchiveStatus
	if json.Unmarshal([]byte(old), &status) != nil || status.Validate("p", "bee") != nil || status.Retention != nil {
		t.Fatal("rejected an archive written without retention information")
	}
	data, err := json.Marshal(status)
	if err != nil || strings.Contains(string(data), "retention") {
		t.Fatal("missing retention must stay omitted")
	}
}

func TestWALRetentionStrictJSON(t *testing.T) {
	for _, raw := range []string{
		`{"state":"lost","limitBytes":0}`,
		`{"state":"unavailable","safeBytes":null}`,
		`{"state":"lost","restartLsn":""}`,
		`{"state":"reserved","limitBytes":1048576,"safeBytes":1,"restartLsn":"0/1","slotName":"secret"}`,
		`{"state":"reserved","limitBytes":1048576,"safeBytes":0,"safeBytes":1,"restartLsn":"0/1"}`,
		`{"state":"reserved","limitBytes":1048576,"SafeBytes":1,"restartLsn":"0/1"}`,
		`{"state":"at_risk","limitBytes":1048576,"safeBytes":null,"restartLsn":"0/1"}`,
		`{"state":"at_risk","limitBytes":1048576,"restartLsn":"0/1"}`,
		`{"state":"lost","state":"unavailable"}`,
	} {
		var retention WALRetention
		if err := json.Unmarshal([]byte(raw), &retention); !errors.Is(err, ErrBackupInvalid) {
			t.Fatalf("accepted invalid retention fields: %s", raw)
		}
	}
}
