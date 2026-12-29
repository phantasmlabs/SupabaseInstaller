package main

import (
	"context"

	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

type workloadStore interface {
	HAServer(context.Context, string) (contracts.HAServer, error)
	HAServerEnvelope(context.Context, contracts.HAServer) (secrets.Envelope, error)
}

// Local operator action only. The node does not receive the database owner
// password, service-role JWT or Manager key. Re-enrolling a seat must produce
// the same role credentials, independent of the current PostgreSQL leader.
func prepareHAWorkload(ctx context.Context, db workloadStore, cipher *secrets.Cipher, kind, id, path string) error {
	if (kind != "realtime" && kind != "singleton") || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return os.ErrInvalid
	}
	s, err := db.HAServer(ctx, id)
	if err != nil || s.ID != id || s.State != "prepared" {
		return secrets.ErrHAServerSecrets
	}
	envelope, err := db.HAServerEnvelope(ctx, s)
	if err != nil {
		return err
	}
	keys, err := cipher.OpenHAServerEnvelope(s, envelope)
	if err != nil {
		return err
	}
	password, err := cipher.HAWorkloadPassword(s, envelope, kind)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if kind == "realtime" {
		_, err = fmt.Fprintf(f, "DB_PASSWORD=%s\nDB_ENC_KEY=%s\nAPI_JWT_SECRET=%s\nSECRET_KEY_BASE=%s\nANON_KEY=%s\n", password, keys.RealtimeDBEncryptionKey, keys.JWTSecret, keys.SecretKeyBase, keys.AnonKey)
	} else {
		err = json.NewEncoder(f).Encode(map[string]string{"database": "postgres", "user": "ha_job_scheduler", "password": password})
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}
