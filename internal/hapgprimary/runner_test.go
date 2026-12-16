package hapgprimary

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/hapgseed"
)

func sample(t *testing.T) contracts.HAPrimaryRequest {
	t.Helper()
	id := strings.Repeat("1", 32)
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64),
		Seat: "A", NodeID: "a", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: w.Scope, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: 2, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	dcs := contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "check", Workspace: w, Trust: trust}
	return contracts.HAPrimaryRequest{ID: strings.Repeat("5", 32), SeedID: strings.Repeat("6", 32), DCS: dcs, SystemID: "18446744073709551612", Action: "start", Password: base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("p", 32)))}
}

func TestPrimarySettings(t *testing.T) {
	q := sample(t)
	raw, err := config(q)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil {
		t.Fatal("config invalid")
	}
	pg := cfg["postgresql"].(map[string]any)
	repl := pg["authentication"].(map[string]any)["replication"].(map[string]any)
	params := pg["parameters"].(map[string]any)
	bootstrap := cfg["bootstrap"].(map[string]any)
	if pg["use_unix_socket_repl"] != true || cfg["restapi"].(map[string]any)["connect_address"] != "pg-a:8008" || cfg["etcd3"].(map[string]any)["protocol"] != "https" ||
		repl["password"] == q.Password || repl["password"] != hapgseed.ReplicationPassword(q.Password, q.DCS.Workspace.ManifestSHA256) || repl["sslmode"] != "verify-full" ||
		params["ssl"] != "on" || params["hba_file"] != runtimeDir+"/pg_hba.conf" || params["max_connections"] != float64(80) ||
		bootstrap["dcs"].(map[string]any)["synchronous_mode_strict"] != true || bootstrap["method"] != "disabled" {
		t.Fatal("unsafe adoption configuration")
	}
}

func TestLifecycle(t *testing.T) {
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64), SeedImage: "sha256:" + strings.Repeat("b", 64), Root: t.TempDir()}
	q := sample(t)
	pass := q.Password
	m := r.member(q)
	var c container
	var secret []byte
	var public, failHealth, failDisk bool
	var reads, checks, starts int
	run := func(ctx context.Context, input []byte, a ...string) ([]byte, error) {
		t.Helper()
		if strings.Contains(strings.Join(a, " "), pass) {
			t.Fatal("credential in command")
		}
		switch strings.Join(a[:2], " ") {
		case "image inspect":
			return json.Marshal(map[string]string{"ID": r.Image})
		case "network inspect":
			return json.Marshal(map[string]any{"ID": "network", "Name": m.scope, "Internal": !public, "Driver": "bridge"})
		case "container ls":
			if c.ID != "" && !slices.Contains(a, "name=^"+c.Name+"$") && !slices.Contains(a, "label="+owner+"="+c.Config.Labels[owner]) {
				return nil, nil
			}
			return []byte(c.ID), nil
		case "container create":
			if !slices.Equal(a, m.create()) || slices.Contains(a, "--publish") || !slices.Contains(a, "--pull=never") || len(m.mounts) != 8 {
				t.Fatal("unsafe create")
			}
			c.ID = strings.Repeat("c", 64)
			c.Config.Labels = map[string]string{owner: m.label}
			c.Name, c.Path, c.Image, c.Args = "/"+m.name, "/bin/bash", m.image, m.args
			c.NetworkSettings.Networks = map[string]struct {
				NetworkID string
				Aliases   []string
			}{m.scope: {"network", []string{"pg-a"}}}
			c.HostConfig.Mounts = m.mounts
			c.HostConfig.Tmpfs = map[string]string{runtimeDir: tmpfs}
			c.HostConfig.RestartPolicy.Name = "no"
			c.HostConfig.LogConfig.Type = "none"
			return []byte(c.ID), nil
		case "container inspect":
			return json.Marshal(c)
		case "container start":
			starts++
			c.State.Running = true
		case "container exec":
			if !slices.Contains(a, c.ID) {
				t.Fatal("must use immutable id")
			}
			if input != nil {
				if !strings.Contains(string(input), pass) || secret != nil || !slices.Contains(a, loadScript) {
					t.Fatal("wrong secret delivery")
				}
				secret = input
			} else {
				checks++
				if !slices.Contains(a, q.SystemID) || !slices.Contains(a, checkScript) {
					t.Fatal("missing identity check")
				}
				if failHealth {
					return nil, unavailable
				}
			}
		case "container stop":
			if !slices.Contains(a, "-1") || a[len(a)-1] != c.ID {
				t.Fatal("wrong stop")
			}
			c.State.Running = false
		case "container rm":
			if c.State.Running || len(a) != 3 || a[2] != c.ID {
				t.Fatal("unsafe removal")
			}
			c = container{}
		default:
			t.Fatal("unexpected engine operation")
		}
		return nil, nil
	}
	disk := func(context.Context, contracts.HAPrimaryRequest) error {
		reads++
		if failDisk {
			return unavailable
		}
		return nil
	}
	call := func(action string, ok bool) {
		t.Helper()
		q.Action, q.DCS.Action, q.Password = action, "check", ""
		if action == "start" {
			q.Password = pass
		}
		if action == "stop" {
			q.DCS.Action = "stop"
		}
		if (r.apply(t.Context(), q, run, disk) == nil) != ok {
			t.Fatalf("unexpected %s, expected success=%v", action, ok)
		}
	}
	public = true
	call("probe", false)
	public = false
	failDisk = true
	call("start", false)
	failDisk = false
	call("check", false)
	call("probe", true)
	call("start", true)
	call("start", true)
	call("check", true)
	if starts != 1 || reads != 3 || checks != 3 || len(secret) == 0 {
		t.Fatal("duplicate start or missed check")
	}
	for _, v := range secret {
		if v != 0 {
			t.Fatal("credential not cleared")
		}
	}
	failHealth = true
	call("check", false)
	c.HostConfig.Privileged = true
	call("check", false)
	c.HostConfig.Privileged = false
	c.Name = "/renamed"
	call("stop", false)
	c.Name = "/" + m.name
	q.DCS.Trust.ExpiresAt = time.Now().Add(-time.Hour).Truncate(time.Second)
	call("check", false)
	failDisk = true
	call("stop", false)
	failDisk = false
	call("stop", true)
	if reads != 5 || c.ID != "" {
		t.Fatal("shutdown not confirmed")
	}
}

func TestPrimaryWireProtocol(t *testing.T) {
	q := sample(t)
	now := time.Now()
	raw, _ := json.Marshal(q)
	if got, ok := contracts.DecodeHAPrimaryRequest(raw, now); !ok || got.Password != q.Password {
		t.Fatal("start round trip")
	}
	if _, ok := contracts.DecodeHAPrimaryRequest(append(raw, ' '), now); ok {
		t.Fatal("noncanonical payload")
	}
	for _, change := range []func(*contracts.HAPrimaryRequest){
		func(v *contracts.HAPrimaryRequest) { v.Action = "probe" },
		func(v *contracts.HAPrimaryRequest) { v.Action = "check" },
		func(v *contracts.HAPrimaryRequest) { v.ID = v.SeedID },
		func(v *contracts.HAPrimaryRequest) { v.SeedID = v.DCS.ID },
		func(v *contracts.HAPrimaryRequest) { v.DCS.Action = "start" },
		func(v *contracts.HAPrimaryRequest) { v.SystemID = "18446744073709551616" },
		func(v *contracts.HAPrimaryRequest) { v.Password = "" },
		func(v *contracts.HAPrimaryRequest) {
			v.DCS.Trust.ExpiresAt = now.Truncate(time.Second).Add(time.Minute)
		},
	} {
		v := q
		change(&v)
		if v.ValidAt(now) {
			t.Fatal("accepted invalid primary request")
		}
	}
}

func TestTrustHandoffRebindsRuntimeButKeepsVolumeClaims(t *testing.T) {
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	old := sample(t)
	next := old
	next.ID, next.DCS.ID, next.DCS.Trust.ID, next.DCS.Trust.SHA256 = strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("f", 32), strings.Repeat("0", 64)
	seed := func(p contracts.HAPrimaryRequest) string {
		_, label := hapgseed.VolumeOwner(contracts.HASeedRequest{ID: p.SeedID, DCS: p.DCS, Action: "check"}, r.Image)
		return label
	}
	if seed(old) != seed(next) {
		t.Fatal("certificate changed seed volume identity")
	}
	before, after := r.member(old), r.member(next)
	if before.label == after.label || !slices.Equal(before.mounts[:2], after.mounts[:2]) {
		t.Fatal("wrong runtime or volume identity")
	}
	for _, mount := range after.mounts[2:] {
		if !mount.ReadOnly || !strings.Contains(mount.Source, "/"+next.DCS.Trust.ID+"/") {
			t.Fatal("stale Patroni credentials")
		}
	}
	for _, seat := range []string{"B", "C"} {
		b := standbyRequest(t, seat)
		n := b
		n.ID, n.PrimaryID, n.DCS.ID, n.DCS.Trust.ID, n.DCS.Trust.SHA256 = strings.Repeat("9", 32), next.ID, next.DCS.ID, next.DCS.Trust.ID, next.DCS.Trust.SHA256
		if standbyBinding(n) != standbyBinding(b) {
			t.Fatal("stopped replica volume cannot resume")
		}
		n.SystemID = "100"
		if standbyBinding(n) == standbyBinding(b) {
			t.Fatal("accepted another PostgreSQL system")
		}
	}
}
