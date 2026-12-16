package dbbackup

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPersistentReplayReceipt(t *testing.T) {
	_, _, b := walRepository(t)
	start := firstSegment(b) * segmentSize
	proof := PersistentReplay{Target: RecoveryTarget{LSN: formatLSN(start)}, Segments: 1, ArchivedEndLSN: formatLSN(start + segmentSize), Replay: ReplayEvidence{ReplayLSN: formatLSN(start + 128), RecoveryTimeline: b.Timeline + 1}}
	receipt := Recovery{Format: databaseRecoveryFormat, ID: randomSuffix(), Volume: strings.Repeat("d", 64), ConfigSHA256: strings.Repeat("a", 64), Target: "/offline", Backup: b, CreatedAt: time.Now().UTC()}
	if !receipt.valid(receipt.Target) {
		t.Fatal("base rejected")
	}
	receipt.PITR = &proof
	if !receipt.valid(receipt.Target) {
		t.Fatal("PITR rejected")
	}
	for _, edit := range []func(*Recovery){
		func(r *Recovery) { r.Format = recoveryFormat }, func(r *Recovery) { r.ConfigSHA256 = "" }, func(r *Recovery) { r.Identity.DatabaseJWTMatched = true },
		func(r *Recovery) { r.PITR.Segments++ }, func(r *Recovery) { r.PITR.Target.Time = "2026-01-01T00:00:00Z" },
		func(r *Recovery) { r.PITR.Replay.RecoveryTimeline = b.Timeline }, func(r *Recovery) { r.PITR.Replay.ReplayLSN = "0/1" },
		func(r *Recovery) { r.PITR.Replay.ReplayLSN = formatLSN(start + segmentSize + 1) },
	} {
		copy, changed := receipt, proof
		copy.PITR = &changed
		edit(&copy)
		if copy.valid(receipt.Target) {
			t.Fatal("invalid recovery proof accepted")
		}
	}
}

func TestRestoreDatabaseScopeAndMissingArchive(t *testing.T) {
	f := newPointFixture(t)
	point, err := f.capture(t)
	if err != nil {
		t.Fatal(err)
	}
	target := newExportTarget(t)
	if _, err := f.repo.RestoreDatabase(t.Context(), point.BackupID, target, nil); !errors.Is(err, errInvalid) {
		t.Fatal("local point accepted", err)
	}
	repo, _, base := walRepository(t)
	if _, err := repo.RestoreDatabase(t.Context(), base.BackupID, target, &RecoveryTarget{LSN: base.EndLSN}); !errors.Is(err, ErrWALGap) {
		t.Fatal("missing WAL accepted", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("published a failed recovery")
	}
}
