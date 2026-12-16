package hapgprimary

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestAppWireProtocol(t *testing.T) {
	p := standbyRequest(t, "C")
	now := time.Now()
	secret := func(c string) string { return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(c, 32))) }
	q := contracts.HAAppRequest{ID: strings.Repeat("8", 32), PrimaryID: p.PrimaryID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, StandbyID: p.ID, Hosts: []string{"writer-a", "writer-b"}, Rest: 2, Functions: 1, Pool: 2, Action: "start", Password: secret("a"), JWTSecret: secret("b")}
	raw, _ := json.Marshal(q)
	if _, ok := contracts.DecodeHAAppRequest(raw, now); !ok {
		t.Fatal("valid start rejected")
	}
	if _, ok := contracts.DecodeHAAppRequest(append([]byte(`{"action":"check",`), raw[1:]...), now); ok {
		t.Fatal("duplicate action")
	}
	for _, v := range []string{q.Password, q.JWTSecret} {
		if strings.Contains(fmt.Sprintf("%#v %v", q, q.LogValue()), v) {
			t.Fatal("secret leak")
		}
	}
	bad := q
	bad.Hosts = []string{"writer-a", "other"}
	if bad.ValidAt(now) {
		t.Fatal("accepted arbitrary host")
	}
	q.Action, q.DCS.Action = "stop", "stop"
	if q.ValidAt(now) {
		t.Fatal("stop with credentials")
	}
	q.Password, q.JWTSecret = "", ""
	if !q.ValidAt(q.DCS.Trust.ExpiresAt.Add(time.Hour)) {
		t.Fatal("expired cleanup rejected")
	}
}

func TestGatewayWireProtocol(t *testing.T) {
	now := time.Now()
	p := standbyRequest(t, "C")
	q := contracts.HAAppRequest{ID: strings.Repeat("8", 32), PrimaryID: p.PrimaryID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, StandbyID: p.ID, Hosts: []string{"writer-a", "writer-b"}, Rest: 2, Functions: 1, Pool: 2, Action: "check"}
	w := q.DCS.Workspace
	a := contracts.HAApp{ID: q.ID, PrimaryID: q.PrimaryID, ServerID: w.ServerID, SeedID: q.SeedID, DCSID: q.DCS.ID, WorkspaceID: w.ID, ManifestSHA256: w.ManifestSHA256, SystemID: q.SystemID, Seat: w.Seat, NodeID: w.NodeID, Rest: q.Rest, Functions: q.Functions, State: "running"}
	b := a
	b.Seat, b.NodeID, b.ID = "B", w.Placements[1].NodeID, strings.Repeat("a", 32)
	g := contracts.HAGatewayRequest{ID: strings.Repeat("b", 32), Action: "start", App: q, Apps: []contracts.HAApp{b, a}}
	raw, _ := json.Marshal(g)
	if _, ok := contracts.DecodeHAGatewayRequest(raw, now); !ok {
		t.Fatal("valid gateway rejected")
	}
	if _, ok := contracts.DecodeHAGatewayRequest(append(raw, ' '), now); ok {
		t.Fatal("ambiguous JSON")
	}
	for _, change := range []func(*contracts.HAGatewayRequest){
		func(x *contracts.HAGatewayRequest) { x.ID = a.ID },
		func(x *contracts.HAGatewayRequest) { x.Apps[0].RequireJWT = true },
		func(x *contracts.HAGatewayRequest) { x.Apps = x.Apps[:1] },
		func(x *contracts.HAGatewayRequest) { x.Apps[0].NodeID = a.NodeID },
		func(x *contracts.HAGatewayRequest) { x.Apps[0].WorkspaceID = x.ID },
		func(x *contracts.HAGatewayRequest) { x.Apps[1].Rest++ },
		func(x *contracts.HAGatewayRequest) { x.Apps[0].State = "stopping" },
		func(x *contracts.HAGatewayRequest) { x.Apps[1].Seat = "Z" },
		func(x *contracts.HAGatewayRequest) { x.App.Password = "password" },
	} {
		bad := g
		bad.Apps = []contracts.HAApp{b, a}
		change(&bad)
		if bad.ValidAt(now) {
			t.Fatal("accepted invalid placement")
		}
	}
	g.Action, g.App.Action, g.App.DCS.Action = "stop", "stop", "stop"
	if !g.ValidAt(q.DCS.Trust.ExpiresAt.Add(time.Hour)) {
		t.Fatal("expired cleanup rejected")
	}
}
