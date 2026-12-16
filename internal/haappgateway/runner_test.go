package haappgateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func gatewayRequest(t *testing.T) contracts.HAGatewayRequest {
	t.Helper()
	var nonce [16]byte
	rand.Read(nonce[:])
	apps := placements()
	for i := range apps {
		apps[i].ServerID = hex.EncodeToString(nonce[:])
	}
	a := apps[0]
	w := contracts.HAWorkspaceRequest{ID: a.WorkspaceID, ServerID: a.ServerID, Scope: "sbi-ha-" + a.ServerID, ManifestSHA256: a.ManifestSHA256, Seat: a.Seat, NodeID: a.NodeID, Generation: 1, Action: "check", Replication: "strict_sync", MaxConnections: 80, Placements: [3]haconfig.Placement{{NodeID: "node-a", WriterPort: 5432}, {NodeID: "node-b", WriterPort: 5432}, {NodeID: "node-c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("9", 32), ServerID: a.ServerID, Scope: w.Scope, ManifestSHA256: a.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: w.Generation, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	dcs := contracts.HADCSRequest{ID: a.DCSID, Action: "check", Workspace: w, Trust: trust}
	app := contracts.HAAppRequest{ID: a.ID, PrimaryID: a.PrimaryID, SeedID: a.SeedID, DCS: dcs, SystemID: a.SystemID, Action: "check", Rest: a.Rest, Functions: a.Functions, Hosts: []string{"writer-a", "writer-b"}, Pool: 2}
	return contracts.HAGatewayRequest{ID: strings.Repeat("f", 32), Action: "start", App: app, Apps: apps}
}

func stopping(q contracts.HAGatewayRequest) contracts.HAGatewayRequest {
	q.Action, q.App.Action, q.App.DCS.Action = "stop", "stop", "stop"
	return q
}

func TestGatewayOwnerAndIsolation(t *testing.T) {
	q := gatewayRequest(t)
	g, err := plan(q)
	if err != nil {
		t.Fatal(err)
	}
	stop, err := plan(stopping(q))
	if err != nil || stop.label != g.label || !slices.Equal(stop.args, g.args) {
		t.Fatal("cannot recover original gateway")
	}
	args := g.create()
	if slices.Contains(args, "--publish") || slices.Contains(args, "--privileged") || !slices.Contains(args, "--read-only") || !slices.Contains(args, alias) {
		t.Fatal("unexpected gateway isolation")
	}
	q.Apps[1].ID = strings.Repeat("c", 32)
	changed, err := plan(q)
	if err != nil || changed.label == g.label {
		t.Fatal("replacement operation reused gateway")
	}
	q.App.Password = "untrusted"
	if err := apply(t.Context(), q, func(context.Context, ...string) ([]byte, error) {
		t.Fatal("invalid request reached engine")
		return nil, nil
	}); err == nil {
		t.Fatal("accepted credentials")
	}
}

func TestGatewayStopRefusesAmbiguousOwnership(t *testing.T) {
	q := stopping(gatewayRequest(t))
	id := strings.Repeat("4", 64)
	for _, tc := range [][2]string{{"", id}, {id, ""}, {id, id}, {id, id + "\n" + id}} {
		calls := 0
		err := apply(t.Context(), q, func(_ context.Context, args ...string) ([]byte, error) {
			if args[0] != "container" {
				t.Fatal("cleanup depends on image or network")
			}
			if args[1] == "inspect" {
				return []byte("{}"), nil
			}
			if args[1] != "ls" {
				t.Fatal("modified foreign container")
			}
			calls++
			return []byte(tc[calls-1]), nil
		})
		if err == nil {
			t.Fatal("accepted foreign container")
		}
	}
}

func TestGatewayRejectsPublicNetwork(t *testing.T) {
	q := gatewayRequest(t)
	err := apply(t.Context(), q, func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "image":
			return []byte(`{"ID":"sha256:` + strings.Repeat("a", 64) + `"}`), nil
		case "network":
			return []byte(`{"ID":"123","Name":"` + q.App.DCS.Workspace.Scope + `","Driver":"bridge","Internal":false}`), nil
		default:
			t.Fatal("public network passed")
		}
		return nil, nil
	})
	if err == nil {
		t.Fatal("accepted public network")
	}
}

func gatewayOnC(t *testing.T, q contracts.HAGatewayRequest) contracts.HAGatewayRequest {
	t.Helper()
	a := q.Apps[1]
	q.ID = strings.Repeat("c", 32)
	q.App.ID, q.App.Rest, q.App.Functions, q.App.StandbyID = a.ID, a.Rest, a.Functions, strings.Repeat("b", 32)
	w := &q.App.DCS.Workspace
	w.Seat, w.NodeID = a.Seat, a.NodeID
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	q.App.DCS.Trust.Seat, q.App.DCS.Trust.NodeID = a.Seat, a.NodeID
	return q
}

func TestPerSeatGatewayNames(t *testing.T) {
	q := gatewayRequest(t)
	legacy, err := plan(q)
	if err != nil || legacy.name != q.App.DCS.Workspace.Scope+"-managed-gateway" || slices.Contains(legacy.create(), "managed-gateway-a") {
		t.Fatal("changed legacy gateway")
	}
	q.PerSeat = true
	labels := map[string]bool{legacy.label: true}
	for _, v := range []contracts.HAGatewayRequest{q, gatewayOnC(t, q)} {
		g, err := plan(v)
		if err != nil {
			t.Fatal(err)
		}
		host := "managed-gateway-" + strings.ToLower(v.App.DCS.Workspace.Seat)
		if g.name != g.scope+"-"+host || labels[g.label] || !slices.Equal(g.legacyArgs, legacy.args) {
			t.Fatal("seat identity or routes")
		}
		labels[g.label] = true
		var aliases []string
		args := g.create()
		for i, a := range args {
			if a == "--network-alias" {
				aliases = append(aliases, args[i+1])
			}
		}
		if !slices.Equal(aliases, []string{alias, host}) {
			t.Fatal(aliases)
		}
		stop, err := plan(stopping(v))
		if err != nil || stop.name != g.name || stop.label != g.label {
			t.Fatal("stop does not identify original gateway")
		}
	}
}
