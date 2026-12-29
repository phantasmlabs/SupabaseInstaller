package haapps

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func request(t *testing.T) contracts.HAAppRequest {
	t.Helper()
	var nonce [16]byte
	rand.Read(nonce[:])
	id := hex.EncodeToString(nonce[:])
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64), Seat: "A", NodeID: "a", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: w.Scope, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: 2, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	dcs := contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "check", Workspace: w, Trust: trust}
	return contracts.HAAppRequest{ID: strings.Repeat("7", 32), PrimaryID: strings.Repeat("5", 32), SeedID: strings.Repeat("6", 32), DCS: dcs, SystemID: "18446744073709551612", Action: "start", Rest: 1, Functions: 1, Hosts: []string{"writer-a", "writer-b"}, Pool: 2, Password: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("a", 32))), JWTSecret: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("b", 32)))}
}

func TestPrivateReplicas(t *testing.T) {
	q := request(t)
	if !q.ValidAt(time.Now()) {
		t.Fatal("fixture")
	}
	r := Runner{Root: t.TempDir()}
	for _, service := range []string{"rest", "functions"} {
		m := r.member(q, service, 1)
		env, args := m.create(q)
		line := strings.Join(args, " ")
		if !slices.Contains(args, "--pull=never") || strings.Contains(line, "--publish") || strings.Contains(line, q.Password) || strings.Contains(line, q.JWTSecret) || !strings.Contains(line, "--network "+q.DCS.Workspace.Scope+" --network-alias "+service+"-a-1 ") {
			t.Fatal("unsafe docker invocation")
		}
		if service == "rest" {
			if len(env) != 2 || !strings.Contains(env[0], "@writer-a:5432,writer-b:5432/postgres?sslmode=verify-full&sslrootcert=/etc/pg-ca.crt&target_session_attrs=read-write") || env[1] != "PGRST_JWT_SECRET="+q.JWTSecret {
				t.Fatal("invalid connection")
			}
		} else if len(env) != 0 {
			t.Fatal("credentials passed to edge runtime")
		}
	}
}
func TestRefusesForeignContainer(t *testing.T) {
	q := request(t)
	q.Action, q.Password, q.JWTSecret, q.DCS.Action = "stop", "", "", "stop"
	calls := 0
	err := (Runner{Root: t.TempDir()}).apply(context.Background(), q, func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		calls++
		if args[1] != "ls" {
			t.Fatal("modified foreign container")
		}
		if calls == 1 {
			return []byte(strings.Repeat("1", 64)), nil
		}
		return nil, nil
	})
	if calls != 2 || err == nil {
		t.Fatal("ownership check failed")
	}
}

func TestProbeRejectsPublicNetwork(t *testing.T) {
	q := request(t)
	q.Action, q.Password, q.JWTSecret = "probe", "", ""
	calls := 0
	err := (Runner{Root: t.TempDir()}).apply(context.Background(), q, func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		calls++
		if args[0] != "network" || args[1] != "inspect" {
			t.Fatal("continued after network check")
		}
		return []byte(`{"ID":"test","Name":"` + q.DCS.Workspace.Scope + `","Driver":"bridge","Internal":false}`), nil
	})
	if calls != 1 || err == nil {
		t.Fatal("public network accepted")
	}
}

func TestReplicaIdentity(t *testing.T) {
	q := request(t)
	r := Runner{Root: t.TempDir()}
	m := r.member(q, "rest", 1)
	if m.label == r.member(q, "functions", 1).label || m.label == r.member(q, "rest", 2).label {
		t.Fatal("alias collision")
	}
	q.Pool++
	if m.label == r.member(q, "rest", 1).label {
		t.Fatal("pool change ignored")
	}
	q.Pool--
	q.Action, q.Password, q.JWTSecret = "check", "", ""
	if m.label != r.member(q, "rest", 1).label {
		t.Fatal("check lost replica identity")
	}
}

func TestReplicaLogsOptIn(t *testing.T) {
	q := request(t)
	for _, service := range []string{"rest", "functions"} {
		for _, enabled := range []bool{false, true} {
			r := Runner{Root: t.TempDir(), LocalLogs: enabled}
			_, args := r.member(q, service, 1).create(q)
			if slices.Contains(args, "--log-driver=none") == enabled || slices.Contains(args, "--log-driver=local") != enabled || slices.Contains(args, "--log-opt=max-size=1m") != enabled || slices.Contains(args, "--log-opt=max-file=2") != enabled {
				t.Fatal("unexpected log configuration")
			}
		}
	}
}

func TestAppTrustHandoffPreservesProjectIdentity(t *testing.T) {
	r := Runner{Root: t.TempDir()}
	a := storageRequest(t)
	a.Auth, a.AuthPool = 1, 3
	a.Supavisor, a.SupavisorPool, a.PoolerClients, a.PoolerInternal = 2, 5, 40, 3
	b := a
	b.ID, b.PrimaryID, b.DCS.ID, b.DCS.Trust.ID, b.DCS.Trust.SHA256 = strings.Repeat("8", 32), strings.Repeat("9", 32), strings.Repeat("e", 32), strings.Repeat("f", 32), strings.Repeat("0", 64)
	if projectIdentity(a) != projectIdentity(b) {
		t.Fatal("trust rotation changed JWT identity")
	}
	for _, service := range []string{"rest", "functions", "auth", "storage", "supavisor"} {
		before, after := r.member(a, service, 1), r.member(b, service, 1)
		if before.configErr != nil || after.configErr != nil || before.label == after.label {
			t.Fatal("old container accepted", service)
		}
		if service != "functions" && (len(after.mounts) != 1 || !strings.Contains(after.mounts[0].Source, "/"+b.DCS.Trust.ID+"/")) {
			t.Fatal("stale SQL root", service)
		}
	}
}
