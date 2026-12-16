package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func TestApplyHAPasswordRetryAndRollback(t *testing.T) {
	c, _ := secrets.NewCipher(bytes.Repeat([]byte{1}, 32))
	server := contracts.HAServer{ID: strings.Repeat("a", 32), State: "prepared", Generation: 1, ManifestSHA256: strings.Repeat("b", 64)}
	server.Scope = "sbi-ha-" + server.ID
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	pin, _ := passwordConfigHash(config)
	a, err := c.NewHAServerEnvelope(server)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.RotateHAEnvelope(server, a)
	if err != nil {
		t.Fatal(err)
	}
	r := store.HAPasswordRotation{Old: a, Next: b, System: "123", Config: pin, ServerIdentity: server, Phase: "applying"}
	old, _ := c.OpenHAServerEnvelope(server, a)
	next, _ := c.OpenHAServerEnvelope(server, b)
	calls := 0
	run := func(ctx context.Context, path, system, manifest, previous, desired, scope string) error {
		calls++
		if path != config || system != "123" || manifest != server.ManifestSHA256 || scope != server.Scope {
			t.Fatal("identity mismatch")
		}
		if r.Phase == "rolling_back" {
			previous, desired = desired, previous
		}
		if previous != old.DatabasePassword || desired != next.DatabasePassword {
			t.Fatal("wrong credentials")
		}
		if calls == 1 {
			return errors.New("remote output")
		}
		return nil
	}
	if err := applyPasswordChange(t.Context(), c, r, config, run); err != errHASecret {
		t.Fatal("failure not contained")
	}
	if err := applyPasswordChange(t.Context(), c, r, config, run); err != nil {
		t.Fatal(err)
	}
	r.Phase = "rolling_back"
	if err := applyPasswordChange(t.Context(), c, r, config, run); err != nil {
		t.Fatal(err)
	}
	r.Next, _ = c.NewHAServerEnvelope(server)
	if applyPasswordChange(t.Context(), c, r, config, run) == nil || calls != 3 {
		t.Fatal("accepted change to unrelated secrets")
	}
}
