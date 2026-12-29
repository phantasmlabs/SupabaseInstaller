package hatruststore

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"supabase-manager/internal/contracts"
	"testing"
)

func etcdFixture(t *testing.T) (string, contracts.HATrustRotationRequest, EtcdRuntime) {
	root, q, pg := pgFixture(t)
	e := EtcdRuntime{Dir: pg.Dir, Client: netip.MustParseAddrPort("127.0.0.1:2379"), Peer: netip.MustParseAddrPort("127.0.0.1:2380"), Member: 1, Cluster: 1}
	must(t, WithReloadFiles(t.Context(), root, q, CurrentOnly, func(files map[string][]byte) error {
		for _, name := range etcdRuntimeFiles {
			must(t, os.WriteFile(filepath.Join(e.Dir, "tls", name), files[name], 0600))
		}
		return nil
	}))
	return root, q, e
}
func TestEtcdReloadRefusesDrift(t *testing.T) {
	root, q, e := etcdFixture(t)
	fail := func(context.Context) error { t.Fatal("unexpected restart"); return nil }
	e.Start, e.Stop, e.PeersReady = fail, fail, fail
	path := filepath.Join(e.Dir, "tls", "peer.key")
	must(t, os.Remove(path))
	must(t, os.Symlink(filepath.Join(location(root, q.Current), "peer.key"), path))
	if ReloadEtcd(t.Context(), root, q, CurrentOnly, CurrentOverlap, e) != errUnavailable {
		t.Fatal("unsafe runtime files")
	}
	if ReloadEtcd(t.Context(), root, q, CurrentOnly, NextOnly, e) != errUnavailable {
		t.Fatal("phase skip")
	}
}
