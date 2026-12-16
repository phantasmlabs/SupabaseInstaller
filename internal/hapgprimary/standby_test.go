package hapgprimary

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func standbyRequest(t *testing.T, seat string) contracts.HAStandbyRequest {
	t.Helper()
	p := sample(t)
	w := &p.DCS.Workspace
	w.Seat, w.NodeID = seat, strings.ToLower(seat)
	p.DCS.Trust.Seat, p.DCS.Trust.NodeID = w.Seat, w.NodeID
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	q := contracts.HAStandbyRequest{ID: strings.Repeat("7", 32), PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, Action: "start", Password: p.Password, DCS: p.DCS, RootKey: bytes.Repeat([]byte("9"), 64)}
	if seat == "A" {
		q.Action, q.Password, q.RootKey = "export", "", nil
	}
	if !q.ValidAt(time.Now()) {
		t.Fatal("invalid request fixture")
	}
	return q
}

func TestStandbyLifecycle(t *testing.T) {
	for _, seat := range []string{"B", "C"} {
		t.Run(seat, func(t *testing.T) {
			q := standbyRequest(t, seat)
			w := q.DCS.Workspace
			r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("8", 64)}
			for _, dir := range []string{".ha-work-" + w.NodeID, filepath.Join(".ha-trust-"+w.NodeID, q.DCS.Trust.ID, "postgres")} {
				if err := os.MkdirAll(filepath.Join(r.Root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			suffix := strings.ToLower(w.Seat)
			volumes := map[string]string{}
			var c container
			var delivered []byte
			var creates, starts, checks int
			binding := standbyBinding(q)
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				t.Helper()
				raw := strings.Join(args, " ")
				if strings.Contains(raw, q.Password) || strings.Contains(raw, string(q.RootKey)) || strings.Contains(raw, base64.StdEncoding.EncodeToString(q.RootKey)) {
					t.Fatal("secret in argv")
				}
				last := args[len(args)-1]
				switch args[0] + " " + args[1] {
				case "network inspect":
					return json.Marshal(map[string]any{"ID": "net", "Name": w.Scope, "Internal": true, "Driver": "bridge"})
				case "image inspect":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "volume ls":
					name := strings.TrimSuffix(strings.TrimPrefix(last, "name=^"), "$")
					if _, ok := volumes[name]; ok {
						return []byte(name), nil
					}
				case "volume create":
					if !slices.Contains(args, standbyOwner+"="+binding) || volumes[last] != "" || last != w.Scope+"-data-"+suffix && last != w.Scope+"-config-"+suffix {
						t.Fatal("unexpected volume creation")
					}
					creates++
					volumes[last] = binding
					return []byte(last), nil
				case "volume inspect":
					return json.Marshal(map[string]any{"Name": last, "Scope": "local", "Driver": "local", "Labels": map[string]string{standbyOwner: volumes[last]}})
				case "container ls":
					if c.ID != "" && !slices.Contains(args, "name=^"+c.Name+"$") && !slices.Contains(args, "label="+standbyOwner+"="+c.Config.Labels[standbyOwner]) {
						t.Fatal("wrong container lookup")
					}
					return []byte(c.ID), nil
				case "container create":
					p := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS}
					m := r.member(p)
					m.mounts[0].Source = w.Scope + "-data-" + suffix
					m.mounts[1].Source, m.mounts[1].Target = w.Scope+"-config-"+suffix, "/standby-config"
					if !slices.Contains(args, "pg-"+suffix) || !slices.Contains(args, "type=volume,src="+m.mounts[0].Source+",dst=/var/lib/postgresql/data,volume-nocopy") || !slices.Contains(args, "type=volume,src="+m.mounts[1].Source+",dst=/standby-config,volume-nocopy") {
						t.Fatal("wrong standby mounts")
					}
					c.ID, c.Image, c.Name, c.Path = strings.Repeat("a", 64), r.Image, "/"+w.Scope+"-pg-"+suffix, "/bin/bash"
					c.Args = args[slices.Index(args, r.Image)+1:]
					c.Config.Labels = map[string]string{standbyOwner: strings.TrimPrefix(args[slices.Index(args, "--label")+1], standbyOwner+"=")}
					c.NetworkSettings.Networks = map[string]struct {
						NetworkID string
						Aliases   []string
					}{w.Scope: {"net", []string{"pg-" + suffix}}}
					c.HostConfig.Mounts = m.mounts
					c.HostConfig.Tmpfs = map[string]string{runtimeDir: tmpfs}
					c.HostConfig.LogConfig.Type = "none"
					c.HostConfig.RestartPolicy.Name = "no"
					return []byte(c.ID), nil
				case "container inspect":
					return json.Marshal(c)
				case "container start":
					starts++
					c.State.Running = true
				case "container exec":
					if input == nil {
						if !slices.Contains(args, standbyCheck) || last != binding || args[len(args)-2] != "pg-"+suffix {
							t.Fatal("standby check missing")
						}
						checks++
						return nil, nil
					}
					delivered = input
					mode, rest, ok := bytes.Cut(input, []byte("\n"))
					if !ok || starts == 1 && string(mode) != "standby_clone" || starts == 2 && string(mode) != "rejoin" {
						t.Fatal("unbound standby startup mode")
					}
					key, cfg, ok := bytes.Cut(rest, []byte("\n"))
					var value struct {
						Tags struct {
							NoFailover bool `json:"nofailover"`
						}
						Name string
					}
					if !ok || string(key) != base64.StdEncoding.EncodeToString(q.RootKey) || json.Unmarshal(cfg, &value) != nil || !value.Tags.NoFailover || value.Name != "pg-"+suffix || !slices.Contains(args, standbyLoad) {
						t.Fatal("invalid standby config")
					}
				case "container stop":
					c.State.Running = false
				case "container rm":
					if c.State.Running {
						t.Fatal("removed live standby")
					}
					c = container{}
				default:
					t.Fatal("unexpected command")
				}
				return nil, nil
			}
			call := func(action string, want bool) {
				t.Helper()
				req := q
				req.Action = action
				if action != "start" {
					req.RootKey, req.Password = nil, ""
				}
				if action == "stop" {
					req.DCS.Action = "stop"
				}
				out, err := r.standby(t.Context(), req, run)
				if out != nil || (err == nil) != want {
					t.Fatalf("%s success=%v, expected %v", action, err == nil, want)
				}
			}
			call("probe", true)
			if len(volumes) != 0 {
				t.Fatal("probe wrote volumes")
			}
			call("start", true)
			call("start", true)
			call("check", true)
			if len(delivered) == 0 || !bytes.Equal(delivered, make([]byte, len(delivered))) || creates != 2 || starts != 1 || checks != 3 {
				t.Fatal("credential retention or non-idempotent startup")
			}
			call("stop", true)
			call("stop", true)
			q.ID = strings.Repeat("8", 32)
			q.PrimaryID = strings.Repeat("9", 32)
			call("start", true)
			call("stop", true)
			if creates != 2 || starts != 2 {
				t.Fatal("recreated volumes on restart")
			}
			name := w.Scope + "-data-" + suffix
			volumes[name] = "foreign"
			call("probe", false)
			delete(volumes, name)
			call("start", false)
			clear(volumes)
			call("start", false)
			if creates != 2 {
				t.Fatal("recloned lost volumes")
			}
		})
	}
}

func TestStandbyExportRequiresVerifiedRunningPrimary(t *testing.T) {
	q := standbyRequest(t, "A")
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64), SeedImage: "sha256:" + strings.Repeat("b", 64), Root: t.TempDir()}
	m := r.member(sample(t))
	var c container
	c.ID, c.Name, c.Image, c.Path, c.Args = strings.Repeat("e", 64), "/"+m.name, r.Image, "/bin/bash", m.args
	c.Config.Labels = map[string]string{owner: m.label}
	c.NetworkSettings.Networks = map[string]struct {
		NetworkID string
		Aliases   []string
	}{m.scope: {"net", []string{"pg-a"}}}
	c.HostConfig.Mounts = m.mounts
	c.HostConfig.Tmpfs = map[string]string{runtimeDir: tmpfs}
	c.HostConfig.LogConfig.Type = "none"
	c.HostConfig.RestartPolicy.Name = "no"
	c.State.Running = true
	var exports int
	var healthy bool
	key := bytes.Repeat([]byte("a"), 64)
	run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
		t.Helper()
		if input != nil {
			t.Fatal("unexpected secret delivery on export")
		}
		switch args[0] + " " + args[1] {
		case "network inspect":
			return json.Marshal(map[string]any{"ID": "net", "Name": m.scope, "Internal": true, "Driver": "bridge"})
		case "image inspect":
			return json.Marshal(map[string]string{"ID": r.Image})
		case "container ls":
			return []byte(c.ID), nil
		case "container inspect":
			return json.Marshal(c)
		case "container exec":
			if !slices.Contains(args, c.ID) {
				t.Fatal("unbound exec")
			}
			if slices.Contains(args, checkScript) {
				if !healthy {
					return nil, unavailable
				}
				return nil, nil
			}
			if !slices.Contains(args, exportKey) || args[len(args)-1] != q.SystemID {
				t.Fatal("unvalidated export")
			}
			exports++
			return bytes.Clone(key), nil
		default:
			t.Fatal("mutating operation in export")
		}
		return nil, nil
	}
	if data, err := r.standby(t.Context(), q, run); err == nil || data != nil || exports != 0 {
		t.Fatal("unhealthy leader exported material")
	}
	healthy = true
	c.State.Running = false
	if data, err := r.standby(t.Context(), q, run); err == nil || data != nil || exports != 0 {
		t.Fatal("stopped leader exported material")
	}
	c.State.Running = true
	if data, err := r.standby(t.Context(), q, run); err != nil || !bytes.Equal(data, key) || exports != 1 {
		t.Fatal("valid leader could not export")
	}
	key = append(key, '\n')
	if data, err := r.standby(t.Context(), q, run); err == nil || data != nil || exports != 2 {
		t.Fatal("malformed key exported")
	}
}

func TestStandbyWireProtocol(t *testing.T) {
	now := time.Now()
	for _, seat := range []string{"A", "B", "C"} {
		q := standbyRequest(t, seat)
		raw, _ := json.Marshal(q)
		got, ok := contracts.DecodeHAStandbyRequest(raw, now)
		if !ok || !bytes.Equal(got.RootKey, q.RootKey) || got.Password != q.Password {
			t.Fatal("standby request rejected")
		}
		if _, ok := contracts.DecodeHAStandbyRequest(append(raw, ' '), now); ok {
			t.Fatal("noncanonical input")
		}
		for _, edit := range []func(*contracts.HAStandbyRequest){
			func(q *contracts.HAStandbyRequest) { q.PrimaryID = q.ID },
			func(q *contracts.HAStandbyRequest) { q.SystemID = "18446744073709551616" },
			func(q *contracts.HAStandbyRequest) { q.RootKey = []byte(strings.Repeat("a", 63)) },
			func(q *contracts.HAStandbyRequest) { q.RootKey = []byte(strings.Repeat("x", 64)) },
			func(q *contracts.HAStandbyRequest) {
				q.DCS.Trust.ExpiresAt = now.Add(time.Minute).Truncate(time.Second)
			},
			func(q *contracts.HAStandbyRequest) { q.Action = "check" },
			func(q *contracts.HAStandbyRequest) { q.Action = "probe" },
			func(q *contracts.HAStandbyRequest) { q.Action = "stop"; q.DCS.Action = "stop" },
		} {
			bad := q
			edit(&bad)
			if bad.ValidAt(now) {
				t.Fatalf("accepted invalid %s on %s", bad.Action, seat)
			}
		}
		q.Password, q.RootKey = " ", nil
		q.Action = "export"
		if q.ValidAt(now) {
			t.Fatal("unexpected password for export")
		}
		q.Password = ""
		if q.ValidAt(now) != (seat == "A") {
			t.Fatal("incorrect export seat")
		}
	}
}
