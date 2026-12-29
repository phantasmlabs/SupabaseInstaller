package hawriter

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWriterIsolationAndOwnership(t *testing.T) {
	q := request(t)
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	m, err := r.member(q)
	if err != nil {
		t.Fatal(err)
	}
	a := m.create()
	wantMount := "type=bind,src=" + filepath.Join(r.Root, ".ha-trust-a", q.DCS.Trust.ID, "postgres", "pg-ca.crt") + ",dst=/etc/pg-ca.crt,readonly"
	if !slices.Contains(a, wantMount) || !slices.Contains(a, "writer-a") || strings.Count(strings.Join(a, " "), "--mount") != 1 {
		t.Fatal("wrong CA or network alias")
	}
	if !slices.Contains(a, "--pull=never") || !slices.Contains(a, "--restart=no") || slices.Contains(a, "--publish") || slices.Contains(a, "-p") {
		t.Fatal("invalid launch policy")
	}
	cfg := a[len(a)-1]
	for _, want := range []string{`"auto_sni_san_validation":true`, `"auto_host_sni":true`, `"healthy_panic_threshold":{"value":0}`, `"path":"/primary"`, `"transport_socket_match_criteria":{"probe":true}`, `"close_connections_on_host_health_failure":true`, `"address":"127.0.0.1","port_value":9901`} {
		if !strings.Contains(cfg, want) {
			t.Fatal("missing configuration", want)
		}
	}
	q.Leader = "C"
	q.Action = "check"
	after, err := r.member(q)
	if err != nil || m.label != after.label || !slices.Equal(a, after.create()) {
		t.Fatal("mutable leader changed identity")
	}
	q.Action, q.DCS.Action, q.Leader = "stop", "stop", ""
	stopped, err := r.member(q)
	if err != nil || m.label != stopped.label {
		t.Fatal("shutdown lost identity")
	}
	q.PrimaryID = strings.Repeat("8", 32)
	other, err := r.member(q)
	if err != nil || other.label == m.label {
		t.Fatal("cross-primary operation")
	}
}

func TestWriterRefusesUnexpectedRuntime(t *testing.T) {
	q := request(t)
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	m, err := r.member(q)
	if err != nil {
		t.Fatal(err)
	}
	m.network = "net"
	var c container
	c.ID, c.Image, c.Path, c.Args = strings.Repeat("d", 64), m.image, entry, m.args
	c.Config.User = currentUser()
	c.State.Running = true
	c.HostConfig.Mounts = m.mounts
	c.HostConfig.CapDrop = []string{"ALL"}
	c.HostConfig.SecurityOpt = []string{"no-new-privileges"}
	c.HostConfig.ReadonlyRootfs = true
	c.HostConfig.LogConfig.Type = "none"
	c.HostConfig.RestartPolicy.Name = "no"
	c.NetworkSettings.Networks = map[string]struct {
		NetworkID string
		Aliases   []string
	}{m.scope: {"net", []string{m.alias}}}
	if !m.matches(c) {
		t.Fatal("expected proxy rejected")
	}
	for _, edit := range []func(*container){
		func(c *container) { c.Image = "other" },
		func(c *container) { c.Path = "/bin/sh" },
		func(c *container) { c.Args = nil },
		func(c *container) { c.HostConfig.Mounts = nil },
		func(c *container) { c.HostConfig.CapAdd = []string{"ALL"} },
		func(c *container) { c.HostConfig.PortBindings = map[string]any{"5432/tcp": "1234"} },
		func(c *container) { c.HostConfig.Privileged = true },
		func(c *container) { c.HostConfig.RestartPolicy.Name = "always" },
		func(c *container) { c.State.Paused = true },
		func(c *container) { c.NetworkSettings.Networks = nil },
	} {
		bad := c
		edit(&bad)
		if m.matches(bad) {
			t.Fatal("accepted modified runtime")
		}
	}
	q.Action, q.DCS.Action, q.Leader = "stop", "stop", ""
	for _, state := range []string{"absent", "listing failed", "renamed", "foreign", "changed config", "owned"} {
		t.Run(state, func(t *testing.T) {
			stopped, removed := false, false
			run := func(ctx context.Context, a ...string) ([]byte, error) {
				switch a[1] {
				case "ls":
					if state == "listing failed" {
						return nil, unavailable
					}
					if state == "absent" || state == "renamed" && slices.Contains(a, "name=^/"+m.name+"$") || state == "foreign" && slices.Contains(a, "label="+owner+"="+m.label) {
						return nil, nil
					}
					return []byte(c.ID), nil
				case "inspect":
					copy := c
					copy.Name = "/" + m.name
					copy.Config.Labels = map[string]string{owner: m.label}
					if state == "changed config" {
						copy.Args = nil
					}
					return json.Marshal(copy)
				case "stop":
					if a[len(a)-1] != c.ID {
						t.Fatal("wrong container")
					}
					stopped = true
				case "rm":
					if !stopped || len(a) != 3 || a[2] != c.ID {
						t.Fatal("unsafe remove")
					}
					removed = true
				default:
					t.Fatal("unexpected operation", a[1])
				}
				return nil, nil
			}
			if err := r.apply(t.Context(), q, run); (err == nil) != (state == "absent" || state == "owned") || removed != (state == "owned") || stopped != removed {
				t.Fatal("unsafe shutdown", err)
			}
		})
	}
}

func TestWriterTrustHandoffRebindsHealthCheck(t *testing.T) {
	r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
	a := request(t)
	b := a
	b.ID, b.PrimaryID, b.DCS.ID, b.DCS.Trust.ID, b.DCS.Trust.SHA256 = strings.Repeat("8", 32), strings.Repeat("9", 32), strings.Repeat("e", 32), strings.Repeat("f", 32), strings.Repeat("0", 64)
	before, err := r.member(a)
	if err != nil {
		t.Fatal(err)
	}
	after, err := r.member(b)
	if err != nil {
		t.Fatal(err)
	}
	if before.label == after.label || before.alias != after.alias || len(after.mounts) != 1 || !strings.Contains(after.mounts[0].Source, "/"+b.DCS.Trust.ID+"/") {
		t.Fatal("wrong SQL route or credentials")
	}
}
