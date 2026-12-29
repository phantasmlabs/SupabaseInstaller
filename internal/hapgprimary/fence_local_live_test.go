//go:build integration

package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"
)

// Disposable PG17 only. No project, production socket or credentials mounted.
func TestLocalFenceDocker(t *testing.T) {
	if os.Getenv("HA_LOCAL_FENCE_LIVE") != "1" {
		t.Skip("requires cached arm64 PG17 image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
	defer cancel()
	if !dockerLocal(ctx, docker) {
		t.Fatal("requires a local engine")
	}
	launch := func(args ...string) string {
		out, err := docker(ctx, nil, args...)
		if err != nil {
			t.Fatal(args[0], args[1], err)
		}
		return strings.TrimSpace(string(out))
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	scope := "sbi-ha-" + hex.EncodeToString(nonce[:])
	image := launch("image", "inspect", "--format", "{{.Id}}", "public.ecr.aws/supabase/postgres:17.6.1.156")
	network := launch("network", "create", "--internal", scope)
	defer docker(context.Background(), nil, "network", "rm", network)
	vol := launch("volume", "create", "--label", "ha-test="+scope)
	defer docker(context.Background(), nil, "volume", "rm", vol)
	m := member{scope: scope, name: scope + "-pg-a", alias: "pg-a", owner: owner, label: scope, image: image, network: network, mounts: []mount{{"volume", vol, "/var/lib/postgresql/data", false}},
		args: []string{"-euc", `
chown postgres:postgres "$PGDATA"
su-exec postgres initdb -D "$PGDATA" --no-locale >/dev/null
exec su-exec postgres postgres -D "$PGDATA" -k /tmp -c listen_addresses=
`}}
	id := launch(m.create()...)
	if !dockerID.MatchString(id) {
		t.Fatal("unexpected fixture ID")
	}
	defer docker(context.Background(), nil, "container", "rm", "-f", id)
	launch("container", "start", id)
	system := launch("container", "exec", id, "/bin/bash", "-euc", `
for n in {1..50};do
 if pg_isready -h /tmp -U postgres >/dev/null;then
   psql -h /tmp -U postgres -Atc 'select system_identifier from pg_control_system()'
   exit
 fi
 sleep .2
done
exit 1`)
	p := LeaderTerm{Scope: scope, Seat: "A", SystemID: system, Timeline: 1, Cluster: 1, Lease: 22, Revision: 23}
	_, priv, _ := ed25519.GenerateKey(nil)
	f := &LocalFence{id: id, member: m, signer: priv, expires: time.Now().Add(time.Minute), dcs: EtcdVacancyObserver{Previous: p, Member: "dcs-b", Roots: x509.NewCertPool(), Client: tls.Certificate{Certificate: [][]byte{{1}}}}}
	s, err := f.state(ctx, docker)
	if err != nil || !s.Running {
		t.Fatal("fixture ownership", err)
	}
	f.boot = s.StartedAt
	if f.stop(ctx, docker, func(context.Context) (bool, error) { return false, nil }) == nil {
		t.Fatal("refused vacancy check allowed stop")
	}
	if state, err := f.state(ctx, docker); err != nil || !state.Running {
		t.Fatal("leader stopped without vacancy")
	}
	vacant := func(context.Context) (bool, error) { return true, nil }
	for i := 0; i < 2; i++ {
		if err := f.stop(ctx, docker, vacant); err != nil || f.flush == 0 {
			t.Fatal("fence", i, err, f.finished)
		}
	}
	// A second holder invalidates the fence even when it is not yet running.
	conflict := launch("container", "create", "--network=none", "--pull=never", "--mount", "type=volume,src="+vol+",dst=/var/lib/postgresql/data,volume-nocopy,readonly", "--entrypoint", "/bin/true", image)
	defer docker(context.Background(), nil, "container", "rm", conflict)
	if f.stop(ctx, docker, vacant) == nil {
		t.Fatal("second holder accepted")
	}
}
