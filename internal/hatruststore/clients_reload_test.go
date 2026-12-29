package hatruststore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReloadClientsResumesAndReverses(t *testing.T) {
	root, pair, rt := pgFixture(t)
	dir := filepath.Join(rt.Dir, "tls")
	ctx := t.Context()
	must(t, WithReloadFiles(ctx, root, pair, CurrentOnly, func(files map[string][]byte) error {
		for _, name := range clientFiles {
			must(t, os.WriteFile(filepath.Join(dir, name), files[name], 0600))
		}
		return nil
	}))
	fail := func(context.Context) error { return errors.New("no service receipt") }
	if ReloadClients(ctx, root, rt.Dir, pair, CurrentOnly, CurrentOverlap, fail) != ErrPostgresUnconfirmed {
		t.Fatal("lost receipt")
	}
	seq := []ReloadPhase{CurrentOnly, CurrentOverlap, NextOverlap, NextOnly, NextOverlap, CurrentOverlap, CurrentOnly}
	for i, to := range seq[1:] {
		called := false
		must(t, ReloadClients(ctx, root, rt.Dir, pair, seq[i], to, func(context.Context) error { called = true; return nil }))
		if !called {
			t.Fatal("no refresh")
		}
		must(t, WithReloadFiles(ctx, root, pair, to, func(files map[string][]byte) error {
			for _, name := range clientFiles {
				raw, err := os.ReadFile(filepath.Join(dir, name))
				must(t, err)
				if !bytes.Equal(raw, files[name]) {
					t.Fatal("wrong trust phase")
				}
			}
			return nil
		}))
	}
	must(t, os.WriteFile(filepath.Join(dir, "client.key"), []byte("drift"), 0600))
	if ReloadClients(ctx, root, rt.Dir, pair, CurrentOnly, CurrentOverlap, fail) != errUnavailable {
		t.Fatal("overwrote changed credential")
	}
}
