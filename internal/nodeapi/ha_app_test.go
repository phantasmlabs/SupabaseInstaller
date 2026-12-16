package nodeapi

import (
	"bytes"
	"io"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestAppProofBindsPlacementWithoutStartCredentials(t *testing.T) {
	q := contracts.HAAppRequest{ID: "operation", PrimaryID: "database", Hosts: []string{"writer-a", "writer-b"}, Rest: 2, Functions: 1, Pool: 4, Action: "start", Password: "password", JWTSecret: "secret"}
	q.DCS.Action = "check"
	proof := appProof(q)
	q.Action, q.DCS.Action, q.Password, q.JWTSecret = "stop", "stop", "", ""
	if proof != appProof(q) {
		t.Fatal("stop cannot recover the original pin")
	}
	for _, change := range []func(*contracts.HAAppRequest){
		func(a *contracts.HAAppRequest) { a.ID = "replacement" },
		func(a *contracts.HAAppRequest) { a.PrimaryID = "other" },
		func(a *contracts.HAAppRequest) { a.Hosts = []string{"writer-b", "writer-c"} },
		func(a *contracts.HAAppRequest) { a.Rest++ },
		func(a *contracts.HAAppRequest) { a.Pool++ },
		func(a *contracts.HAAppRequest) { a.Functions++ },
		func(a *contracts.HAAppRequest) { a.DCS.Workspace.Generation++ },
	} {
		other := q
		change(&other)
		if proof == appProof(other) {
			t.Fatal("changed placement reused the pin")
		}
	}
}

func TestGatewayPinBindsRemoteReplicasAndAllowsCleanup(t *testing.T) {
	q := contracts.HAGatewayRequest{ID: "gateway", Action: "start", App: contracts.HAAppRequest{ID: "local", Action: "check"}, Apps: []contracts.HAApp{{ID: "local", Seat: "A"}, {ID: "remote", Seat: "C", Rest: 2}}}
	q.App.DCS.Action = "check"
	start := gatewayProof(q)
	q.Action, q.App.Action, q.App.DCS.Action = "stop", "stop", "stop"
	if gatewayProof(q) != start {
		t.Fatal("cleanup lost start identity")
	}
	q.Apps[1].Rest++
	if gatewayProof(q) == start {
		t.Fatal("changed remote placement reused pin")
	}
	if HAGatewayReceipt("c", nil, []byte("q")) == HAAppReceipt("c", nil, []byte("q")) {
		t.Fatal("gateway and app receipts overlap")
	}
}

func TestReleaseBinding(t *testing.T) {
	q := contracts.HAAppRequest{Action: "start", Releases: []contracts.HAFunctionRelease{{Name: "echo", SHA256: "v1", Source: []byte("private")}}}
	g := contracts.HAGatewayRequest{ID: "gateway", Action: "start", App: q}
	a, b := appProof(q), gatewayProof(g)
	if string(q.Releases[0].Source) != "private" {
		t.Fatal("proof generation mutated caller")
	}
	q.Releases[0].Source = nil
	q.Action = "stop"
	g.Action, g.App.Action = "stop", "stop"
	if a != appProof(q) || b != gatewayProof(g) {
		t.Fatal("cleanup needs source")
	}
	q.Releases[0].SHA256 = "v2"
	if a == appProof(q) || b == gatewayProof(g) {
		t.Fatal("different version reused pin")
	}
}

// Read to the limit even with a malformed payload. This probes the handler's
// actual body budget independently of contract validation or a Docker engine.
func TestOnlyAppEndpointAllowsSourcePayload(t *testing.T) {
	for _, test := range []struct {
		path  string
		limit int
	}{
		{HAAppPath, 192 << 10}, {HAGatewayPath, 16 << 10}, {HAWriterPath, 16 << 10}, {HATrustPath, 32 << 10},
	} {
		request := prepareRequest(t, contracts.HAPrepareRequest{})
		request.URL.Path = test.path
		payload := bytes.NewReader(make([]byte, (192<<10)+2))
		request.Body = io.NopCloser(payload)
		request.ContentLength = int64(payload.Len())
		w := checkResponse(&checkHost{}, request)
		if w.Code != 400 || int(request.ContentLength)-payload.Len() != test.limit+1 {
			t.Fatal("unexpected body limit", test.path, w.Code, payload.Len())
		}
	}
}

func TestGatewayModeIsBoundToOriginalOperation(t *testing.T) {
	q := contracts.HAGatewayRequest{ID: "gateway", Action: "check"}
	q.App.Action, q.App.DCS.Action = "check", "check"
	legacy := gatewayProof(q)
	q.PerSeat = true
	if gatewayProof(q) == legacy {
		t.Fatal("per-seat request reused legacy identity")
	}
	q.PerSeat = false
	q.Action, q.App.Action, q.App.DCS.Action = "stop", "stop", "stop"
	if gatewayProof(q) != legacy {
		t.Fatal("old gateway no longer removable")
	}
}

func TestAppJWTPolicyPinnedAcrossCleanup(t *testing.T) {
	q := contracts.HAAppRequest{Action: "start", JWTSecret: "private", Releases: []contracts.HAFunctionRelease{{Name: "echo", SHA256: "digest", Source: []byte("src")}}}
	legacy := appProof(q)
	q.RequireJWT = true
	secure := appProof(q)
	if secure == legacy {
		t.Fatal("authentication policy not pinned")
	}
	q.Action, q.DCS.Action, q.JWTSecret, q.Releases[0].Source = "stop", "stop", "", nil
	if appProof(q) != secure {
		t.Fatal("cleanup requires credentials")
	}
	q.RequireJWT = false
	if appProof(q) != legacy {
		t.Fatal("legacy cleanup failed")
	}
}

func TestLogReceipt(t *testing.T) {
	a := HAAppLogReceipt("one", "nonce", nil, nil)
	if a == HAAppLogReceipt("two", "nonce", nil, nil) || a == HAAppLogReceipt("one", "other", nil, nil) || a == HAAppReceipt("nonce", nil, nil) {
		t.Fatal("unbound log receipt")
	}
}
