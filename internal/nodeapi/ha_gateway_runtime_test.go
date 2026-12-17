package nodeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

type gatewayFunc func(context.Context, contracts.HAGatewayRequest) error

func (f gatewayFunc) Apply(ctx context.Context, q contracts.HAGatewayRequest) error {
	return f(ctx, q)
}

func TestGatewayRuntimeRetryRequiresOriginalBinding(t *testing.T) {
	root := t.TempDir()
	op := ownershipRequest(t)
	ws := op.DCS.Workspace
	op.DCS.Action = "stop"
	q := contracts.HAGatewayRequest{
		ID: strings.Repeat("9", 32), Action: "stop",
		App:  contracts.HAAppRequest{Action: "stop", ID: op.ID, PrimaryID: op.PrimaryID, SeedID: op.SeedID, StandbyID: op.StandbyID, SystemID: op.SystemID, DCS: op.DCS, Rest: 1, Functions: 1, Pool: 2, Hosts: []string{"writer-a", "writer-b", "writer-c"}},
		Apps: []contracts.HAApp{{ID: op.ID, PrimaryID: op.PrimaryID, SeedID: op.SeedID, SystemID: op.SystemID, DCSID: op.DCS.ID, ServerID: ws.ServerID, WorkspaceID: ws.ID, ManifestSHA256: ws.ManifestSHA256, Seat: ws.Seat, NodeID: ws.NodeID, Rest: 1, Functions: 1, State: "running"}},
	}
	if err := os.Mkdir(filepath.Join(root, ".ha-work-"+ws.NodeID), 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	lost := errors.New("lost acknowledgement")
	factory := func() gatewayRuntime {
		calls++
		return gatewayFunc(func(ctx context.Context, got contracts.HAGatewayRequest) error {
			if ctx != t.Context() || got.ID != q.ID || got.Action != "stop" {
				t.Fatal("changed gateway operation")
			}
			if calls == 1 {
				return lost
			}
			return nil
		})
	}
	handler := (workloadRuntimes{gateway: factory}).haEndpoint(ws.NodeID, ws.Generation, nil, &checkHost{}, root)
	request := func(want int) {
		t.Helper()
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequestWithContext(t.Context(), "POST", HAGatewayPath, bytes.NewReader(body))
		challenge := strings.Repeat("b", 64)
		r.Header.Set(HAChallengeHeader, challenge)
		r.Header.Set(IDHeader, ws.NodeID)
		r.Header.Set(GenerationHeader, strconv.FormatInt(ws.Generation, 10))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler(w, r)
		receipt := ""
		if want == 204 {
			receipt = HAGatewayReceipt(challenge, nil, body)
		}
		if w.Code != want || w.Header().Get(HAReceiptHeader) != receipt {
			t.Fatalf("got %d, want %d with matching receipt", w.Code, want)
		}
	}
	request(409)
	q.PerSeat = true
	request(409)
	if calls != 1 {
		t.Fatal("changed binding reached runtime")
	}
	q.PerSeat = false
	request(204)
	if calls != 2 {
		t.Fatal("missing retry")
	}
}
