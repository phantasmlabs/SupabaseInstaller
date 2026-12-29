package nodeapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/haworkspace"
	"supabase-manager/internal/nodeidentity"
)

func TestPurgeAgentWire(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	// This seat never cloned a standby. Restrict Docker to read-only inventory.
	if e := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\ncase \"$1 $2\" in 'container ls'|'volume ls') exit 0;; *) exit 1;; esac\n"), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", bin)
	id := strings.Repeat("1", 32)
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64), Seat: "B", NodeID: "b", Generation: 2, Action: "prepare", Replication: "strict_sync", MaxConnections: 80, Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
	files, e := w.Files()
	if e != nil {
		t.Fatal(e)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	if e := haworkspace.Apply(t.Context(), root, w); e != nil {
		t.Fatal(e)
	}
	w.Action = "check"
	q := contracts.HAPurgeRequest{Workspace: w, RunID: strings.Repeat("4", 32), SeedID: strings.Repeat("5", 32), HoldID: strings.Repeat("6", 32), SystemID: "124"}
	h := NewAgentHandler("b", 2, &checkHost{}, root, http.NotFoundHandler(), false)
	send := func(action string, status int) {
		t.Helper()
		q.Action = action
		body, e := json.Marshal(q)
		if e != nil {
			t.Fatal(e)
		}
		r := httptest.NewRequest("POST", HAPurgePath, bytes.NewReader(body))
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
		nonce := strings.Repeat("a", 64)
		r.Header.Set(IDHeader, "b")
		r.Header.Set(GenerationHeader, "2")
		r.Header.Set(HAChallengeHeader, nonce)
		r.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		h.ServeHTTP(out, r)
		if out.Code != status || status == 204 && out.Header().Get(HAReceiptHeader) != HAPurgeReceipt(nonce, nodeidentity.Capabilities(2), body) {
			t.Fatal(action, out.Code, out.Header())
		}
	}
	dcs := func(action string) {
		if e := haworkspace.WithDCS(t.Context(), root, w, action, q.RunID, func() error { return nil }); e != nil {
			t.Fatal(e)
		}
	}
	dcs("start")
	send("purge", 409)
	dcs("stop")
	send("probe", 204)
	send("purge", 204)
	send("purge", 204)
	q.Workspace.Generation++
	send("purge", 400)
}
