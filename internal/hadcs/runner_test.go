package hadcs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func sample(t *testing.T) contracts.HADCSRequest {
	id := strings.Repeat("1", 32)
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64),
		Seat: "B", NodeID: "b", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: w.Scope, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: 2, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	return contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "start", Workspace: w, Trust: trust}
}

type engine struct {
	t                                  *testing.T
	c                                  container
	create, start, check, stop, remove int
	public, broken, unhealthy          bool
}

func (e *engine) run(ctx context.Context, a ...string) ([]byte, error) {
	t := e.t
	t.Helper()
	jsonData := func(v any) ([]byte, error) { return json.Marshal(v) }
	value := func(key string) string {
		idx := slices.Index(a, key)
		if idx < 0 || idx >= len(a)-1 {
			t.Fatalf("missing %s", key)
		}
		return a[idx+1]
	}
	checkID := func() {
		if a[len(a)-1] != e.c.ID || e.c.ID == "" {
			t.Fatal("operation did not use immutable container ID")
		}
	}
	switch strings.Join(a[:2], " ") {
	case "image inspect":
		return jsonData(map[string]string{"Id": a[len(a)-1]})
	case "network inspect":
		return jsonData(map[string]any{"Id": "net", "Name": a[len(a)-1], "Driver": "bridge", "Internal": !e.public})
	case "container ls":
		if e.broken {
			return nil, errors.New("daemon unavailable")
		}
		if strings.HasPrefix(value("--filter"), "label=") {
			if value("--filter") != "label="+owner+"="+e.c.Config.Labels[owner] {
				return nil, nil
			}
		} else if e.c.ID != "" && value("--filter") != "name=^"+e.c.Name+"$" {
			return nil, nil
		}
		return []byte(e.c.ID + "\n"), nil
	case "container create":
		e.create++
		c := &e.c
		c.ID = strings.Repeat("e", 64)
		c.Name = "/" + value("--name")
		c.Path = value("--entrypoint")
		c.Config.Labels = map[string]string{owner: strings.TrimPrefix(value("--label"), owner+"=")}
		c.HostConfig.ReadonlyRootfs = slices.Contains(a, "--read-only")
		c.HostConfig.RestartPolicy.Name = "no"
		c.NetworkSettings.Networks = map[string]struct {
			NetworkID string
			Aliases   []string
		}{value("--network"): {"net", []string{value("--network-alias")}}}
		for i, arg := range a {
			if digest.MatchString(arg) {
				c.Image = arg
				c.Args = a[i+1:]
			}
			if arg == "--mount" {
				parts := strings.Split(a[i+1], ",")
				c.HostConfig.Mounts = append(c.HostConfig.Mounts, mount{strings.TrimPrefix(parts[0], "type="), strings.TrimPrefix(parts[1], "src="), strings.TrimPrefix(parts[2], "dst="), len(parts) == 4 && parts[3] == "readonly"})
			}
		}
		if !slices.Contains(a, "--pull=never") || !slices.Contains(a, "--restart=no") || slices.Contains(a, "--publish") || len(c.HostConfig.Mounts) != 9 || strings.Contains(strings.Join(a, " "), "client.key") || value("--network-alias") != "dcs-b" {
			t.Fatal("bad member isolation")
		}
		return []byte(c.ID), nil
	case "container inspect":
		checkID()
		return jsonData(e.c)
	case "container start":
		checkID()
		e.start++
		e.c.State.Running = true
	case "container run":
		e.check++
		raw := strings.Join(a, " ")
		if !strings.Contains(raw, "/client.key,readonly") || !strings.Contains(raw, "/server-ca.crt,readonly") || strings.Contains(raw, "server.key") || strings.Count(raw, "--mount") != 3 || !slices.Contains(a, "--rm") || !slices.Contains(a, "--pull=never") || value("--env") != "HA_SCOPE="+value("--network") || value("--entrypoint") != "/usr/local/bin/ha-dcs-check" {
			t.Fatal("bad health client")
		}
		if e.unhealthy {
			return nil, errUnavailable
		}
	case "container stop":
		checkID()
		e.stop++
		e.c.State.Running = false
	case "container rm":
		checkID()
		if len(a) != 3 || e.c.State.Running {
			t.Fatal("unsafe removal")
		}
		e.remove++
		e.c = container{}
	default:
		t.Fatal("unexpected command", a)
	}
	return nil, nil
}

func TestMemberLifecycle(t *testing.T) {
	req := sample(t)
	e := &engine{t: t}
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64)}
	call := func(action string, want bool) {
		t.Helper()
		req.Action = action
		if err := r.apply(t.Context(), "/tmp/root", req, e.run); (err == nil) != want {
			t.Fatalf("%s expected success %v, got %v", action, want, err)
		}
	}
	call("probe", true)
	call("check", false)
	call("start", true)
	call("start", true)
	call("check", true)
	e.unhealthy = true
	call("check", false)
	if e.create != 1 || e.start != 1 || e.check != 2 {
		t.Fatal("duplicate start or missed health check")
	}
	original := e.c.Name
	e.c.Name = "/renamed"
	call("stop", false)
	call("start", false)
	e.c.Name = original
	e.c.HostConfig.Mounts[1].ReadOnly = false
	call("start", false)
	e.c.HostConfig.Mounts[1].ReadOnly = true
	e.c.State.Running = false
	call("start", true)
	if e.start != 2 || e.create != 1 {
		t.Fatal("failed to reuse stopped container")
	}
	req.ID = strings.Repeat("5", 32)
	call("stop", false)
	call("start", false)
	req.ID = strings.Repeat("4", 32)
	r.Image = ""
	e.public = true
	req.Trust.ExpiresAt = req.Trust.ExpiresAt.Add(-2 * time.Hour)
	call("stop", true)
	call("stop", true)
	if e.remove != 1 || e.stop != 1 {
		t.Fatal("wrong removal count")
	}
	e.broken = true
	call("stop", false)
}

func TestRejectInvalidEnvironment(t *testing.T) {
	req := sample(t)
	e := &engine{t: t}
	r := Runner{Image: "latest"}
	if r.apply(t.Context(), "/tmp/root", req, e.run) == nil {
		t.Fatal("accepted image tag")
	}
	r.Image = "sha256:" + strings.Repeat("a", 64)
	for _, root := range []string{"/", "./root", "/tmp/../root", "/tmp/,src=other"} {
		if r.apply(t.Context(), root, req, e.run) == nil {
			t.Fatal("accepted bad root")
		}
	}
	e.public = true
	if r.apply(t.Context(), "/tmp/root", req, e.run) == nil || e.create > 0 {
		t.Fatal("accepted non-internal network")
	}
}

func TestIssuedMutationSettlesBeforeReleasingLocks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	// The fake Docker process acknowledges dispatch, then waits for the
	// calling request to disconnect before returning its result.
	script := "#!/bin/sh\n: > '" + dir + "/issued'\nwhile [ ! -e '" + dir + "/finish' ]; do /bin/sleep .01; done\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := docker(ctx, "container", "start", "member"); done <- err }()
	// The issued mutation already has a 30s deadline. Wait for its
	// acknowledgement or the actual process error, including startup failure.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("fake daemon exited before cancellation: %v", err)
		case <-tick.C:
		}
		if _, err := os.Stat(filepath.Join(dir, "issued")); err == nil {
			break
		}
	}
	cancel()
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal("lost daemon response after request cancellation", err)
	}
	if _, err := docker(ctx, "container", "start", "member"); !errors.Is(err, context.Canceled) {
		t.Fatal("dispatched late operation")
	}
}

func TestDCSProtocolBindsBothDeliveries(t *testing.T) {
	r := sample(t)
	now := time.Now()
	valid := func(r contracts.HADCSRequest) bool {
		b, _ := json.Marshal(r)
		_, ok := contracts.DecodeHADCSRequest(b, now)
		return ok
	}
	if !valid(r) {
		t.Fatal("rejected canonical delivery pair")
	}
	for _, modify := range []func(*contracts.HADCSRequest){
		func(r *contracts.HADCSRequest) { r.Trust.Seat = "C" },
		func(r *contracts.HADCSRequest) { r.Trust.Generation++ },
		func(r *contracts.HADCSRequest) { r.Trust.Files = map[string][]byte{"key": []byte("secret")} },
		func(r *contracts.HADCSRequest) { r.Workspace.Action = "remove" },
		func(r *contracts.HADCSRequest) { r.Trust.Action = "remove" },
		func(r *contracts.HADCSRequest) { r.Action = "restart" },
		func(r *contracts.HADCSRequest) { r.ID = r.Workspace.ID },
		func(r *contracts.HADCSRequest) { r.Trust.ExpiresAt = now.Truncate(time.Second).Add(10 * time.Minute) },
	} {
		bad := r
		modify(&bad)
		if valid(bad) {
			t.Fatal("accepted invalid request")
		}
	}
	r.Trust.ExpiresAt = now.Truncate(time.Second).Add(-time.Hour)
	if valid(r) {
		t.Fatal("expired start")
	}
	r.Action = "stop"
	if !valid(r) {
		t.Fatal("expired stop denied")
	}
}

func TestTakeoverMemberCheck(t *testing.T) {
	req := sample(t)
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64)}
	e := &engine{t: t}
	const root = "/tmp/root"
	local := func(want bool) {
		t.Helper()
		err := r.applyMember(t.Context(), root, req, e.run, true)
		if (err == nil) != want {
			t.Fatalf("action %q, local member success = %v, want %v", req.Action, err == nil, want)
		}
	}
	for _, action := range []string{"start", "stop", "probe", "check"} {
		req.Action = action
		local(false)
	}
	req.Action = "start"
	if err := r.apply(t.Context(), root, req, e.run); err != nil {
		t.Fatal(err)
	}
	req.Action = "check"
	e.unhealthy = true
	if r.apply(t.Context(), root, req, e.run) == nil {
		t.Fatal("regular check accepted unreachable members")
	}
	local(true)
	e.c.State.Running = false
	local(false)
	e.c.State.Running = true
	e.c.HostConfig.Mounts[1].ReadOnly = false
	local(false)
	e.c.HostConfig.Mounts[1].ReadOnly = true
	req.ID = strings.Repeat("7", 32)
	local(false)
	if e.create != 1 || e.start != 1 || e.check != 1 || e.remove != 0 || e.stop != 0 {
		t.Fatal("takeover mutated a member or launched an all-host check")
	}
}
