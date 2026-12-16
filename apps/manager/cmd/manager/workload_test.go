package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"testing"
)

type testWorkloadStore struct {
	s contracts.HAServer
	e secrets.Envelope
}

func (d testWorkloadStore) HAServer(context.Context, string) (contracts.HAServer, error) {
	return d.s, nil
}
func (d testWorkloadStore) HAServerEnvelope(context.Context, contracts.HAServer) (secrets.Envelope, error) {
	return d.e, nil
}
func TestPrepareHAWorkload(t *testing.T) {
	dir := t.TempDir()
	c, err := secrets.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	db := testWorkloadStore{s: contracts.HAServer{ID: id, State: "prepared", ManifestSHA256: strings.Repeat("b", 64), Generation: 1}}
	db.e, err = c.NewHAServerEnvelope(db.s)
	if err != nil {
		t.Fatal(err)
	}
	k, err := c.OpenHAServerEnvelope(db.s, db.e)
	if err != nil {
		t.Fatal(err)
	}
	write := func(kind, name string) string {
		path := filepath.Join(dir, name)
		if err := prepareHAWorkload(t.Context(), db, c, kind, id, path); err != nil {
			t.Fatal(err)
		}
		if prepareHAWorkload(t.Context(), db, c, kind, id, path) == nil {
			t.Fatal("overwrote existing credentials")
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("credential file permissions")
		}
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte(k.DatabasePassword)) || bytes.Contains(data, []byte(k.ServiceRoleKey)) {
			t.Fatal("unexpected credentials")
		}
		return string(data)
	}
	rt := write("realtime", "a")
	if rt != write("realtime", "b") || !strings.Contains(rt, "ANON_KEY="+k.AnonKey+"\n") || !strings.Contains(rt, "API_JWT_SECRET="+k.JWTSecret+"\n") {
		t.Fatal("project identity mismatch")
	}
	var job map[string]string
	if json.Unmarshal([]byte(write("singleton", "job")), &job) != nil || len(job) != 3 || job["user"] != "ha_job_scheduler" || len(job["password"]) != 43 || strings.Contains(rt, job["password"]) {
		t.Fatal("job credential scope")
	}
	db.s.State = "retired"
	if prepareHAWorkload(t.Context(), db, c, "realtime", id, filepath.Join(dir, "c")) == nil {
		t.Fatal("retired server")
	}
}
