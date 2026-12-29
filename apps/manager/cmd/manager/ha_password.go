package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/hapgprimary"
)

var errHASecret = errors.New("HA password rotation not confirmed")

type passwordExecutor func(context.Context, string, string, string, string, string, string) error

func rotateHAPassword(ctx context.Context, db *store.Store, key *secrets.Cipher, path string, args []string) error {
	rebind := len(args) == 6 && args[0] == "rebind"
	if !rebind && (len(args) != 5 || args[0] != "apply" && args[0] != "rollback") {
		return errHASecret
	}
	j := store.HAShutdown{Server: args[1], Hold: args[2], Run: args[3]}
	config := args[4]
	if hapgprimary.ValidatePasswordConfig(config, "sbi-ha-"+j.Server) != nil {
		return errHASecret
	}
	// Keep the network call outside a SQLite transaction. Only one local
	// operator process may be executing a forward/reverse command at once.
	guard, err := os.Open(filepath.Dir(path))
	if err != nil {
		return errHASecret
	}
	defer guard.Close()
	if syscall.Flock(int(guard.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errHASecret
	}
	pin, err := passwordConfigHash(config)
	if err != nil {
		return err
	}
	if rebind {
		return db.RebindHAPassword(ctx, j, args[5], pin)
	}
	r, err := db.BeginHAPassword(ctx, j, pin, args[0] == "rollback", key.RotateHAEnvelope)
	if err != nil {
		return errHASecret
	}
	if r.Phase == "applied" || r.Phase == "rolled_back" {
		return nil
	}
	if err := applyPasswordChange(ctx, key, r, config, hapgprimary.RotateDatabasePassword); err != nil {
		return err
	}
	if db.FinishHAPassword(ctx, r) != nil {
		return errHASecret
	}
	return nil
}

func passwordConfigHash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data) > 65536 {
		return "", errHASecret
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

func applyPasswordChange(ctx context.Context, key *secrets.Cipher, r store.HAPasswordRotation, config string, execute passwordExecutor) error {
	old, e := key.OpenHAServerEnvelope(r.ServerIdentity, r.Old)
	if e != nil {
		return errHASecret
	}
	next, e := key.OpenHAServerEnvelope(r.ServerIdentity, r.Next)
	if e != nil {
		return errHASecret
	}
	previous, desired := old.DatabasePassword, next.DatabasePassword
	next.DatabasePassword = previous
	if next != old || previous == desired {
		return errHASecret
	}
	for _, kind := range []string{"singleton", "realtime"} {
		a, e := key.HAWorkloadPassword(r.ServerIdentity, r.Old, kind)
		b, f := key.HAWorkloadPassword(r.ServerIdentity, r.Next, kind)
		if e != nil || f != nil || a != b {
			return errHASecret
		}
	}
	switch r.Phase {
	case "rolling_back":
		previous, desired = desired, previous
	case "applying":
	default:
		return errHASecret
	}
	if pin, e := passwordConfigHash(config); e != nil || pin != r.Config {
		return errHASecret
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	if execute(ctx, config, r.System, r.ServerIdentity.ManifestSHA256, previous, desired, r.ServerIdentity.Scope) != nil {
		return errHASecret
	}
	if pin, e := passwordConfigHash(config); e != nil || pin != r.Config || ctx.Err() != nil {
		return errHASecret
	}
	return nil
}
