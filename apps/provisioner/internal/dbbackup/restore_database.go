package dbbackup

import (
	"context"
	"time"

	"supabase-manager/internal/contracts"
)

const databaseRecoveryFormat = "isolated-database17-v1"

// PersistentReplay records the verified archive boundary separately from the
// transaction actually reached. A database replay does not recover project files.
type PersistentReplay struct {
	Target         RecoveryTarget `json:"target"`
	Segments       uint64         `json:"segments"`
	ArchivedEndLSN string         `json:"archivedEndLsn"`
	Replay         ReplayEvidence `json:"replay"`
}

func (p PersistentReplay) valid(b contracts.DatabaseBackup) bool {
	chain := newChain(b)
	chain.Segments, chain.EndLSN = p.Segments, p.ArchivedEndLSN
	end, err := lsnValue(chain.EndLSN)
	if err != nil || end%segmentSize != 0 || end/segmentSize < firstSegment(b) || end/segmentSize-firstSegment(b) != p.Segments {
		return false
	}
	if _, err = p.Target.arguments(chain); err != nil {
		return false
	}
	pos, err := lsnValue(p.Replay.ReplayLSN)
	base, baseErr := lsnValue(b.EndLSN)
	if err != nil || baseErr != nil || pos < base || pos > end || p.Replay.RecoveryTimeline <= b.Timeline {
		return false
	}
	if p.Target.Time != "" && p.Replay.LastTransactionAt != nil {
		target, _ := time.Parse(time.RFC3339Nano, p.Target.Time)
		if p.Replay.LastTransactionAt.After(target) {
			return false
		}
	}
	return true
}

// RestoreDatabase only consumes a database-only backup. A nil target selects
// the base snapshot, never the latest available WAL position.
func (r *Repository) RestoreDatabase(ctx context.Context, id, target string, at *RecoveryTarget) (RecoveryStatus, error) {
	return r.restore(ctx, id, target, false, at)
}

// The mounted volume was allocated exclusively by this invocation. Keep the
// original auto.conf untouched across subsequent boots. Remove temporary WAL
// input only after PostgreSQL reached the target and stopped cleanly.
const pitrVolume = `set -eu
umask 077
work=/sbi-recovery
cd "$work"
test -z "$(ls -A)"
tar -xf -
test -f wal/complete
test "$(cat data/PG_VERSION)" = 17
test -s config/pgsodium_root.key
test ! -e data/standby.signal
test ! -e data/recovery.signal
chmod 0700 data
test "$(LC_ALL=C pg_controldata data | awk -F ': *' '/Database system identifier/ {print $2}')" = "$1"
pg_verifybackup data >/dev/null
if test -f data/postgresql.auto.conf; then cp data/postgresql.auto.conf original.conf; fi
` + isolatedBoot + `
pg_ctl -D "$work/data" -m fast -w stop
trap - EXIT
if test -f original.conf; then mv original.conf data/postgresql.auto.conf; else unlink data/postgresql.auto.conf; fi
find wal -type f -delete
rmdir wal
printf '%s\n' "$6" > .recovery
sha256sum config/pgsodium_root.key > .key-check
initdb --sync-only -D /sbi-recovery >/dev/null
` + configDigest + `
printf 'SBI_CONFIG|%s\n' "$digest"
`
