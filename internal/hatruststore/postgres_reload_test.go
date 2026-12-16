package hatruststore

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"supabase-manager/internal/contracts"
)

func pgFixture(t *testing.T) (string, contracts.HATrustRotationRequest, PostgresRuntime) {
	t.Helper()
	root, a, b := rotationPair(t, true)
	d, err := StageRotation(t.Context(), root, a, b)
	must(t, err)
	q := contracts.HATrustRotationRequest{Current: a, Next: b, Action: "check", Digest: d}
	pg := PostgresRuntime{Dir: t.TempDir(), Endpoint: netip.MustParseAddrPort("127.0.0.1:15432"), Signal: func(context.Context) error { t.Fatal("unexpected reload"); return nil }}
	dir := filepath.Join(pg.Dir, "tls")
	must(t, os.Mkdir(dir, 0700))
	must(t, WithReloadFiles(t.Context(), root, q, CurrentOnly, func(f map[string][]byte) error {
		for _, n := range contracts.HAPostgresTrustFiles {
			must(t, os.WriteFile(filepath.Join(dir, n), f[n], 0600))
		}
		return nil
	}))
	return root, q, pg
}

func TestPostgresReloadRefusesDrift(t *testing.T) {
	root, q, pg := pgFixture(t)
	ctx := t.Context()
	if ReloadPostgres(ctx, root, q, CurrentOnly, NextOverlap, pg) != errUnavailable {
		t.Fatal("skipped overlap")
	}
	outside := pg
	outside.Endpoint = netip.MustParseAddrPort("192.0.2.1:15432")
	if ReloadPostgres(ctx, root, q, CurrentOnly, CurrentOverlap, outside) != errUnavailable {
		t.Fatal("external target")
	}
	path := filepath.Join(pg.Dir, "tls", "pg-server.key")
	must(t, os.Remove(path))
	must(t, os.Symlink(filepath.Join(location(root, q.Current), pgDir, "pg-server.key"), path))
	if ReloadPostgres(ctx, root, q, CurrentOnly, CurrentOverlap, pg) != errUnavailable {
		t.Fatal("substituted runtime key")
	}
	must(t, Apply(ctx, root, q.Current))
}
