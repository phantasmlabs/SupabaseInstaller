package nodes

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

func TestWriterRPCBindsLeaderAndOperation(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	hb := nodeapi.NewAgentHandler(a.id, a.generation, haHost{2}, "/projects", http.NotFoundHandler(), false)
	var mode atomic.Value
	mode.Store("normal")
	server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeapi.HAWriterPath {
			hb.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if _, ok := contracts.DecodeHAWriterRequest(body, time.Now()); !ok {
			t.Error("bad request")
		}
		receipt := nodeapi.HAWriterReceipt
		switch mode.Load() {
		case "missing":
			w.WriteHeader(404)
			return
		case "wrong operation":
			receipt = nodeapi.HASwitchReceipt
		case "wrong leader":
			body = bytes.Replace(body, []byte(`"leader":"B"`), []byte(`"leader":"A"`), 1)
		}
		for _, h := range []string{nodeapi.IDHeader, nodeapi.GenerationHeader} {
			w.Header().Set(h, r.Header.Get(h))
		}
		w.Header().Set(nodeapi.HAReceiptHeader, receipt(r.Header.Get(nodeapi.HAChallengeHeader), nodeidentity.Capabilities(2), body))
		w.WriteHeader(204)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: server})
	if err := s.Heartbeat(t.Context(), a.id, a.generation); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("1", 32)
	ws := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("a", 64), Seat: "A", NodeID: a.id, Generation: a.generation, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: a.id, WriterPort: 8101}, {NodeID: "b", WriterPort: 8101}, {NodeID: "c"}}}
	files, err := ws.Files()
	if err != nil {
		t.Fatal(err)
	}
	ws.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: ws.Scope, ManifestSHA256: ws.ManifestSHA256, Seat: ws.Seat, NodeID: a.id, Generation: a.generation, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	q := contracts.HAWriterRequest{ID: strings.Repeat("4", 32), PrimaryID: strings.Repeat("5", 32), SeedID: strings.Repeat("6", 32), SystemID: "18446744073709551612", Leader: "B", Action: "check", DCS: contracts.HADCSRequest{ID: strings.Repeat("7", 32), Action: "check", Workspace: ws, Trust: trust}}
	for action, want := range map[string]error{"normal": nil, "wrong leader": store.ErrNodeUnavailable, "wrong operation": store.ErrNodeUnavailable, "missing": ErrHAWriterUnsupported} {
		mode.Store(action)
		if err := s.ApplyHAWriter(t.Context(), q); !errors.Is(err, want) {
			t.Fatal(action, err)
		}
	}
}
