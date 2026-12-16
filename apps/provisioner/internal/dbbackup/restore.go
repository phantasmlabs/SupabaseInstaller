package dbbackup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
)

// Restores have a separate namespace and no path to Reconcile, the Manager
// project root or the service lifecycle of a production database.
const recoveryRecord = "recovery.json"
const recoveryFormat = "isolated-postgres17-v1"

var recoveryID = regexp.MustCompile("^[0-9a-f]{32}$")

type Recovery struct {
	PITR         *PersistentReplay        `json:"pitr,omitempty"`
	Format       string                   `json:"format"`
	ID           string                   `json:"recoveryId"`
	Target       string                   `json:"target"`
	Volume       string                   `json:"volume"`
	ConfigSHA256 string                   `json:"configSha256,omitempty"`
	Backup       contracts.DatabaseBackup `json:"backup"`
	Identity     IdentityEvidence         `json:"identity"`
	CreatedAt    time.Time                `json:"createdAt"`
}

type RecoveryStatus struct {
	Recovery
	Container string `json:"container"`
	State     string `json:"state"`
}

type signedRecovery struct {
	Record    json.RawMessage `json:"record"`
	Signature []byte          `json:"signature"`
}

func (rec Recovery) valid(target string) bool {
	if rec.Target != target || !recoveryID.MatchString(rec.ID) || !dockerID.MatchString(rec.Volume) || rec.CreatedAt.IsZero() || rec.Backup.Validate(rec.Backup.DatabaseBackupRequest) != nil {
		return false
	}
	if rec.Format == databaseRecoveryFormat {
		return rec.Backup.Scope == "" && rec.Identity == (IdentityEvidence{}) && dockerID.MatchString(rec.ConfigSHA256) && (rec.PITR == nil || rec.PITR.valid(rec.Backup))
	}
	return rec.Format == recoveryFormat && rec.PITR == nil && (rec.ConfigSHA256 == "" || dockerID.MatchString(rec.ConfigSHA256)) && rec.Backup.Scope == contracts.BackupScopeLocal && rec.Identity.LegacyRolesVerified && rec.Identity.DatabaseJWTMatched &&
		(rec.Identity.AsymmetricBundle == "verified" || rec.Identity.AsymmetricBundle == "absent")
}

func (rec Recovery) name() string { return "sbi-recovery-" + rec.ID }

func (k keys) signRecovery(raw []byte) []byte {
	return k.sign(append([]byte(recoveryFormat+"\x00"), raw...))
}

func (k keys) writeRecovery(dir string, rec Recovery) error {
	raw, err := json.Marshal(rec)
	if err != nil || !rec.valid(rec.Target) {
		return errInvalid
	}
	data, err := json.Marshal(signedRecovery{Record: raw, Signature: k.signRecovery(raw)})
	if err != nil {
		return errInvalid
	}
	file, err := os.OpenFile(filepath.Join(dir, recoveryRecord), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ErrStorage
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Sync(), file.Close())
}

func canonicalTarget(target string) bool {
	return filepath.IsAbs(target) && filepath.Clean(target) == target && target != "/" && len(target) <= 4096
}

func (k keys) readRecovery(target string) (Recovery, error) {
	var rec Recovery
	if !canonicalTarget(target) {
		return rec, errInvalid
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil || real != target {
		return rec, errInvalid
	}
	if st, err := os.Lstat(target); err != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
		return rec, errInvalid
	}
	file := filepath.Join(target, recoveryRecord)
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 32<<10 {
		return rec, errInvalid
	}
	raw, err := os.ReadFile(file)
	var signed signedRecovery
	if err != nil || json.Unmarshal(raw, &signed) != nil || !hmac.Equal(signed.Signature, k.signRecovery(signed.Record)) {
		return rec, errInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(signed.Record))
	dec.DisallowUnknownFields()
	if dec.Decode(&rec) != nil || !rec.valid(target) {
		return Recovery{}, errInvalid
	}
	return rec, nil
}

// RestorePoint leaves a stopped, restartable database in an independent new
// Docker volume. Atomic publication follows the first real boot and shutdown.
// Only an unpublished volume allocated by this invocation may be discarded.
func (r *Repository) RestorePoint(ctx context.Context, id, target string) (RecoveryStatus, error) {
	return r.restore(ctx, id, target, true, nil)
}

func (r *Repository) restore(ctx context.Context, id, target string, local bool, at *RecoveryTarget) (RecoveryStatus, error) {
	var empty RecoveryStatus
	if !contracts.ValidBackupID(id) || !canonicalTarget(target) || !r.validExtractionTarget(target) {
		return empty, errInvalid
	}
	parent := filepath.Dir(target)
	stage, err := os.MkdirTemp(parent, ".restore-point-")
	if err != nil {
		return empty, ErrStorage
	}
	defer os.RemoveAll(stage)
	rec := Recovery{Format: recoveryFormat, ID: randomSuffix(), Target: target, CreatedAt: time.Now().UTC()}
	var chain walChain
	var args []string
	if local {
		rec.Backup, rec.Identity, err = r.VerifyPointIdentity(ctx, id, filepath.Join(stage, "project"))
	} else {
		rec.Format = databaseRecoveryFormat
		rec.Backup, err = r.backup(id)
		if err == nil && at != nil {
			chain, err = r.readChain(rec.Backup)
			if err != nil || chain.Segments == 0 {
				return empty, ErrWALGap
			}
			args, err = at.arguments(chain)
			rec.PITR = &PersistentReplay{Target: *at, Segments: chain.Segments, ArchivedEndLSN: chain.EndLSN}
		}
	}
	if err != nil {
		return empty, err
	}
	if err = rec.allocate(ctx); err != nil {
		return empty, err
	}
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			rec.abandon(cleanup)
		}
	}()
	if rec.PITR != nil {
		err = r.recoveryInput(ctx, rec.Backup, chain, rec.loadDatabase(ctx, args...))
	} else {
		err = r.consumeBase(filepath.Join(r.root, id), rec.Backup, rec.loadDatabase(ctx))
	}
	if err != nil {
		return empty, ErrVerification
	}
	if rec.ConfigSHA256 == "" {
		return empty, ErrVerification
	}
	if _, err = rec.run(ctx, "start"); err != nil {
		return empty, err
	}
	status, err := rec.run(ctx, "stop")
	if err != nil {
		return empty, err
	}
	if ctx.Err() != nil || r.keys.writeRecovery(stage, rec) != nil || syncDir(stage) != nil || publishPoint(stage, target) != nil {
		return empty, ErrStorage
	}
	published = true
	if syncDir(parent) != nil {
		return empty, ErrStorage
	}
	return status, nil
}

// ManageRecovery needs the independent key, but does not open the backup
// repository. After publication the original source and archive may be offline.
func ManageRecovery(ctx context.Context, keyFile, target, action string) (RecoveryStatus, error) {
	var empty RecoveryStatus
	if !canonicalTarget(target) || (action != "start-drill" && action != "verify" && action != "start" && action != "status" && action != "stop") {
		return empty, errInvalid
	}
	key, err := readKeys(keyFile)
	if err != nil {
		return empty, ErrStorage
	}
	dir, err := os.OpenFile(target, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return empty, ErrStorage
	}
	defer dir.Close()
	if syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return empty, ErrBusy
	}
	defer syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
	rec, err := key.readRecovery(target)
	if err != nil {
		return empty, err
	}
	locked, lockErr := dir.Stat()
	current, currentErr := os.Lstat(target)
	if lockErr != nil || currentErr != nil || !os.SameFile(locked, current) {
		return empty, errInvalid
	}
	return rec.run(ctx, action)
}
