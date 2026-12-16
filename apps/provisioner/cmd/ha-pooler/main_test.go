package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	pool "supabase-manager/apps/provisioner/internal/hapooler"
)

func configFixture() config {
	return config{TenantID: "a1234567-1234-1234-1234-a12345678901", ExternalID: "demo", Network: "ha-test", Image: "sha256:" + strings.Repeat("e", 64),
		From: pool.Endpoint{Host: "writer-a", Port: 5432}, To: pool.Endpoint{Host: "writer-b", Port: 5432}, Replicas: []replica{{Name: "a", Source: strings.Repeat("1", 64), Destination: strings.Repeat("2", 64), Session: netip.MustParseAddrPort("127.0.0.1:15432"), Transaction: netip.MustParseAddrPort("127.0.0.1:16543"), SessionPort: 25432, TransactionPort: 26543}}}
}
func TestPoolMaintenance(t *testing.T) {
	cfg := configFixture()
	port := func() int {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	cfg.Replicas[0].SessionPort, cfg.Replicas[0].TransactionPort = port(), port()
	r := cfg.Replicas[0]
	routes, e := cfg.routes()
	if e != nil {
		t.Fatal(e)
	}
	for i := range routes {
		routes[i].Listen = netip.MustParseAddrPort("127.0.0.1:0")
	}
	g, e := pool.NewTCPIngress(cfg.TenantID, routes)
	if e != nil {
		t.Fatal(e)
	}
	defer g.Close()
	current, active := cfg.From, r.Source
	lost, extra, direct, lease := true, false, false, true
	moves := 0
	o := owner{config: cfg, lease: func() bool { return lease }}
	o.run = func(ctx context.Context, env []string, prog string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "sample-password") {
			t.Fatal("leaked secret in command")
		}
		if prog == "psql" {
			if !slices.Contains(env, "PGPASSWORD=sample-password") {
				t.Fatal("missing private SQL environment")
			}
			return []byte("postgres|postgres|t|t\n"), nil
		}
		id := args[len(args)-1]
		switch args[0] {
		case "container":
			if args[1] == "ls" {
				list := r.Source + "\n" + r.Destination
				if extra {
					list += "\n" + strings.Repeat("9", 64)
				}
				return []byte(list), nil
			}
			target := cfg.From
			if id == r.Destination {
				target = cfg.To
			}
			return json.Marshal(map[string]any{"Id": id, "Image": cfg.Image, "Config": map[string]any{"Env": []string{"POSTGRES_DB=postgres", "POSTGRES_PASSWORD=sample-password", "POOLER_TENANT_ID=demo", "POSTGRES_HOST=" + target.Host, "POSTGRES_PORT=5432", "DATABASE_URL=ecto://supabase_admin:sample-password@" + target.Host + ":5432/_supabase"}}, "State": map[string]any{"Running": active == id, "Status": map[bool]string{true: "running", false: "exited"}[active == id]}, "HostConfig": map[string]any{"NetworkMode": cfg.Network, "RestartPolicy": map[string]string{"Name": "no"}, "PortBindings": map[string]any{"5432/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(r.SessionPort)}}, "6543/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(r.TransactionPort)}}}}})
		case "exec":
			out := "sl local_address rem_address st\nsl local_address remote_address st\n"
			if direct {
				out += "0: 0100007F:198F 0100007F:8888 01\n"
			}
			return []byte(out), nil
		case "stop":
			if active != id || direct {
				t.Fatal("unsafe stop")
			}
			active = ""
		case "start":
			if active != "" {
				t.Fatal("overlapping pools")
			}
			active = id
		case "run":
			if !slices.Contains(env, "HA_EXPECT_TENANT_ID="+cfg.TenantID) {
				t.Fatal("tenant missing")
			}
			if strings.HasPrefix(id, "operation = :move") {
				if active != "" || !slices.Contains(env, "HA_POOL_DRAINED=yes") {
					t.Fatal("move before drain")
				}
				if current == cfg.From {
					current = cfg.To
				} else {
					current = cfg.From
				}
				moves++
				if lost {
					lost = false
					return nil, invalid
				}
			}
			if !slices.Contains(env, "POSTGRES_HOST="+current.Host) {
				return nil, invalid
			}
		default:
			t.Fatalf("unexpected command %v", args[0])
		}
		return nil, nil
	}
	check := func(op string, want error, open bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := o.handle(ctx, g, op)
		if !errors.Is(err, want) {
			t.Fatalf("%s %v want %v", op, err, want)
		}
		live, _, e := g.Status()
		if e != nil || live != open {
			t.Fatalf("%s gate=%v err=%v", op, live, e)
		}
	}
	extra = true
	check("open-source", pool.ErrVerify, false)
	extra = false
	check("open-source", nil, true)
	direct = true
	check("drain", pool.ErrDrain, false)
	direct = false
	check("move", pool.ErrMove, false)
	check("open-source", pool.ErrVerify, false)
	check("resume", nil, true)
	if moves != 1 || active != r.Destination {
		t.Fatal("resume replayed mutation")
	}
	check("rollback", nil, true)
	if moves != 2 || active != r.Source {
		t.Fatal("rollback did not restore source")
	}
	check("stop", nil, false)
	lease = false
	check("open-source", pool.ErrVerify, false)
}
func TestBadPoolInventory(t *testing.T) {
	for _, mutate := range []func(*config){
		func(c *config) { c.Replicas[0].Destination = c.Replicas[0].Source },
		func(c *config) { c.Replicas[0].SessionPort = c.Replicas[0].TransactionPort },
		func(c *config) { c.Image = "supavisor:latest" },
	} {
		c := configFixture()
		mutate(&c)
		if _, err := c.routes(); err == nil {
			t.Fatal("bad inventory accepted")
		}
	}
	if _, err := sockets([]byte("malformed")); err == nil {
		t.Fatal("malformed socket list accepted")
	}
}
