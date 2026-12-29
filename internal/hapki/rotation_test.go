package hapki

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"maps"
	"strings"
	"testing"
	"time"
)

func rotationSet(t *testing.T, when time.Time) [3]map[string][]byte {
	t.Helper()
	dcs, err := IssueMembers(testScope, when)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dcs.Clear)
	files, err := IssuePostgres(testScope, when)
	if err != nil {
		t.Fatal(err)
	}
	for i, member := range dcs.Members {
		maps.Copy(files[i], member.Etcd)
		maps.Copy(files[i], member.Patroni)
	}
	return files
}

func TestRotationMixedIdentitiesAndRetirement(t *testing.T) {
	now := issuedAt.Add(time.Hour)
	old, next := rotationSet(t, issuedAt), rotationSet(t, now)
	var overlap map[string][]byte
	for i := range old {
		roots, err := RotationRoots(testScope, string(rune('A'+i)), old[i], next[i], ExpiresAt(issuedAt), ExpiresAt(now), now)
		if err != nil || len(roots) != 4 || (i != 0 && !maps.EqualFunc(overlap, roots, bytes.Equal)) {
			t.Fatal(i, err)
		}
		overlap = roots
		for name, data := range roots {
			if !strings.HasSuffix(name, "-ca.crt") || !bytes.Equal(data, bytes.Join([][]byte{old[i][name], next[i][name]}, nil)) {
				t.Fatal("unexpected overlap contents", name)
			}
		}
	}
	pool := func(files map[string][]byte, name string) *x509.CertPool {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(files[name+"-ca.crt"]) {
			t.Fatal(name)
		}
		return roots
	}
	at := func() time.Time { return now }
	for rolled := 0; rolled <= 3; rolled++ {
		active := old
		copy(active[:rolled], next[:rolled])
		for i, from := range active {
			to := active[(i+1)%3]
			for _, peer := range []bool{false, true} {
				c, s := tlsEndpoints(t, from, to, "dcs-"+string(rune('a'+(i+1)%3)), peer)
				c.Time, s.Time = at, at
				c.RootCAs, s.ClientCAs = pool(overlap, "server"), pool(overlap, "client")
				if peer {
					c.RootCAs, s.ClientCAs = pool(overlap, "peer"), pool(overlap, "peer")
				}
				if err := exchange(t, c, s); err != nil {
					t.Fatalf("rolled=%d peer=%v: %v", rolled, peer, err)
				}
			}
			c := &tls.Config{Time: at, ServerName: "writer-b", RootCAs: pool(overlap, "pg")}
			s := &tls.Config{Time: at, Certificates: []tls.Certificate{keyPair(t, to, "pg-server")}}
			if err := exchange(t, c, s); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, peer := range []bool{false, true} {
		c, s := tlsEndpoints(t, old[0], next[1], "dcs-b", peer)
		c.Time, s.Time = at, at
		c.RootCAs = pool(overlap, "server")
		if peer {
			c.RootCAs = pool(overlap, "peer")
		}
		present(c, c.Certificates[0])
		if err := exchange(t, c, s); err == nil {
			t.Fatal("retired identity still trusted")
		}
	}
	c := &tls.Config{Time: at, ServerName: "pg-a", RootCAs: pool(next[1], "pg")}
	s := &tls.Config{Time: at, Certificates: []tls.Certificate{keyPair(t, old[0], "pg-server")}}
	if err := exchange(t, c, s); err == nil {
		t.Fatal("retired SQL identity still trusted")
	}
}

func TestRotationRequiresMatchingLiveCohorts(t *testing.T) {
	now := issuedAt.Add(time.Hour)
	old, next := rotationSet(t, issuedAt), rotationSet(t, now)
	reject := func(files map[string][]byte, at time.Time) {
		t.Helper()
		roots, err := RotationRoots(testScope, "A", old[0], files, ExpiresAt(issuedAt), ExpiresAt(now), at)
		if err == nil || roots != nil {
			t.Fatal("accepted mismatched rotation")
		}
	}
	reject(next[1], now)
	reject(old[0], now)
	reject(next[0], issuedAt)
	reject(next[0], ExpiresAt(issuedAt))
	for _, name := range []string{"peer-ca.crt", "pg-server.key", "gateway.key", "server.crt"} {
		bad := maps.Clone(next[0])
		bad[name] = old[0][name]
		reject(bad, now)
	}
	for name := range next[0] {
		if strings.HasPrefix(name, "pg-") {
			delete(next[0], name)
		}
	}
	reject(next[0], now)
	for name := range old[0] {
		if strings.HasPrefix(name, "pg-") {
			delete(old[0], name)
		}
	}
	roots, err := RotationRoots(testScope, "A", old[0], next[0], ExpiresAt(issuedAt), ExpiresAt(now), now)
	if err != nil || len(roots) != 3 {
		t.Fatal(err)
	}
	clear(roots["client-ca.crt"])
	if _, err := RotationRoots(testScope, "A", old[0], next[0], ExpiresAt(issuedAt), ExpiresAt(now), now); err != nil {
		t.Fatal("overlap aliased source files")
	}
}
